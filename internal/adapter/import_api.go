package adapter

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const importsPath = "/api/v1/imports"

type importReport struct {
	importRecord
	Status    string `json:"status"`
	Expected  int    `json:"expected"`
	Confirmed int    `json:"confirmed"`
	Missing   []int  `json:"missing_episode_ids,omitempty"`
	Disputed  []int  `json:"disputed_target_ids,omitempty"`
	Failed    []int  `json:"failed_target_ids,omitempty"`
	Ignored   []int  `json:"ignored_target_ids,omitempty"`
	Action    string `json:"action,omitempty"`
}

func (r importRecord) report(now time.Time) importReport {
	out := importReport{importRecord: r, Expected: len(r.targets()), Status: "pending"}
	out.Scope, out.Problems = "", nil
	if now.Sub(r.Completed) >= importPollWindow {
		out.Next = time.Time{}
	}
	for _, id := range r.targets() {
		p := r.Problems[id]
		if r.Problems[0].disputed() || p.disputed() {
			out.Disputed = append(out.Disputed, id)
			continue
		}
		if p.Outcome == "download_ignored" && p.Queue != "import_blocked" {
			out.Ignored = append(out.Ignored, id)
		} else if p.Outcome == "download_failed" || p.Queue == "download_failed" {
			out.Failed = append(out.Failed, id)
		}
		found := false
		for _, m := range r.Matches {
			if m.Target == id {
				found = true
				break
			}
		}
		if found {
			out.Confirmed++
		} else if r.Library == "sonarr" {
			out.Missing = append(out.Missing, id)
		}
	}
	switch {
	case r.Issue == "identity_conflict" || r.Issue == "configuration_changed":
		out.Status = "unverified"
	case r.complete():
		out.Status = "imported"
	case out.Confirmed > 0:
		out.Status = "partial"
	case r.Issue == "download_ignored":
		out.Status = "ignored"
	case r.Issue == "import_blocked" || r.Issue == "queue_warning":
		out.Status = "blocked"
	case r.Issue == "download_failed":
		out.Status = "failed"
	case now.Sub(r.Completed) >= 10*time.Minute:
		out.Status = "delayed"
	}
	switch {
	case r.Issue == "configuration_changed":
		out.Action = "Restore the original library URL and download client name to resume verification of this job."
	case r.Issue == "identity_conflict":
		out.Action = "Check the configured download client name and target IDs against Arr history before proceeding."
	case r.Issue == "download_ignored":
		out.Action = "Arr ignored this download. Inspect Activity and the files before deciding whether to import manually."
	case r.Diagnostic == "no_audio":
		out.Action = "Arr detected no audio tracks. Inspect the file and audio streams before attempting a manual import."
	case r.Diagnostic == "sample":
		out.Action = "Arr identified a sample. Check the duration and select the full video in Manual Import."
	case r.Diagnostic == "unmatched_file":
		out.Action = "Arr could not parse the filename. Verify the target and match it in Manual Import."
	case r.Issue == "import_blocked" || r.Issue == "queue_warning":
		out.Action = "Open Activity > Queue in Arr. Check the warning, shared path, permissions and file matching, then refresh."
	case r.Issue == "download_failed":
		out.Action = "Review the failure in Arr history and check existing files and prior charges before retrying."
	case out.Status == "partial":
		out.Action = "Check the missing episodes in Arr Activity and verify their files before importing manually."
	case out.Status == "delayed":
		out.Action = "Check Completed Download Handling, the client category and Arr history. A delay alone does not mean failure."
	case out.Status == "pending" && r.CheckError == "":
		out.Action = "Wait for Arr to process the download."
	}
	if r.CheckError != "" {
		out.Action = strings.TrimSpace(out.Action + " Check the library connection and API key, then refresh.")
	}
	return out
}

