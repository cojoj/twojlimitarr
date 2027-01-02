package adapter

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const attemptsPath = "/api/v1/transfers/attempts"
const balancePath = "/api/v1/balance"

type balanceReading struct {
	Bytes   int64     `json:"balance_bytes"`
	Checked time.Time `json:"checked_at"`
}

type balanceCache struct {
	slots   chan struct{}
	gate    chan struct{}
	reading balanceReading
	until   time.Time
}

// Only the reporting endpoint uses this cache. Preflight checks must
// always read the provider and reconcile the spending estimate themselves.
func (a *App) readBalance(ctx context.Context) (balanceReading, bool) {
	if a.Queue.provider == nil {
		return balanceReading{}, false
	}
	c := &a.balance
	check, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case <-check.Done():
		return balanceReading{}, false
	case c.gate <- struct{}{}:
		defer func() { <-c.gate }()
	}
	if check.Err() != nil {
		return balanceReading{}, false
	}
	if time.Now().Before(c.until) {
		return c.reading, !c.reading.Checked.IsZero()
	}
	n, err := a.Queue.provider.Balance(check)
	now := time.Now()
	if err != nil || n < 0 {
		// Back off on upstream failures, never on a caller disconnect.
		if ctx.Err() == nil {
			c.reading = balanceReading{}
			c.until = now.Add(10 * time.Second)
		}
		return balanceReading{}, false
	}
	c.reading = balanceReading{Bytes: n, Checked: now.UTC()}
	c.until = now.Add(time.Minute)
	return c.reading, true
}

func (a *App) serveTransfers(w http.ResponseWriter, r *http.Request) {
	const jsonType = "application/json"
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		send(w, 405, map[string]string{"error": "method not allowed"}, jsonType)
		return
	}
	if r.URL.Path == attemptsPath {
		a.serveAttempts(w, r)
		return
	}
	if r.URL.Path == balancePath {
		if a.Queue.provider == nil {
			send(w, 409, map[string]string{"error": "balance unavailable without a transfer account"}, jsonType)
			return
		}
		reading, ok := a.readBalance(r.Context())
		if !ok {
			w.Header().Set("Retry-After", "10")
			send(w, 502, map[string]string{"error": "TwojLimit balance unavailable"}, jsonType)
			return
		}
		send(w, 200, reading, jsonType)
		return
	}
	days := 7
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err == nil && params.Has("days") {
		days, err = strconv.Atoi(params.Get("days"))
	}
	if err != nil || len(params["days"]) > 1 || days < 1 || days > 90 {
		send(w, 400, map[string]string{"error": "days must be an integer from 1 to 90"}, jsonType)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	report, err := a.Queue.transferReport(ctx, days)
	if err != nil {
		send(w, 503, map[string]string{"error": "transfer statistics unavailable"}, jsonType)
		return
	}
	send(w, 200, report, jsonType)
}

func (a *App) serveAttempts(w http.ResponseWriter, r *http.Request) {
	const jsonType = "application/json"
	params, err := url.ParseQuery(r.URL.RawQuery)
	f, ok := parseAttemptFilter(params)
	if err != nil || !ok {
		send(w, 400, map[string]string{"error": "invalid transfer history filter"}, jsonType)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if id := params.Get("file_job_id"); id != "" {
		j, src, err := scanClaim(a.Store.db.QueryRowContext(ctx, jobSources+" WHERE jobs.id=?", id))
		if errors.Is(err, sql.ErrNoRows) {
			send(w, 404, map[string]string{"error": "unknown job"}, jsonType)
			return
		}
		if err != nil || j.ID != id || src.ID != j.SourceID {
			send(w, 503, map[string]string{"error": "transfer history unavailable"}, jsonType)
			return
		}
		if f.part > max(1, len(src.Parts)) {
			send(w, 404, map[string]string{"error": "unknown file"}, jsonType)
			return
		}
		file := src.volume(f.part - 1)
		f.file = &file
		f.part = 0 // The same file can have a different position in another job.
	}
	page, err := a.Store.attempts(ctx, f)
	if err != nil {
		send(w, 503, map[string]string{"error": "transfer history unavailable"}, jsonType)
		return
	}
	send(w, 200, page, jsonType)
}

func parseAttemptFilter(p url.Values) (attemptFilter, bool) {
	f := attemptFilter{limit: 50}
	for k, v := range p {
		if len(v) != 1 || v[0] == "" {
			return f, false
		}
		switch k {
		case "job_id", "file_job_id":
			if !jobIDPattern.MatchString(v[0]) {
				return f, false
			}
		case "part", "limit", "before":
			n, err := strconv.ParseUint(v[0], 10, 63)
			if err != nil || n == 0 {
				return f, false
			}
			switch k {
			case "part":
				if n > maxVolumes {
					return f, false
				}
				f.part = int(n)
			case "limit":
				if n > 100 {
					return f, false
				}
				f.limit = int(n)
			case "before":
				f.before = int64(n)
			}
		default:
			return f, false
		}
	}
	f.jobID = p.Get("job_id")
	if p.Has("file_job_id") {
		return f, f.jobID == "" && f.part != 0
	}
	return f, f.jobID != "" || f.part == 0
}
