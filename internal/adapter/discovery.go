package adapter

import (
	"context"
	"errors"
	"log"
	"sort"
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
		// Only fixed messages may reach logs or the admin health response.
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
	eligible             map[string]Candidate
	tv                   tvIndex
	movieCount           int
	ready                bool
	started, lastSuccess time.Time
	lastError            string
}

func NewDiscovery(a *App, since time.Time) *Discovery {
	return &Discovery{app: a, since: since, started: time.Now()}
}
func (d *Discovery) Refresh(ctx context.Context, now time.Time) (err error) {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()
	updated := false
	defer func() {
		if err != nil && !updated {
			d.mu.Lock()
			d.ready = false
			d.lastError = err.Error()
			d.mu.Unlock()
		}
	}()
	var catalogErr error
	var candidates []Candidate
	var index tvIndex
	healthy := false
	var tvProfiles qualityProfiles
	if d.app.Catalog != nil {
		if d.app.Config.SonarrUpgrades {
			var e error
			tvProfiles, e = d.app.Catalog.QualityProfiles(ctx)
			if e != nil {
				tvProfiles = nil
				catalogErr = &discoveryError{stage: "sonarr quality profiles", cause: e}
			}
		}
		episodes, shows, e := d.app.Catalog.Candidates(ctx, d.since, now, tvProfiles)
		if e != nil {
			catalogErr = &discoveryError{stage: "sonarr catalog", cause: e}
		} else {
			healthy = true
			index = indexTV(shows, d.app.tvTitles)
			candidates = append(candidates, episodes...)
		}
	}
	if d.app.radarr != nil {
		var movieProfiles qualityProfiles
		if d.app.Config.RadarrUpgrades {
			var e error
			movieProfiles, e = loadProfiles(ctx, d.app.radarr)
			if e != nil {
				catalogErr = errors.Join(catalogErr, &discoveryError{stage: "radarr quality profiles", cause: e})
			}
		}
		movies, e := d.app.radarr.candidates(ctx, d.since, now, movieProfiles)
		if e != nil {
			catalogErr = errors.Join(catalogErr, &discoveryError{stage: "radarr catalog", cause: e})
		} else {
			healthy = true
			candidates = append(candidates, movies...)
		}
	}
	if !healthy && catalogErr != nil {
		return &catalogOutage{catalogErr}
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
	eligible := map[string]Candidate{}
	history := sync.OnceValues(d.app.Store.Releases)
	var firstSeen map[releaseKey]time.Time
	retainedUpgrades := sync.OnceValues(func() (map[string]bool, error) {
		stored, e := history()
		if e != nil {
			return nil, &discoveryError{stage: "state releases", cause: e}
		}
		keys := make(map[string]bool)
		for _, src := range stored {
			if src.SeriesID > 0 && src.isUpgrade() {
				keys[src.Key()] = true
			}
		}
		return keys, nil
	})
	verified := make(map[int]upgradeTargets)
	count, movieCount := 0, 0
	for _, v := range candidates {
		if _, ok := eligible[v.Key()]; ok {
			continue
		}
		due := !pending.covers(v.Source) && now.Sub(checked[v.Key()]) >= time.Hour && count < 10
		if v.SeriesID > 0 && v.isUpgrade() {
			// The calendar omits unmonitored and out-of-window siblings.
			// Check the full series for both new and persisted upgrade results.
			if !due {
				retained, e := retainedUpgrades()
				if e != nil {
					return e
				}
				if !retained[v.Key()] {
					continue
				}
			}
			targets, loaded := verified[v.SeriesID]
			if !loaded {
				var e error
				targets, e = d.app.Catalog.UpgradeTargets(ctx, v.show, tvProfiles)
				if e != nil {
					targets = nil
					catalogErr = errors.Join(catalogErr, &discoveryError{stage: "sonarr series files", cause: e})
				}
				verified[v.SeriesID] = targets
			}
			if targets[[2]int{v.Season, v.Episode}] != v.Upgrade {
				continue
			}
		}
		eligible[v.Key()] = v
		if v.movie != nil {
			movieCount++
		}
		if !due {
			continue
		}
		count++
		var rows []Source
		var e error
		stage := "episode search"
		if v.movie != nil {
			stage = "movie search"
			rows, e = d.app.searchMovie(ctx, v.movie, v.movie.Title, v.movie.Year)
		} else {
			var targets upgradeTargets
			if v.isUpgrade() {
				targets = upgradeTargets{{v.Season, v.Episode}: v.Upgrade}
			}
			rows, e = d.app.searchEpisodes(ctx, index, nil, v.show, v.Season, v.Episode, "", false, targets)
		}
		if e != nil {
			if err = d.app.Store.Record(v.Key(), nil, now); err != nil {
				return &discoveryError{stage: "state record failed search", cause: err}
			}
			return &discoveryError{stage: stage, cause: e}
		}
		if d.app.Config.HostFallbackEnabled && len(rows) > 0 {
			// Carry the original date forward before retention removes old URLs.
			if firstSeen == nil {
				stored, e := history()
				if e != nil {
					return &discoveryError{stage: "state releases", cause: e}
				}
				firstSeen = make(map[releaseKey]time.Time)
				for _, s := range stored {
					// Store.Releases returns newest first.
					firstSeen[s.releaseKey()] = s.Published
				}
			}
			for i := range rows {
				rows[i].Published = firstSeen[rows[i].releaseKey()]
			}
		}
		if err = d.app.Store.Record(v.Key(), rows, now); err != nil {
			return &discoveryError{stage: "state record releases", cause: err}
		}
	}
	// A restart clears the in-memory TMDB cache while persisted releases
	// can still be in the provider search cooldown.
	if d.app.tvTitles != nil && len(index) > 0 && len(checked) > 0 {
		stored, e := history()
		if e != nil {
			return &discoveryError{stage: "state releases", cause: e}
		}
		needed := map[int]bool{}
		for _, src := range stored {
			if _, ok := eligible[src.Key()]; ok && src.SeriesID > 0 && !pending.covers(src) && !index.matches(src) {
				needed[src.SeriesID] = true
			}
		}
		// Slow metadata lookups must not hold up the whole feed on restart.
		restore, cancel := context.WithTimeout(ctx, 15*time.Second)
		for _, v := range candidates {
			if len(needed) == 0 || restore.Err() != nil {
				break
			}
			if !needed[v.SeriesID] {
				continue
			}
			index.enrich(restore, v.show, d.app.tvTitles)
			delete(needed, v.SeriesID)
		}
		cancel()
	}
	d.mu.Lock()
	d.tv = index
	d.eligible = eligible
	d.movieCount = movieCount
	d.ready = true
	d.lastError = ""
	if catalogErr != nil {
		d.lastError = catalogErr.Error()
	}
	d.lastSuccess = now
	updated = true
	d.mu.Unlock()
	return catalogErr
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
	unavailable, e := d.app.Store.unavailableFiles(d.app.Queue.recoveryTime())
	if e != nil {
		return nil, e
	}
	out := []Source{}
	type feedKey struct {
		releaseKey
		url string
	}
	seen := map[feedKey]int{}
	grouped := d.app.Config.HostFallbackEnabled
	for _, s := range rows {
		if unavailable.contains(s) || s.checkArchive(d.app.Config.ArchiveExtractionEnabled) != nil {
			continue
		}
		v, ok := d.eligible[s.Key()]
		m := v.movie
		if !ok || s.Upgrade != v.Upgrade || pending.covers(s) || (m != nil && !m.matchesSource(s)) || (m == nil && !d.tv.matches(s)) {
			continue
		}
		key := feedKey{releaseKey: s.releaseKey()}
		if !grouped || len(s.Parts) > 0 {
			key.url = s.URL
		}
		if i, ok := seen[key]; ok {
			current := &out[i]
			if d.preferSnapshot(s, *current) {
				*current, s = s, *current
			}
			if s.Published.Before(current.Published) {
				current.Published = s.Published
			}
			continue
		}
		seen[key] = len(out)
		out = append(out, s)
	}
	d.app.rankHosts(out)
	return out, nil
}

func (d *Discovery) preferSnapshot(candidate, current Source) bool {
	// With fallback off, prefer a standalone result over a historical group.
	if !d.app.Config.HostFallbackEnabled && (len(candidate.Mirrors) == 0) != (len(current.Mirrors) == 0) {
		return len(candidate.Mirrors) == 0
	}
	if candidate.lastSeen != current.lastSeen {
		return candidate.lastSeen > current.lastSeen
	}
	hosts := d.app.Config.PreferredHosts
	return candidate.primary().rank(hosts) < current.primary().rank(hosts)
}

func (d *Discovery) Health() (map[string]any, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	last := d.lastSuccess
	if last.IsZero() {
		last = d.started
	}
	stale := time.Since(last) > time.Hour
	return map[string]any{"enabled": true, "since": d.since, "ready": d.ready, "eligible_episodes": len(d.eligible) - d.movieCount, "eligible_movies": d.movieCount, "last_success": d.lastSuccess, "error": d.lastError, "stale": stale}, d.lastError == "" && !stale
}

// A complete outage occurs before any provider searches, so it is safe to retry early.
type catalogOutage struct{ error }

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
		var failure *catalogOutage
		if errors.As(err, &failure) {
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