func (a *App) serveImports(w http.ResponseWriter, r *http.Request) {
	const kind = "application/json"
	fail := func(code int, msg string) { send(w, code, map[string]string{"error": msg}, kind) }
	if len(a.Queue.imports) == 0 {
		fail(404, "import verification disabled")
		return
	}
	if r.URL.Path != importsPath {
		a.refreshImport(w, r)
		return
	}
	if r.Method != "GET" {
		w.Header().Set("Allow", "GET")
		fail(405, "method not allowed")
		return
	}
	p, err := url.ParseQuery(r.URL.RawQuery)
	limit, offset := 50, 0
	valid := err == nil
	for key, vals := range p {
		if len(vals) != 1 || vals[0] == "" {
			valid = false
			break
		}
		switch key {
		case "job_id":
			valid = valid && jobIDPattern.MatchString(vals[0])
		case "limit", "offset":
			n, e := strconv.ParseUint(vals[0], 10, 31)
			valid = valid && e == nil
			if key == "limit" {
				limit = int(n)
				valid = valid && limit > 0 && limit <= 100
			} else {
				offset = int(n)
			}
		default:
			valid = false
		}
	}
	if !valid {
		fail(400, "invalid import filter")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	records, err := a.Store.importRecords(ctx, `AND (?='' OR id=?)
 AND json_extract(record,'$.library') IN (?,?)
 ORDER BY rtrim(json_extract(record,'$.completed_at'),'Z') DESC,id LIMIT ? OFFSET ?`,
		p.Get("job_id"), p.Get("job_id"), a.enabledLibrary("sonarr"), a.enabledLibrary("radarr"), limit+1, offset)
	if err != nil {
		fail(503, "import records unavailable")
		return
	}
	results := make([]importReport, 0, len(records))
	now := time.Now()
	for _, item := range records[:min(len(records), limit)] {
		results = append(results, a.Queue.imports[item.Library].report(item, now))
	}
	send(w, 200, map[string]any{"imports": results, "offset": offset, "has_more": len(records) > limit}, kind)
}

func (v *importVerifier) report(item importRecord, now time.Time) importReport {
	if item.Scope != v.scope() {
		item.Issue, item.Diagnostic, item.CheckError = "configuration_changed", "", ""
		item.Next = time.Time{}
	}
	return item.report(now)
}

func (a *App) enabledLibrary(name string) string {
	if a.Queue.imports[name] != nil {
		return name
	}
	return ""
}

func (a *App) refreshImport(w http.ResponseWriter, r *http.Request) {
	const kind = "application/json"
	fail := func(code int, msg string) { send(w, code, map[string]string{"error": msg}, kind) }
	id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, importsPath+"/"), "/")
	var target int
	if raw, retry := strings.CutPrefix(action, "retry/"); retry && a.Config.ImportRetryEnabled {
		n, err := strconv.ParseUint(raw, 10, 31)
		if err != nil || n == 0 || raw != strconv.FormatUint(n, 10) {
			fail(400, "expected one positive target ID")
			return
		}
		target = int(n)
	}
	if !jobIDPattern.MatchString(id) || target == 0 && action != "refresh" && action != "preview" {
		fail(404, "unknown import")
		return
	}
	if r.Method != "POST" {
		w.Header().Set("Allow", "POST")
		fail(405, "method not allowed")
		return
	}
	if r.URL.RawQuery != "" || r.ContentLength != 0 {
		fail(400, "expected an empty request")
		return
	}
	j, err := a.Store.Job(id)
	if err != nil || j.Import == nil || j.Import.JobID != id || a.Queue.imports[j.Import.Library] == nil {
		fail(404, "unknown import")
		return
	}
	v := a.Queue.imports[j.Import.Library]
	if !v.mu.TryLock() {
		w.Header().Set("Retry-After", "5")
		fail(429, "import check in progress")
		return
	}
	defer v.mu.Unlock()
	records, err := a.Store.importRecords(r.Context(), "AND id=?", id)
	if err != nil || len(records) != 1 {
		fail(503, "import record unavailable")
		return
	}
	item := records[0]
	var rows []arrItem
	if item.Scope == v.scope() {
		rows, err = v.queue(r.Context(), item.Library)
		v.check(r.Context(), &item, rows, err)
		if a.Store.saveImport(r.Context(), item) != nil {
			fail(503, "import record unavailable")
			return
		}
	}
	if target != 0 {
		a.retryImport(w, r, item, rows, target)
		return
	}
	report := v.report(item, time.Now())
	if action == "preview" {
		send(w, 200, a.Queue.previewImport(r.Context(), report, rows), kind)
		return
	}
	send(w, 200, report, kind)
}
