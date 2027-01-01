package adapter

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const approvalsPath = "/api/v1/approvals"

type reviewFile struct {
	History       *attemptPage `json:"history,omitempty"`
	Filename      string       `json:"filename"`
	ImportName    string       `json:"import_filename"`
	Size          int64        `json:"size_bytes"`
	Episode       int          `json:"episode"`
	EpisodeID     int          `json:"sonarr_episode_id,omitempty"`
	Title         string       `json:"episode_title_key,omitempty"`
	Maximum       *int64       `json:"max_transfer_bytes"`
	Previous      *int64       `json:"previous_transfer_bytes,omitempty"`
	PriorCharge   bool         `json:"prior_charge_possible,omitempty"`
	Part          int          `json:"part,omitempty"`
	NeedsTransfer bool         `json:"may_purchase"`
}

type approval struct {
	ID             string       `json:"job_id"`
	Revision       uint64       `json:"review_revision"`
	PriorAttempt   string       `json:"prior_attempt,omitempty"`
	RetryReason    string       `json:"retry_reason,omitempty"`
	RetryPart      int          `json:"retry_part,omitempty"`
	CompletedParts int          `json:"completed_parts"`
	Reason         string       `json:"reason"`
	Category       string       `json:"category"`
	SeriesID       int          `json:"sonarr_series_id,omitempty"`
	TVDB           int          `json:"tvdb_id,omitempty"`
	Season         int          `json:"season,omitempty"`
	SeasonTitle    string       `json:"season_title,omitempty"`
	Parent         string       `json:"parent_title,omitempty"`
	Files          []reviewFile `json:"files"`
	Completed      int          `json:"completed_episodes"`
	Maximum        *int64       `json:"max_transfer_bytes"`
	Balance        *int64       `json:"projected_balance_bytes"`
	Headroom       *int64       `json:"projected_headroom_bytes"`
	ChargePossible bool         `json:"prior_charge_possible"`
	CanApprove     bool         `json:"can_approve"`
	CanReject      bool         `json:"can_reject"`
	CanPreview     bool         `json:"can_preview"`
	Message        string       `json:"message,omitempty"`
}

func (q *Queue) reviewEntry(ctx context.Context, j Job, report *transferReport) approval {
	entry := approval{ID: j.ID, Revision: j.ReviewRevision, Reason: j.ReviewKind, Category: j.DownloadCategory(), Message: j.Error}
	entry.CompletedParts = j.Volume
	if j.RetryReason != "" {
		entry.RetryReason = j.RetryReason
		entry.RetryPart = j.RetryVolume + 1
	}
	enabled := q.enabled
	if report != nil {
		q.actionMu.Lock()
		enabled = enabled && q.active[j.ID] == nil
		q.actionMu.Unlock()
		entry.ChargePossible = !q.store.neverSubmitted(j)
		if cost, ok := j.PriorCosts[j.RetryVolume]; ok && cost != 0 && j.RetryReason != "" {
			entry.PriorAttempt = "uncertain"
			var accepted bool
			var err error
			if attempt := cmp.Or(j.AttemptID, j.PriorAttemptID); j.RetryVolume == j.Volume && attempt != 0 {
				err = q.store.db.QueryRowContext(ctx, "SELECT accepted FROM transfer_attempts WHERE id=? AND job_id=?", attempt, j.ID).Scan(&accepted)
			} else if id := j.PriorAuditIDs[j.RetryVolume]; id != 0 {
				err = q.store.db.QueryRowContext(ctx, "SELECT outcome='accepted' FROM transfer_audit WHERE id=?", id).Scan(&accepted)
			}
			if err == nil && accepted {
				entry.PriorAttempt = "accepted"
			}
		}
		entry.CanReject = enabled && j.canReject(!entry.ChargePossible)
	}
	s, err := q.store.Source(j.SourceID)
	if err != nil || !j.validReview(s) {
		entry.Message = "Review unavailable. Check the job and search again."
		return entry
	}
	entry.SeriesID, entry.TVDB, entry.Season = s.SeriesID, s.TVDB, s.Season
	if s.MazeTitle != nil {
		entry.SeasonTitle, entry.Parent = s.MazeTitle.Name, s.MazeTitle.Parent
	}
	if s.SeasonPack {
		entry.Completed = j.Volume
	}
	quoted := j.quoted(s)
	entry.CanPreview = enabled && j.canQuote(q.limits) && s.validReviewFiles()
	if err := q.mirrorSettings(j); err != nil {
		entry.CanPreview, entry.Message = false, err.Error()
	}
	entry.CanApprove = entry.CanPreview && quoted && j.RetryReason != "price_changed"
	if entry.CanApprove {
		if err := q.reviewLimit(j, s); err != nil {
			entry.CanApprove, entry.Message = false, err.Error()
		}
	}
	var total int64
	for i := range max(1, len(s.Parts)) {
		file := s.volume(i)
		f := reviewFile{Filename: file.Filename, ImportName: file.releaseName(), Size: file.Size, Episode: s.Episode, EpisodeID: s.episodeID(), Title: s.VerifiedEpisode.Title}
		if len(s.Parts) > 0 {
			f.Part = i + 1
		}
		if cost, ok := j.PriorCosts[i]; ok {
			f.PriorCharge = cost != 0
			if cost >= 0 {
				f.Previous = &cost
			}
		}
		if i < len(j.PreviousCosts) && j.PreviousCosts[i] >= 0 {
			f.Previous = &j.PreviousCosts[i]
		}
		if s.SeasonPack {
			f.Episode = i + 1
		}
		if s.Variant != nil {
			f.EpisodeID = s.Variant.Episodes[i]
		} else if s.SeasonPack && len(j.ReviewEpisodes) == len(s.Parts) {
			f.EpisodeID = j.ReviewEpisodes[i]
		}
		if quoted && j.TransferCosts[i] >= 0 {
			f.Maximum = &j.TransferCosts[i]
			if i >= j.firstUnpaid() {
				total += *f.Maximum
				f.NeedsTransfer = *f.Maximum > 0
			}
		} else {
			f.NeedsTransfer = i >= j.firstUnpaid()
		}
		if report != nil {
			history, err := q.store.attempts(ctx, attemptFilter{file: &file, limit: 3})
			if err != nil {
				history = attemptPage{Unavailable: true}
			}
			f.History = &history
		}
		entry.Files = append(entry.Files, f)
	}
	if quoted {
		entry.Maximum = &total
		if report != nil && report.Estimated != nil {
			balance := max(0, *report.Estimated-total)
			left := max(0, balance-report.Reserve-reserveMargin)
			entry.Balance, entry.Headroom = &balance, &left
		}
	}
	return entry
}

