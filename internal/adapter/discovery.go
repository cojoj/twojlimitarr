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

// Each refresh builds a private snapshot. A partial catalog outage can still
// publish the healthy library, while a failed search invalidates the feed.
type discoveryBatch struct {
	history    func() (*releaseHistory, error)
	candidates []Candidate
	index      tvIndex
	profiles   qualityProfiles
	eligible   map[string]Candidate
	movieCount int
	warning    error
}

func (d *Discovery) Refresh(ctx context.Context, now time.Time) error {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()

	batch := discoveryBatch{history: sync.OnceValues(d.history)}
	err := d.loadCatalogs(ctx, now, &batch)
	if err == nil {
		err = d.refreshCandidates(ctx, now, &batch)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	d.ready = err == nil
	if err != nil {
		d.lastError = err.Error()
		return err
	}
	d.tv = batch.index
	d.eligible = batch.eligible
	d.movieCount = batch.movieCount
	d.lastSuccess = now
	d.lastError = ""
	if batch.warning != nil {
		d.lastError = batch.warning.Error()
	}
	return batch.warning
}

func (d *Discovery) loadCatalogs(ctx context.Context, now time.Time, b *discoveryBatch) error {
	healthy := false
	if d.app.Catalog != nil {
		if d.app.Config.SonarrUpgrades {
			var e error
			b.profiles, e = d.app.Catalog.QualityProfiles(ctx)
			if e != nil {
				b.profiles = nil
				b.warning = &discoveryError{stage: "sonarr quality profiles", cause: e}
			}
		}
		episodes, shows, e := d.app.Catalog.Candidates(ctx, d.since, now, b.profiles)
		if e != nil {
			b.warning = &discoveryError{stage: "sonarr catalog", cause: e}
		} else {
			healthy = true
			b.index = indexTV(shows, d.app.tvTitles)
			b.candidates = append(b.candidates, episodes...)
		}
	}
	if d.app.radarr != nil {
		var movieProfiles qualityProfiles
		if d.app.Config.RadarrUpgrades {
			var e error
			movieProfiles, e = loadProfiles(ctx, d.app.radarr)
			if e != nil {
				b.warning = errors.Join(b.warning, &discoveryError{stage: "radarr quality profiles", cause: e})
			}
		}
		movies, e := d.app.radarr.candidates(ctx, d.since, now, movieProfiles)
		if e != nil {
			b.warning = errors.Join(b.warning, &discoveryError{stage: "radarr catalog", cause: e})
		} else {
			healthy = true
			b.candidates = append(b.candidates, movies...)
		}
	}
	if !healthy && b.warning != nil {
		return &catalogOutage{b.warning}
	}
	return nil
}

// Sort references instead of moving entire sources and formatting their keys
// on every comparison. Titles checked least recently get the next search slots.
type scheduledCandidate struct {
	*Candidate
	key     string
	checked time.Time
}

func scheduleCandidates(candidates []Candidate, checked map[string]time.Time) []scheduledCandidate {
	order := make([]scheduledCandidate, len(candidates))
	for i := range candidates {
		key := candidates[i].Key()
		order[i] = scheduledCandidate{&candidates[i], key, checked[key]}
	}
	sort.Slice(order, func(i, j int) bool {
		if order[i].checked.Equal(order[j].checked) {
			return order[i].key < order[j].key
		}
		return order[i].checked.Before(order[j].checked)
	})
	return order
}

// Load at most one snapshot of old releases per refresh, and only if needed.
type releaseHistory struct {
	rows      []Source
	upgrades  map[string]bool
	firstSeen map[releaseKey]time.Time
}

func (d *Discovery) history() (*releaseHistory, error) {
	rows, err := d.app.Store.Releases()
	if err != nil {
		return nil, &discoveryError{stage: "state releases", cause: err}
	}
	h := &releaseHistory{rows: rows, upgrades: make(map[string]bool)}
	if d.app.Config.HostFallbackEnabled {
		h.firstSeen = make(map[releaseKey]time.Time)
	}
	for _, src := range rows {
		if src.SeriesID > 0 && src.isUpgrade() {
			h.upgrades[src.Key()] = true
		}
		if h.firstSeen != nil {
			// Releases are newest first. Keep the oldest date across mirrors.
			h.firstSeen[src.releaseKey()] = src.Published
		}
	}
	return h, nil
}

func (d *Discovery) refreshCandidates(ctx context.Context, now time.Time, b *discoveryBatch) error {
	checked, err := d.app.Store.Checks()
	if err != nil {
		return &discoveryError{stage: "state checks", cause: err}
	}
	pending, err := d.app.Store.Pending()
	if err != nil {
		return &discoveryError{stage: "state pending jobs", cause: err}
	}
	b.eligible = make(map[string]Candidate)
	verified := make(map[int]upgradeTargets)
	order := scheduleCandidates(b.candidates, checked)
	count := 0
	for _, v := range order {
		if _, ok := b.eligible[v.key]; ok {
			continue
		}
		due := count < 10 && now.Sub(v.checked) >= time.Hour && !pending.covers(v.Source)
		if v.SeriesID > 0 && v.isUpgrade() {
			if !due {
				h, err := b.history()
				if err != nil {
					return err
				}
				if !h.upgrades[v.key] {
					continue
				}
			}
			// The calendar omits unmonitored and out-of-window siblings.
			// Check the full series for both new and persisted upgrade results.
			targets, loaded := verified[v.SeriesID]
			if !loaded {
				targets, err = d.app.Catalog.UpgradeTargets(ctx, v.show, b.profiles)
				if err != nil {
					targets = nil
					b.warning = errors.Join(b.warning, &discoveryError{stage: "sonarr series files", cause: err})
				}
				verified[v.SeriesID] = targets
			}
			if targets[[2]int{v.Season, v.Episode}] != v.Upgrade {
				continue
			}
		}
		b.eligible[v.key] = *v.Candidate
		if v.movie != nil {
			b.movieCount++
		}
		if due {
			count++
			if err := d.recordCandidate(ctx, now, b, v); err != nil {
				return err
			}
		}
	}
	// A restart clears the in-memory TMDB cache while persisted releases
	// can still be in the provider search cooldown.
	if d.app.tvTitles != nil && len(b.index) > 0 && len(checked) > 0 {
		h, err := b.history()
		if err != nil {
			return err
		}
		b.restoreTitles(ctx, d.app.tvTitles, order, h.rows, pending)
	}
	return nil
}

func (d *Discovery) recordCandidate(ctx context.Context, now time.Time, b *discoveryBatch, v scheduledCandidate) error {
	var rows []Source
	var err error
	stage := "episode search"
	if v.movie != nil {
		stage = "movie search"
		rows, err = d.app.searchMovie(ctx, v.movie, v.movie.Title, v.movie.Year)
	} else {
		var targets upgradeTargets
		if v.isUpgrade() {
			targets = upgradeTargets{{v.Season, v.Episode}: v.Upgrade}
		}
		rows, err = d.app.searchEpisodes(ctx, b.index, nil, v.show, episodeQuery{season: v.Season, episode: v.Episode, targets: targets})
	}
	if err != nil {
		if recordErr := d.app.Store.Record(v.key, nil, now); recordErr != nil {
			return &discoveryError{stage: "state record failed search", cause: recordErr}
		}
		return &discoveryError{stage: stage, cause: err}
	}
	if d.app.Config.HostFallbackEnabled && len(rows) > 0 {
		h, err := b.history()
		if err != nil {
			return err
		}
		for i := range rows {
			rows[i].Published = h.firstSeen[rows[i].releaseKey()]
		}
	}
	if err := d.app.Store.Record(v.key, rows, now); err != nil {
		return &discoveryError{stage: "state record releases", cause: err}
	}
	return nil
}

func (b *discoveryBatch) restoreTitles(ctx context.Context, titles *tvTranslations, order []scheduledCandidate, stored []Source, pending pendingJobs) {
	needed := map[int]bool{}
	for _, src := range stored {
		if _, ok := b.eligible[src.Key()]; ok && src.SeriesID > 0 && !pending.covers(src) && !b.index.matches(src) {
			needed[src.SeriesID] = true
		}
	}
	// Slow metadata lookups must not hold up the whole feed on restart.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for _, v := range order {
		if len(needed) == 0 || ctx.Err() != nil {
			break
		}
		if needed[v.SeriesID] {
			b.index.enrich(ctx, v.show, titles)
			delete(needed, v.SeriesID)
		}
	}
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
