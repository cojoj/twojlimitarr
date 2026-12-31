package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

var (
	errHostsUnavailable    = fail("TwojLimit rejected all matching hosts")
	errReleaseUnavailable  = fail("release unavailable on all checked hosts")
	errRecentlyUnavailable = errors.New("release recently unavailable; search for another release")
	errGrabConflict        = errors.New("another grab already owns this download")
)

// An inferred directory does not mean that Arr owns the grab. Remember the
// original release even if fallback later pins a different source.
func (src Source) recoveryID(category string) string {
	if src.SeasonPack || src.correctedEpisode() || len(src.Parts) != 0 || !videoFile(src.Filename) {
		return ""
	}
	if src.SeriesID > 0 && category == "tv" || src.MovieID > 0 && category == "movies" {
		return src.ID
	}
	return ""
}

func (q *Queue) recoveryAllowed(j Job) bool {
	if !q.enabled || !q.failureRecovery || !q.limits.requiresQuote() || j.RecoverySourceID == "" {
		return false
	}
	return j.Category == "tv" && q.catalog != nil || j.Category == "movies" && q.radarr != nil
}

// Recheck after the last host check in case the item was imported or
// unmonitored meanwhile.
func (q *Queue) canReportFailure(ctx context.Context, j Job, src Source) bool {
	return q.recoveryAllowed(j) && j.RecoverySourceID == src.recoveryID(j.Category) && q.eligible(ctx, src) == nil
}

// Run before starting workers or serving history. Re-enabling recovery must
// never publish an old failure that Arr did not see before the opt-out.
func (q *Queue) RetireDisabledRecovery() error {
	jobs, err := q.store.Jobs()
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if j.RecoverySourceID == "" || q.recoveryAllowed(j) || j.Status == "Completed" || j.Status == "Deleted" {
			continue
		}
		j.RecoverySourceID = ""
		if err := writeJob(q.store.db, j); err != nil {
			return err
		}
	}
	return nil
}

// A retry may have reset AttemptID. Any prior reservation, even one whose
// response was lost, rules out automatic replacement.
func (s *Store) neverSubmitted(j Job) bool {
	if len(j.PriorCosts) != 0 || j.AttemptID != 0 || j.Server != nil || j.Downloaded != 0 || j.Validator != "" {
		return false
	}
	var submitted bool
	err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM transfer_attempts WHERE job_id=?)", j.ID).Scan(&submitted)
	return err == nil && !submitted
}

func (j Job) reportedFailure() bool {
	return j.Archived && j.Status == "Failed" && j.RecoverySourceID != "" && j.UnavailableUntil != 0
}

type sourceURLs map[string]bool

// Only compare the scheme and authority case-insensitively. Keep the
// original path, escaping, query and fragment byte-for-byte, including signatures.
func sourceURLKey(raw string) string {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return raw
	}
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	scheme = strings.ToLower(scheme)
	host := strings.ToLower(rest[:end])
	switch scheme {
	case "https":
		host = strings.TrimSuffix(host, ":443")
	case "http":
		host = strings.TrimSuffix(host, ":80")
	}
	return scheme + "://" + host + rest[end:]
}

func (files sourceURLs) contains(src Source) bool {
	if len(files) == 0 {
		return false
	}
	for _, m := range src.Mirrors {
		if files[sourceURLKey(m.URL)] {
			return true
		}
	}
	for _, part := range src.Parts {
		if files[sourceURLKey(part.URL)] {
			return true
		}
	}
	return files[sourceURLKey(src.URL)]
}

// Keep rejected links out of warm search results and RSS even after Arr
// removes the history entry. The original source includes every checked mirror.
func (s *Store) unavailableFiles(now int64) (sourceURLs, error) {
	if now == 0 {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT sources.data FROM jobs JOIN sources
		ON sources.id=json_extract(CAST(jobs.data AS TEXT),'$.SourceID')
		WHERE jobs.archived=1 AND json_extract(CAST(jobs.data AS TEXT),'$.UnavailableUntil')>?`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := make(map[string]bool)
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var src Source
		if err := json.Unmarshal(raw, &src); err != nil {
			return nil, err
		}
		files[sourceURLKey(src.URL)] = true
		for _, m := range src.Mirrors {
			files[sourceURLKey(m.URL)] = true
		}
	}
	return files, rows.Err()
}

func (q *Queue) recoveryTime() int64 {
	if !q.failureRecovery {
		return 0
	}
	return q.now().Unix()
}
