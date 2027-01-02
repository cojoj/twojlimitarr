package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Only fixed reason codes may leave the Arr client.
type arrItem struct {
	ID                           *int64
	DownloadID                   string
	EventType                    string
	SeriesID, EpisodeID, MovieID int
	DownloadClient               string
	Status, OutputPath           string
	TrackedDownloadState         string
	TrackedDownloadStatus        string
	StatusMessages               []struct{ Messages []string }
	Data                         struct {
		DownloadClientName string
		FileID             json.Number
	}
}

func (x arrItem) diagnostic() string {
	for _, status := range x.StatusMessages {
		for _, message := range status.Messages {
			switch strings.ToLower(message) {
			case "no audio tracks detected":
				return "no_audio"
			case "sample":
				return "sample"
			case "unable to parse file":
				return "unmatched_file"
			}
		}
	}
	return ""
}

func (v *importVerifier) queue(ctx context.Context, library string) ([]arrItem, error) {
	flag := "includeUnknownSeriesItems"
	if library == "radarr" {
		flag = "includeUnknownMovieItems"
	}
	return v.pages(ctx, "queue", url.Values{flag: {"true"}})
}

func (v *importVerifier) history(ctx context.Context, id string) ([]arrItem, error) {
	return v.pages(ctx, "history", url.Values{"downloadId": {id}})
}

func (v *importVerifier) pages(ctx context.Context, path string, params url.Values) ([]arrItem, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	invalid := errors.New("incomplete Arr response")
	params.Set("pageSize", "100")
	// nil signals an unavailable endpoint. An empty page is authoritative.
	items := []arrItem{}
	var total, size int
	var queueIDs map[int64]bool
	for page := 1; page <= 20; page++ {
		params.Set("page", strconv.Itoa(page))
		var result struct {
			Page, PageSize int
			TotalRecords   *int
			Records        []arrItem
		}
		if err := requestJSON(ctx, v.client, http.MethodGet, v.base+path+"?"+params.Encode(), nil, v.key, &result); err != nil {
			return nil, err
		}
		if result.Page != page || result.PageSize <= 0 || result.PageSize > 100 || result.Records == nil || result.TotalRecords == nil {
			return nil, invalid
		}
		if page == 1 {
			total, size = *result.TotalRecords, result.PageSize
			if path == "queue" && total > size {
				queueIDs = make(map[int64]bool)
			}
		}
		if size != result.PageSize || total != *result.TotalRecords || total > 2000 || len(result.Records) != min(size, total-len(items)) {
			return nil, invalid
		}
		// A shifting queue can repeat a row and skip a conflict without
		// changing the total. Episodes may share a download ID.
		if queueIDs != nil {
			for _, row := range result.Records {
				if row.ID == nil || queueIDs[*row.ID] {
					return nil, invalid
				}
				queueIDs[*row.ID] = true
			}
		}
		items = append(items, result.Records...)
		if len(items) == total {
			return items, nil
		}
	}
	return nil, invalid
}

func (r importRecord) target(x arrItem) (int, bool) {
	if r.Library == "radarr" {
		return x.MovieID, x.MovieID == r.MovieID && x.MovieID > 0 && x.SeriesID == 0 && x.EpisodeID == 0
	}
	return x.EpisodeID, x.MovieID == 0 && x.SeriesID == r.SeriesID && slices.Contains(r.EpisodeIDs, x.EpisodeID)
}

// Failures and ignored downloads outlive queue cleanup. Only a successful
// queue read can replace its transient warnings and identity conflicts.
// Target zero holds job-wide signals without an identifiable episode.
type importProblem struct {
	NeedsHistory bool   `json:"needs_history,omitempty"`
	Outcome      string `json:"outcome,omitempty"`
	Queue        string `json:"queue,omitempty"`
	Diagnostic   string `json:"diagnostic,omitempty"`
}

func (p importProblem) disputed() bool {
	return p.NeedsHistory || p.Queue == "identity_conflict"
}

// A mismatched client can still be attributed to an expected episode.
// Never persist arbitrary target IDs returned by the library.
func (r importRecord) conflictTarget(id int) int {
	ids := r.targets()
	if len(ids) == 1 {
		return ids[0]
	}
	if slices.Contains(ids, id) {
		return id
	}
	return 0
}

func (r *importRecord) observe(history, queue []arrItem, client string) {
	if r.Problems == nil {
		r.Problems = make(map[int]importProblem)
	}
	previous := make(map[int]int64)
	for _, m := range r.Matches {
		previous[m.Target] = m.File
	}
	if queue != nil {
		r.readQueue(queue, client)
	}
	files := r.readHistory(history, client, previous, queue != nil)
	seasonDisputed := r.Problems[0].disputed()
	r.Issue, r.Diagnostic = "", ""
	r.Matches = []importMatch{}
	for _, id := range r.targets() {
		p := r.Problems[id]
		file := previous[id]
		if file == 0 && !seasonDisputed && !p.disputed() {
			file = files[id]
		}
		if file > 0 {
			r.Matches = append(r.Matches, importMatch{id, file})
			if p.Queue == "identity_conflict" {
				// Don't reinstate a disputed old match just because the queue
				// was cleared while its history was unavailable.
				p.NeedsHistory = true
				r.Problems[id] = p
			} else if !seasonDisputed && !p.disputed() {
				delete(r.Problems, id)
			}
		}
	}
	for id, p := range r.Problems {
		if p.disputed() {
			r.Issue, r.Diagnostic = "identity_conflict", ""
			return
		}
		if id == 0 && len(r.Matches) == len(r.targets()) {
			delete(r.Problems, id)
			continue
		}
		r.considerIssue(p.Outcome, "")
		r.considerIssue(p.Queue, p.Diagnostic)
	}
}