// Quote outside the queue lock. A concurrent decision or another preview
// invalidates this snapshot before it can replace the reviewed ceilings.
func (q *Queue) preview(ctx context.Context, id, revision string) (Job, error) {
	j, err := q.store.Job(id)
	if err != nil || !j.currentReview(revision) || !q.enabled || !j.canQuote(q.limits) || q.mirrorSettings(j) != nil {
		return Job{}, errReview
	}
	s, err := q.store.Source(j.SourceID)
	original := s
	s.reviewEpisodes = j.ReviewEpisodes
	if err != nil || !j.validReview(s) || !s.validReviewFiles() || q.checkEligibility(ctx, &s) != nil {
		return Job{}, errReview
	}
	// A legacy TVmaze ticket may predate episode IDs. Only a new
	// preview may bind it, keeping the original signed source immutable.
	if !s.sameLibraryMatch(original) {
		s, err = q.store.SaveSource(s)
		if err != nil {
			return Job{}, err
		}
	}
	before := j.MirrorLookup.evidence()
	q.prepareMirrors(&j, s, false)
	costs, quoteErr := q.reviewQuote(ctx, &s, j)
	q.actionMu.Lock()
	defer q.actionMu.Unlock()
	var updated Job
	err = q.store.Mutate(id, func(current *Job) error {
		if q.active[id] != nil || !current.currentReview(revision) || current.SourceID != j.SourceID || current.firstUnpaid() != j.firstUnpaid() {
			return errReview
		}
		// A cancelled preview can tighten the price but never authorize it.
		if quoteErr == nil {
			quoteErr = ctx.Err()
		}
		if quoteErr != nil {
			conflict := j.holdCopyConflict(quoteErr)
			if !conflict && !current.lowersPrice(costs) && before == s.reviewMirrors.evidence() {
				return quoteErr
			}
		}
		current.ReviewCopies = j.ReviewCopies
		current.ReviewKind = j.ReviewKind
		current.RetryReason, current.RetryVolume = j.RetryReason, j.RetryVolume
		current.MirrorLookup = s.reviewMirrors
		// A failed refresh can still discover a pending or ambiguous copy.
		// Invalidate the old price and require a successful preview.
		if quoteErr != nil {
			current.invalidateQuote(costs)
			current.Error = errNoQuote.Error()
		} else {
			if s.ID != current.SourceID {
				if _, err := q.store.Source(s.ID); err != nil {
					return errReview
				}
				current.SourceID = s.ID
			}
			if current.RetryReason == "price_changed" {
				current.RetryReason = "price_review"
			}
			for i, old := range current.TransferCosts {
				if i >= current.firstUnpaid() && i < len(costs) && old >= 0 && costs[i] > old {
					current.rememberPrices(nil)
					break
				}
			}
			current.TransferCosts = costs
			current.ReviewEpisodes = s.reviewEpisodes
			current.QuotedHost = s.quotedHost
			if !current.quoted(s) {
				return errReview
			}
		}
		if quoteErr == nil && (current.RetryReason == "copy_conflict" || current.Error == errReviewPrice.Error() || current.Error == reviewUpgradeMessage || current.Error == errNoQuote.Error() || current.Error == errThreshold.Error()) {
			current.Error = ""
		}
		current.ReviewRevision++
		updated = *current
		return nil
	})
	if err == nil && quoteErr != nil {
		return Job{}, errReview
	}
	return updated, err
}

