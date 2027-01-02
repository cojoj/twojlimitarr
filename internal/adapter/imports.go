package adapter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"fetchbay/internal/upstream"
)

// The snapshot is part of the completion write. Arr may clear SAB history
// before the first poll, and no library calls belong on the download path.
type importRecord struct {
	JobID        string                `json:"job_id"`
	Library      string                `json:"library"`
	Completed    time.Time             `json:"completed_at"`
	SeriesID     int                   `json:"series_id,omitempty"`
	EpisodeIDs   []int                 `json:"episode_ids,omitempty"`
	MovieID      int                   `json:"movie_id,omitempty"`
	RetryTargets []int                 `json:"retry_requested_target_ids,omitempty"`
	Matches      []importMatch         `json:"imports"`
	Checked      time.Time             `json:"checked_at,omitzero"`
	Next         time.Time             `json:"next_check_at,omitzero"`
	Issue        string                `json:"issue,omitempty"`
	Diagnostic   string                `json:"diagnostic,omitempty"`
	CheckError   string                `json:"check_error,omitempty"`
	Scope        string                `json:"scope,omitempty"`
	Problems     map[int]importProblem `json:"problems,omitempty"`
}

type importMatch struct {
	Target int   `json:"target_id"`
	File   int64 `json:"file_id"`
}

func (q *Queue) importTarget(j Job, src Source) *importRecord {
	r := &importRecord{JobID: j.ID, Completed: j.Finished.UTC(), Next: j.Finished.UTC(), Matches: []importMatch{}}
	switch {
	case src.MovieID > 0 && src.SeriesID == 0:
		r.Library, r.MovieID = "radarr", src.MovieID
	case src.SeriesID > 0 && src.MovieID == 0:
		r.Library, r.SeriesID = "sonarr", src.SeriesID
		if src.SeasonPack {
			ids := j.ReviewEpisodes
			if src.Variant != nil {
				ids = src.Variant.Episodes
			}
			if len(src.Parts) < 2 || !validReviewEpisodes(ids, len(src.Parts)) {
				return nil
			}
			r.EpisodeIDs = slices.Clone(ids)
		} else if id := src.episodeID(); id > 0 {
			r.EpisodeIDs = []int{id}
		} else {
			return nil
		}
	default:
		return nil
	}
	if q.imports[r.Library] == nil {
		return nil
	}
	r.Scope = q.imports[r.Library].scope()
	return r
}

func (r importRecord) targets() []int {
	if r.Library == "radarr" {
		return []int{r.MovieID}
	}
	return r.EpisodeIDs
}

type importVerifier struct {
	base, key, name string
	client          *http.Client
	mu              sync.Mutex
}

// Arr target IDs are local to a library. Key rotation doesn't change identity.
func (v *importVerifier) scope() string {
	sum := sha256.Sum256([]byte(v.base + "\x00" + v.name))
	return hex.EncodeToString(sum[:])
}

func importVerifiers(c Config) map[string]*importVerifier {
	out := map[string]*importVerifier{}
	for _, v := range []struct{ app, base, key, name string }{
		{"sonarr", c.SonarrURL, c.SonarrKey, c.SonarrImportClient},
		{"radarr", c.RadarrURL, c.RadarrKey, c.RadarrImportClient},
	} {
		if v.name != "" && v.base != "" {
			out[v.app] = &importVerifier{base: strings.TrimRight(v.base, "/") + "/api/v3/", key: v.key, name: v.name, client: upstream.NewClient()}
		}
	}
	return out
}

// Only the optional JSON field changes. Never extend archived job retention
// or restore a stale job snapshot after concurrent client cleanup.
func (s *Store) saveImport(ctx context.Context, r importRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.Job(r.JobID)
	if err != nil {
		return err
	}
	if j.Import == nil || j.ID != r.JobID {
		return errInvalidJobID
	}
	j.Import = &r
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "UPDATE jobs SET data=? WHERE id=?", data, r.JobID)
	return err
}

func (s *Store) importRecords(ctx context.Context, filter string, args ...any) ([]importRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, json_extract(CAST(data AS TEXT),'$.Import') AS record
 FROM jobs WHERE status IN ('Completed','Deleted') AND record IS NOT NULL `+filter, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := []importRecord{}
	for rows.Next() {
		var data []byte
		var id string
		var r importRecord
		if err := rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		if json.Unmarshal(data, &r) != nil || r.JobID != id || !jobIDPattern.MatchString(id) {
			return nil, errInvalidJobID
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

func (a *App) RunImportChecks(ctx context.Context) {
	var workers sync.WaitGroup
	for library, v := range a.Queue.imports {
		workers.Go(func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for ctx.Err() == nil {
				if err := a.pollImports(ctx, library, v); err != nil && ctx.Err() == nil {
					log.Print("could not update import checks")
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		})
	}
	workers.Wait()
}

const importPollWindow = 7 * 24 * time.Hour

// Stored times are UTC RFC3339Nano. Strip the trailing Z for text comparisons
// so a whole second sorts before its fractions without rounding nanoseconds.
func importTimeKey(t time.Time) string {
	return strings.TrimSuffix(t.UTC().Format(time.RFC3339Nano), "Z")
}

func (a *App) pollImports(ctx context.Context, library string, v *importVerifier) error {
	if !v.mu.TryLock() {
		return nil
	}
	defer v.mu.Unlock()
	now := time.Now()
	records, err := a.Store.importRecords(ctx, `AND json_extract(record,'$.library')=?
 AND json_extract(record,'$.scope')=?
 AND rtrim(json_extract(record,'$.completed_at'),'Z')>?
 AND rtrim(json_extract(record,'$.next_check_at'),'Z')<=?
 ORDER BY rtrim(json_extract(record,'$.next_check_at'),'Z'),id LIMIT 10`,
		library, v.scope(), importTimeKey(now.Add(-importPollWindow)), importTimeKey(now))
	if err != nil || len(records) == 0 {
		return err
	}
	queue, qerr := v.queue(ctx, library)
	for _, r := range records {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(r.Completed) >= importPollWindow {
			continue
		}
		v.check(ctx, &r, queue, qerr)
		if err := a.Store.saveImport(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

func (v *importVerifier) check(ctx context.Context, r *importRecord, queue []arrItem, qerr error) {
	rows, err := v.history(ctx, r.JobID)
	now := time.Now().UTC()
	r.Checked = now
	r.CheckError = ""
	r.observe(rows, queue, v.name)
	if err != nil {
		r.CheckError = "history_unavailable"
	} else if qerr != nil && !r.complete() {
		r.CheckError = "queue_unavailable"
	}
	age := now.Sub(r.Completed)
	switch {
	case r.complete() || age >= importPollWindow:
		r.Next = time.Time{}
	case age >= 24*time.Hour:
		r.Next = now.Add(time.Hour)
	case age >= time.Hour:
		r.Next = now.Add(15 * time.Minute)
	case age >= 10*time.Minute || r.CheckError != "":
		r.Next = now.Add(2 * time.Minute)
	default:
		r.Next = now.Add(30 * time.Second)
	}
	if !r.Next.Before(r.Completed.Add(importPollWindow)) {
		r.Next = time.Time{}
	}
}

func (r importRecord) complete() bool {
	return len(r.Matches) == len(r.targets()) && r.Issue != "identity_conflict"
}
