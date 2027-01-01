package adapter

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const sabVersion = "4.3.0"

func (a *App) Sab(ctx context.Context, p url.Values, upload []byte) (any, error) {
	mode, action := p.Get("mode"), p.Get("name")
	switch mode {
	case "version":
		return map[string]any{"version": sabVersion, "adapter_version": Version}, nil
	case "get_config":
		cats := []any{map[string]string{"name": "*", "dir": ""}}
		for _, c := range categories {
			cats = append(cats, map[string]string{"name": c.Directory, "dir": c.Directory})
		}
		misc := map[string]any{
			"complete_dir":             a.Queue.directory,
			"history_retention":        "0",
			"history_retention_option": "all",
			"enable_tv_sorting":        false,
			"enable_movie_sorting":     false,
			"enable_date_sorting":      false,
		}
		return map[string]any{"config": map[string]any{"misc": misc, "categories": cats, "sorters": []any{}}}, nil
	case "fullstatus":
		return map[string]any{"status": map[string]any{"complete_dir": a.Queue.directory, "version": sabVersion}}, nil
	case "get_cats":
		names := []string{"*"}
		for _, c := range categories {
			names = append(names, c.Directory)
		}
		return map[string]any{"categories": names}, nil
	case "addfile", "addurl":
		cat := p.Get("cat")
		if cat != "" && cat != "*" && !validDownloadCategory(cat) {
			return nil, errDownloadCategory
		}
		var id string
		var e error
		if mode == "addfile" {
			id, e = a.ReadTicket(upload)
		} else {
			id, e = a.referenceURL(p.Get("name"))
		}
		if e != nil {
			return nil, e
		}
		if cat == "*" {
			cat = ""
		}
		id, e = a.Queue.Add(ctx, id, p.Get("priority") == "-2", cat)
		if e != nil {
			return nil, e
		}
		return map[string]any{"status": true, "nzo_ids": []string{id}}, nil
	case "retry":
		if e := a.Queue.Action(p.Get("value"), "retry", false); e != nil {
			return nil, e
		}
		return map[string]any{"status": true, "nzo_id": p.Get("value")}, nil
	case "queue", "history":
		switch action {
		case "":
			return a.sabJobs(mode, p)
		case "delete", "pause", "resume", "approve":
			for id := range strings.SplitSeq(p.Get("value"), ",") {
				if e := a.Queue.action(id, action, p.Get("del_files") == "1", p.Get("review_revision")); e != nil {
					return nil, e
				}
			}
			return map[string]any{"status": true}, nil
		default:
			return nil, clientError("unsupported queue action")
		}
	default:
		return nil, clientError("unsupported SABnzbd operation")
	}
}

func (a *App) sabJobs(mode string, p url.Values) (any, error) {
	start, err := number(p, "start")
	if err != nil {
		return nil, err
	}
	limit, err := number(p, "limit")
	if err != nil {
		return nil, err
	}
	queued := mode == "queue"
	var jobs []Job
	if queued {
		jobs, err = a.Store.queueJobs()
	} else {
		jobs, err = a.Store.historyJobs()
	}
	if err != nil {
		return nil, errors.New("could not read jobs")
	}
	var progress queueProgress
	if queued {
		// The estimate covers all categories and pages.
		progress = a.Queue.progress(jobs)
	} else {
		jobs = slices.DeleteFunc(jobs, func(j Job) bool {
			return j.Archived && !(j.reportedFailure() && a.Queue.recoveryAllowed(j))
		})
	}
	if filter := cmp.Or(p.Get("cat"), p.Get("category")); filter != "" && filter != "*" {
		categories := strings.Split(filter, ",")
		jobs = slices.DeleteFunc(jobs, func(j Job) bool { return !slices.Contains(categories, j.DownloadCategory()) })
	}
	if !queued {
		// Arr polls only the first page of recent history.
		sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].Finished.After(jobs[j].Finished) })
	}
	total := len(jobs)
	jobs = jobs[min(start, total):]
	if limit > 0 {
		jobs = jobs[:min(limit, len(jobs))]
	}
	slots := make([]any, 0, len(jobs))
	for _, j := range jobs {
		slot := a.Queue.sabSlot(j)
		if queued {
			slot["filename"] = j.Name
			slot["mb"] = mb(j.Size)
			slot["mbleft"] = mb(max(int64(0), j.Size-j.Downloaded))
			slot["percentage"] = fmt.Sprint(int(float64(j.Downloaded) / float64(j.Size) * 100))
			slot["timeleft"] = timeLeft(progress.slots[j.ID])
			slot["priority"] = "Normal"
		} else {
			folder, err := a.Queue.jobFolder(j)
			if err != nil {
				return nil, err
			}
			slot["name"] = j.Name
			slot["nzb_name"] = j.Name + ".nzb"
			slot["bytes"] = j.Size
			slot["storage"] = folder
			slot["fail_message"] = j.Error
			slot["completed"] = j.Finished.Unix()
			slot["download_time"] = int64(max(time.Duration(0), j.Finished.Sub(j.Started)).Seconds())
		}
		slots = append(slots, slot)
	}
	free, _ := a.Queue.freeSpace()
	result := map[string]any{
		"slots": slots, "noofslots": total, "paused": false,
		"status": "Idle", "speed": "0", "diskspace1": fmt.Sprint(float64(free) / gib),
	}
	if queued {
		if progress.rate > 0 {
			result["status"] = "Downloading"
		}
		result["speed"] = speedText(progress.rate)
		result["kbpersec"] = fmt.Sprintf("%.2f", progress.rate/1024)
		result["timeleft"] = timeLeft(progress.seconds)
	}
	return map[string]any{mode: result}, nil
}

func mb(n int64) string { return strconv.FormatFloat(float64(n)/1048576, 'f', 6, 64) }

func (q *Queue) sabSlot(j Job) map[string]any {
	v := map[string]any{"nzo_id": j.ID, "status": j.Status, "cat": j.DownloadCategory(), "category": j.DownloadCategory()}
	if j.Status == "Failed" && !j.reportedFailure() {
		v["status"] = "Paused"
	}
	if j.needsApproval() {
		review := q.reviewEntry(context.Background(), j, nil)
		v["review_revision"], v["max_transfer_bytes"] = review.Revision, review.Maximum
		message := review.Message
		if len(review.Files) > 0 {
			switch j.ReviewKind {
			case reviewThreshold:
				message += " Review the transfer cost and approve this job with the admin key."
			case reviewRetry:
				message += " Review the transfer cost and approve this retry with the admin key."
			case reviewCorrection:
				v["original_filename"] = j.CorrectionFrom
				message += " Review episode numbering and approve this job with the admin key."
			case reviewMaze:
				message += " Review the TVmaze title and approve this job with the admin key."
			case reviewVariant:
				message += " Review season files and transfer limits before approving with the admin key."
			}
			if !review.CanApprove {
				message = review.Message
				if review.CanPreview {
					message += " Use preview to refresh the quote before approving."
				}
			}
			if j.costReview() {
				v["completed_parts"], v["files"] = review.CompletedParts, review.Files
				if j.ReviewKind == reviewRetry {
					v["retry_reason"], v["retry_part"] = review.RetryReason, review.RetryPart
				}
			} else if len(review.Files) > 1 {
				v["season_files"], v["completed_episodes"] = review.Files, j.Volume
			}
		}
		v["error"] = strings.TrimSpace(message)
		v["fail_message"] = v["error"]
	} else if j.Status == "Failed" || j.RetryAt > 0 {
		v["error"] = j.Error
		v["fail_message"] = j.Error
	}
	return v
}
