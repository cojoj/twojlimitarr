package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fetchbay/internal/upstream"
)

func (a *App) retryImport(w http.ResponseWriter, r *http.Request, item importRecord, rows []arrItem, target int) {
	const kind = "application/json"
	fail := func(code int, msg string) { send(w, code, map[string]string{"error": msg}, kind) }
	if slices.Contains(item.RetryTargets, target) {
		fail(409, "retry already requested for this target, check Arr history")
		return
	}
	v := a.Queue.imports[item.Library]
	if !item.retryable(v, target) {
		fail(409, "target is not eligible for an import retry")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 100*time.Second)
	defer cancel()
	preview := a.Queue.previewImport(ctx, item.report(time.Now()), rows)
	file, ok := preview.files[target]
	if !ok {
		fail(409, "no verified candidate, check the import preview")
		return
	}
	if validate := a.Queue.validate; validate != nil && validate(ctx, file.path, filepath.Base(file.path)) != nil {
		fail(409, "media validation failed, check the file")
		return
	}
	rowID := item.trackedRow(rows, v.name, file)
	if rowID == 0 || !v.matchesWithoutTracking(ctx, file) {
		fail(409, "cannot confirm the file independently, use Manual Import in Arr")
		return
	}

	// Media inspection may take seconds. Check tracking and history again
	// before recording intent, including any intervening client cleanup.
	rows, err := v.queue(ctx, item.Library)
	v.check(ctx, &item, rows, err)
	if a.Store.saveImport(ctx, item) != nil {
		fail(503, "import record unavailable")
		return
	}
	if !item.retryable(v, target) || item.trackedRow(rows, v.name, file) != rowID || ctx.Err() != nil {
		fail(409, "import evidence changed, refresh before proceeding")
		return
	}
	if err := a.Queue.reserveImportRetry(item, file); err != nil {
		fail(409, "could not reserve import retry, check the job and file")
		return
	}
	command, err := v.scanFile(ctx, item, file.path)
	if err != nil {
		fail(502, "retry delivery uncertain, check Arr Activity and refresh the import")
		return
	}
	send(w, 202, map[string]any{"job_id": item.JobID, "target_id": target, "command_id": command}, kind)
}

func (r importRecord) retryable(v *importVerifier, target int) bool {
	return r.Scope == v.scope() && r.CheckError == "" && r.Issue == "import_blocked" &&
		slices.Contains(r.targets(), target) && r.Problems[target].Outcome == "" &&
		!slices.ContainsFunc(r.Matches, func(m importMatch) bool { return m.Target == target })
}

func (r importRecord) trackedRow(rows []arrItem, client string, file importFile) int64 {
	row := r.blockedTargets(rows, client)[file.target]
	if row == nil || row.ID == nil || !strings.EqualFold(row.Status, "completed") || row.OutputPath != filepath.Dir(file.path) {
		return 0
	}
	return *row.ID
}

// Arr can process a queued scan by filename if tracking disappears before
// execution. Require its independent, single-file interpretation to agree.
func (v *importVerifier) matchesWithoutTracking(ctx context.Context, file importFile) bool {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var files []manualFile
	endpoint := v.base + "manualimport?folder=" + url.QueryEscape(file.path)
	return requestJSON(ctx, v.client, http.MethodGet, endpoint, nil, v.key, &files) == nil &&
		len(files) == 1 && file.matches(files, "")
}

// Persist before dispatch. A crash or lost response must not allow a second
// command, even after restart. Only history can confirm an import.
func (q *Queue) reserveImportRetry(r importRecord, file importFile) error {
	return q.store.Mutate(r.JobID, func(j *Job) error {
		if j.Status != "Completed" || j.Archived || j.SourceID != file.source.ID || j.Import == nil ||
			j.Import.Scope != r.Scope || slices.Contains(j.Import.RetryTargets, file.target) {
			return errInterrupted
		}
		current, ok := q.importFile(*j, file.source, slices.Index(r.targets(), file.target), file.target)
		if !ok || file.path != current.path || !os.SameFile(file.info, current.info) || !file.info.ModTime().Equal(current.info.ModTime()) {
			return errInterrupted
		}
		j.Import.RetryTargets = append(j.Import.RetryTargets, file.target)
		return nil
	})
}

func (v *importVerifier) scanFile(ctx context.Context, r importRecord, path string) (int64, error) {
	name := "DownloadedEpisodesScan"
	if r.Library == "radarr" {
		name = "DownloadedMoviesScan"
	}
	body, err := json.Marshal(map[string]string{"name": name, "path": path, "downloadClientId": r.JobID, "importMode": "copy"})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.base+"command", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Api-Key", v.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Fetchbay/"+Version)
	var cmd struct {
		ID   int64
		Name string
		Body struct{ Path, DownloadClientID, ImportMode string }
	}
	if upstream.DoJSON(v.client, req, &cmd, 64<<10, http.StatusCreated) != nil || cmd.ID <= 0 || cmd.Name != name ||
		cmd.Body.Path != path || cmd.Body.DownloadClientID != r.JobID || !strings.EqualFold(cmd.Body.ImportMode, "copy") {
		return 0, errors.New("unconfirmed Arr command")
	}
	return cmd.ID, nil
}
