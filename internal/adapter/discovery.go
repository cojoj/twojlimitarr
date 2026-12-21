package adapter

import (
	"context"
	"errors"
	"log"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"
)

type discoveryError struct {
	stage string
	cause error
}

func (e *discoveryError) Error() string {
	reason := "operation failed"
	var status *upstreamHTTPError
	if errors.As(e.cause, &status) {
		reason = status.Error()
	} else {
		// Only fixed messages may reach logs or the unauthenticated health endpoint.
		switch e.cause.Error() {
		case "invalid upstream request", "upstream request failed", "upstream request canceled", "upstream connection refused", "upstream request timed out", "upstream DNS lookup failed", "invalid upstream response", "invalid upstream JSON", "TwojLimit rejected request", "TwojLimit authentication cooldown", "TwojLimit authentication failed", "invalid TwojLimit search response", "invalid TwojLimit search rows":
			reason = e.cause.Error()
		}
	}
	return e.stage + ": " + reason
}

type Discovery struct {
	app                  *App
	since                time.Time
	mu                   sync.Mutex
	refreshMu            sync.Mutex
	eligible             map[string]bool
	ready                bool
	started, lastSuccess time.Time
	lastError            string
}

func NewDiscovery(a *App, since time.Time) *Discovery {
	return &Discovery{app: a, since: since, started: time.Now(), eligible: map[string]bool{}}
}
func (d *Discovery) Refresh(ctx context.Context, now time.Time) (err error) {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()
	defer func() {
		if err != nil {
			d.mu.Lock()
			d.ready = false
			d.lastError = err.Error()
			d.mu.Unlock()
		}
	}()
	candidates, err := d.app.Catalog.Candidates(ctx, d.since, now)
	if err != nil {
		return &discoveryError{stage: "sonarr catalog", cause: err}
	}
	checked, err := d.app.Store.Checks()
	if err != nil {
		return &discoveryError{stage: "state checks", cause: err}
	}
	pending, err := d.app.Store.Pending()
	if err != nil {
		return &discoveryError{stage: "state pending jobs", cause: err}
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := checked[candidates[i].Key()], checked[candidates[j].Key()]
		if a.Equal(b) {
			return candidates[i].Key() < candidates[j].Key()
		}
		return a.Before(b)
	})
	eligible := map[string]bool{}
	count := 0
	for _, v := range candidates {
		eligible[v.Key()] = true
		if pending[v.Key()] || now.Sub(checked[v.Key()]) < time.Hour || count >= 10 {
			continue
		}
		count++
		rows, e := d.app.Search(ctx, url.Values{"tvdbid": {strconv.Itoa(v.TVDB)}, "season": {strconv.Itoa(v.Season)}, "ep": {strconv.Itoa(v.Episode)}})
		if e != nil {
			if err = d.app.Store.Record(v.Key(), nil, now); err != nil {
				return &discoveryError{stage: "state record failed search", cause: err}
			}
			return &discoveryError{stage: "episode search", cause: e}
		}
		if err = d.app.Store.Record(v.Key(), rows, now); err != nil {
			return &discoveryError{stage: "state record releases", cause: err}
		}
	}
	d.mu.Lock()
	d.eligible = eligible
	d.ready = true
	d.lastError = ""
	d.lastSuccess = now
	d.mu.Unlock()
	return nil
}
func (d *Discovery) Releases() ([]Source, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.ready || time.Since(d.lastSuccess) > time.Hour {
		return []Source{}, nil
	}
	rows, e := d.app.Store.Releases()
	if e != nil {
		return nil, e
	}
	pending, e := d.app.Store.Pending()
	if e != nil {
		return nil, e
	}
	out := []Source{}
	for _, s := range rows {
		if d.eligible[s.Key()] && !pending[s.Key()] {
			out = append(out, s)
		}
	}
	return out, nil
}
func (d *Discovery) Health() (map[string]any, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	last := d.lastSuccess
	if last.IsZero() {
		last = d.started
	}
	stale := time.Since(last) > time.Hour
	return map[string]any{"enabled": true, "since": d.since, "ready": d.ready, "eligible_episodes": len(d.eligible), "last_success": d.lastSuccess, "error": d.lastError, "stale": stale}, d.lastError == "" && !stale
}
func (d *Discovery) Run(ctx context.Context) {
	retry := 10 * time.Second
	failed := false
	for {
		if ctx.Err() != nil {
			return
		}
		err := d.Refresh(ctx, time.Now())
		if ctx.Err() != nil {
			return
		}
		delay := 15 * time.Minute
		var failure *discoveryError
		if errors.As(err, &failure) && failure.stage == "sonarr catalog" {
			// Catalog failures happen before provider searches; retrying cannot expand them.
			delay = retry
			retry = min(2*retry, time.Minute)
		} else {
			retry = 10 * time.Second
		}
		if err != nil {
			log.Printf("discovery refresh failed: %v; retry in %s", err, delay)
			failed = true
		} else if failed {
			log.Print("discovery refresh recovered")
			failed = false
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