func (r *importRecord) considerIssue(issue, diagnostic string) {
	// Keep the same advice when multiple targets arrive in a different order.
	if issueRank(issue) > issueRank(r.Issue) || issue == r.Issue && preferDiagnostic(diagnostic, r.Diagnostic) {
		r.Issue, r.Diagnostic = issue, diagnostic
	}
}

func preferDiagnostic(next, current string) bool {
	return next != "" && (current == "" || next < current)
}

// Only fresh, consistent evidence for the disputed target resolves a conflict.
// A different episode may finish long after the conflicting events expire.
func (r *importRecord) readHistory(rows []arrItem, client string, previous map[int]int64, queueChecked bool) map[int]int64 {
	files := make(map[int]int64)
	conflicts := make(map[int]bool)
	for _, x := range rows {
		if x.DownloadID != r.JobID {
			continue
		}
		switch x.EventType {
		case "downloadFolderImported", "downloadFailed", "downloadIgnored", "grabbed":
		default:
			continue
		}
		id, ok := r.target(x)
		if !ok || x.Data.DownloadClientName != client {
			conflicts[r.conflictTarget(id)] = true
			continue
		}
		switch x.EventType {
		case "downloadFailed", "downloadIgnored":
			p := r.Problems[id]
			if x.EventType == "downloadIgnored" {
				p.Outcome = "download_ignored"
			} else if p.Outcome == "" {
				p.Outcome = "download_failed"
			}
			r.Problems[id] = p
		case "downloadFolderImported":
			file, err := x.Data.FileID.Int64()
			if err != nil || file <= 0 || previous[id] != 0 && previous[id] != file || files[id] != 0 && files[id] != file {
				conflicts[id] = true
			} else {
				files[id] = file
			}
		}
	}
	for id := range conflicts {
		p := r.Problems[id]
		p.NeedsHistory = true
		r.Problems[id] = p
	}
	// A pack-wide conflict cannot be resolved by a different subset of
	// episodes on each check, or while the queue is unavailable.
	fullHistory := queueChecked && len(files) == len(r.targets()) && len(conflicts) == 0
	for _, p := range r.Problems {
		if p.Queue == "identity_conflict" {
			fullHistory = false
		}
	}
	for id, p := range r.Problems {
		if !conflicts[id] && (files[id] != 0 || id == 0 && fullHistory) {
			p.NeedsHistory = false
			r.Problems[id] = p
		}
	}
	return files
}

func issueRank(issue string) int {
	switch issue {
	case "identity_conflict":
		return 6
	case "import_blocked":
		return 5
	case "download_ignored":
		return 4
	case "download_failed":
		return 3
	case "queue_warning":
		return 2
	case "import_pending":
		return 1
	}
	return 0
}

func (x arrItem) queueIssue() string {
	switch strings.ToLower(x.TrackedDownloadState) {
	case "ignored":
		return "download_ignored"
	case "importblocked":
		return "import_blocked"
	case "failed", "failedpending":
		return "download_failed"
	}
	switch strings.ToLower(x.TrackedDownloadStatus) {
	case "warning", "error":
		return "queue_warning"
	}
	switch strings.ToLower(x.TrackedDownloadState) {
	case "importpending", "importing":
		return "import_pending"
	}
	return ""
}

func (r *importRecord) readQueue(rows []arrItem, client string) {
	for id, p := range r.Problems {
		p.Queue, p.Diagnostic = "", ""
		if p == (importProblem{}) {
			delete(r.Problems, id)
		} else {
			r.Problems[id] = p
		}
	}
	for _, x := range rows {
		if x.DownloadID != r.JobID {
			continue
		}
		id, known := r.target(x)
		issue := x.queueIssue()
		if x.DownloadClient != client || x.SeriesID != 0 && x.SeriesID != r.SeriesID || (x.EpisodeID != 0 || x.MovieID != 0) && !known {
			id, issue = r.conflictTarget(id), "identity_conflict"
		}
		if issue == "" {
			continue
		}
		p := r.Problems[id]
		if id == 0 && issue == "identity_conflict" {
			p.NeedsHistory = true
		}
		if issue == "download_ignored" || issue == "download_failed" && p.Outcome == "" {
			p.Outcome = issue
		}
		if issueRank(issue) > issueRank(p.Queue) {
			p.Queue, p.Diagnostic = issue, ""
		}
		if p.Queue == "import_blocked" && issue == p.Queue {
			if diagnostic := x.diagnostic(); preferDiagnostic(diagnostic, p.Diagnostic) {
				p.Diagnostic = diagnostic
			}
		}
		r.Problems[id] = p
	}
}