func approvalError(w http.ResponseWriter, code int, msg string) {
	send(w, code, map[string]string{"error": msg}, "application/json")
}

func (a *App) listApprovals(w http.ResponseWriter, r *http.Request) {
	const kind = "application/json"
	ctx := r.Context()

	if r.Method != "GET" {
		w.Header().Set("Allow", "GET")
		approvalError(w, 405, "method not allowed")
		return
	}
	params, err := url.ParseQuery(r.URL.RawQuery)
	offset, e1 := number(params, "offset")
	limit, e2 := number(params, "limit")
	if err != nil || e1 != nil || e2 != nil || len(params["offset"]) > 1 || len(params["limit"]) > 1 || limit > 100 || params.Has("limit") && limit == 0 {
		approvalError(w, 400, "invalid offset or limit")
		return
	}
	if limit == 0 {
		limit = 50
	}
	report, err := a.Queue.transferReport(ctx, 1)
	if err != nil {
		approvalError(w, 503, "transfer statistics unavailable")
		return
	}
	jobs, err := a.Store.Jobs()
	if err != nil {
		approvalError(w, 503, "queue unavailable")
		return
	}
	entries := []approval{}
	total := 0
	for _, j := range jobs {
		if !j.needsApproval() {
			continue
		}
		if total >= offset && len(entries) < limit {
			entries = append(entries, a.Queue.reviewEntry(ctx, j, &report))
		}
		total++
	}
	send(w, 200, map[string]any{
		"approvals": entries, "total": total, "offset": offset, "as_of": a.Queue.now().UTC(),
		"estimated_balance_bytes": report.Estimated, "minimum_balance_bytes": report.Reserve,
		"settlement_review_required": report.ReviewRequired, "daily_budget": report.Budget,
		"approval_threshold_bytes": a.Queue.reviewAbove,
	}, kind)
}

func (a *App) serveApprovals(w http.ResponseWriter, r *http.Request) {
	const kind = "application/json"

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	if r.URL.Path == approvalsPath {
		a.listApprovals(w, r.WithContext(ctx))
		return
	}
	id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, approvalsPath+"/"), "/")
	if !jobIDPattern.MatchString(id) || action != "approve" && action != "reject" && action != "preview" {
		approvalError(w, 404, "not found")
		return
	}
	if r.Method != "POST" {
		w.Header().Set("Allow", "POST")
		approvalError(w, 405, "method not allowed")
		return
	}
	var input struct {
		Revision uint64 `json:"review_revision"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	d.DisallowUnknownFields()
	if d.Decode(&input) != nil || input.Revision == 0 || d.Decode(new(any)) != io.EOF {
		approvalError(w, 400, "expected a review_revision")
		return
	}
	revision := strconv.FormatUint(input.Revision, 10)
	if _, err := a.Store.Job(id); err != nil {
		approvalError(w, 404, "unknown job")
		return
	}
	var err error
	var updated Job
	if action == "preview" {
		updated, err = a.Queue.preview(ctx, id, revision)
	} else {
		err = a.Queue.action(id, action, false, revision)
	}
	if errors.Is(err, errReview) || errors.Is(err, ErrDisabled) {
		approvalError(w, 409, errReview.Error())
		return
	}
	if err != nil {
		approvalError(w, 503, "approval action unavailable")
		return
	}
	response := map[string]any{"job_id": id, "action": action}
	if action == "preview" {
		report, reportErr := a.Queue.transferReport(ctx, 1)
		if reportErr != nil {
			report = transferReport{}
		}
		response["review_revision"] = updated.ReviewRevision
		response["approval"] = a.Queue.reviewEntry(ctx, updated, &report)
	}
	send(w, 200, response, kind)
}
