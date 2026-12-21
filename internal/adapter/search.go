package adapter

import (
	"context"
	"errors"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type cachedSearch struct {
	Until time.Time
	Rows  []Source
}
type App struct {
	Config    Config
	Store     *Store
	Provider  Provider
	Catalog   Catalog
	radarr    *Radarr
	Queue     *Queue
	Discovery *Discovery
	requests  chan struct{}
	failures  failureLimiter
	searches  minuteLimit
	searchMu  sync.Mutex
	cache     map[string]cachedSearch
}

func NewApp(c Config, s *Store, p Provider, cat Catalog, q *Queue) *App {
	q.maxFileBytes, q.dailyBytes, q.maxQueue = c.MaxFileBytes, c.DailyBytes, c.MaxQueue
	q.detailedLogs = c.DetailedLogs
	q.limits = c.Limits
	q.serverDownloads = c.ServerDownloadsEnabled
	a := &App{requests: make(chan struct{}, 32), Config: c, Store: s, Provider: p, Catalog: cat, Queue: q, cache: map[string]cachedSearch{}}
	if c.RadarrURL != "" {
		a.radarr = NewRadarr(c.RadarrURL, c.RadarrKey)
	}
	q.radarr = a.radarr
	return a
}
func number(p url.Values, key string) (int, error) {
	if p.Get(key) == "" {
		return 0, nil
	}
	n, e := strconv.Atoi(p.Get(key))
	if e != nil || n < 0 || n > 9999 {
		return 0, errors.New("invalid search number")
	}
	return n, nil
}
func (a *App) searchTV(ctx context.Context, p url.Values) ([]Source, error) {
	title := strings.TrimSpace(p.Get("q"))
	tvdb := p.Get("tvdbid")
	season, _ := number(p, "season")
	ep, _ := number(p, "ep")
	if m := episodePattern.FindStringSubmatch(title + "."); m != nil {
		title = strings.TrimRight(m[1], " ._-")
		season, _ = strconv.Atoi(m[2])
		ep, _ = strconv.Atoi(m[3])
	}
	shows, e := a.Catalog.Series(ctx)
	if e != nil {
		return nil, e
	}
	matches := []Series{}
	for _, s := range shows {
		match := tvdb != "" && strconv.Itoa(s.TVDB) == tvdb
		if tvdb == "" {
			for _, t := range s.Titles() {
				if normalize(title) != "" && normalize(t) == normalize(title) {
					match = true
				}
			}
		}
		if match {
			matches = append(matches, s)
		}
	}
	if len(matches) == 0 && strings.TrimSpace(p.Get("q")) != "" {
		// A show outside the Sonarr library still gets a plain title search; the client judges the results.
		return a.searchGeneral(ctx, p)
	}
	if len(matches) != 1 {
		return []Source{}, nil
	}
	return a.searchEpisodes(ctx, matches[0], season, ep)
}

func (a *App) searchEpisodes(ctx context.Context, show Series, season, ep int) ([]Source, error) {
	query := strings.NewReplacer("(", "", ")", "").Replace(show.Title)
	if season > 0 {
		query += " S" + pad(season)
	}
	if ep > 0 {
		query += "E" + pad(ep)
	}
	aliases := map[string]bool{}
	for _, title := range show.Titles() {
		aliases[normalize(title)] = true
	}
	return a.search(ctx, "tv:"+strconv.Itoa(show.ID)+":"+query, query, func(src *Source) bool {
		if !videoFile(src.Filename) || multiEpisode.MatchString(src.Filename) {
			return false
		}
		match := episodePattern.FindStringSubmatch(src.Filename)
		if match == nil || !aliases[normalize(match[1])] {
			return false
		}
		seasonNumber, _ := strconv.Atoi(match[2])
		episodeNumber, _ := strconv.Atoi(match[3])
		if season > 0 && season != seasonNumber || ep > 0 && ep != episodeNumber {
			return false
		}
		src.SeriesID, src.Season, src.Episode = show.ID, seasonNumber, episodeNumber
		return true
	})
}

func validSourceURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && u.User == nil && (u.Scheme == "http" || u.Scheme == "https")
}

func (a *App) search(ctx context.Context, key, query string, accept func(*Source) bool) ([]Source, error) {
	a.searchMu.Lock()
	defer a.searchMu.Unlock()
	now := time.Now()
	if cached, ok := a.cache[key]; ok && now.Before(cached.Until) {
		// Library titles and years can change while a provider search is cached.
		rows := make([]Source, 0, len(cached.Rows))
		for _, src := range cached.Rows {
			if accept(&src) {
				rows = append(rows, src)
			}
		}
		return rows, nil
	}
	if !a.searches.allow(now, 60) {
		return nil, errors.New("search rate limit reached")
	}
	results, err := a.Provider.Search(ctx, query)
	if err != nil {
		return nil, err
	}
	rows := []Source{}
	seen := map[string]bool{}
	for _, row := range results[:min(len(results), 100)] {
		if !safeName(row.Filename) || row.Size <= 0 {
			continue
		}
		if !validSourceURL(row.URL) {
			continue
		}
		src := Source{Filename: row.Filename, Size: row.Size, URL: row.URL, Host: row.Host, Category: classify(row.Filename)}
		if !accept(&src) {
			continue
		}
		src, err = a.Store.SaveSource(src)
		if err != nil {
			return nil, errors.New("could not save search results")
		}
		if !seen[src.ID] {
			rows = append(rows, src)
			seen[src.ID] = true
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	for key, cached := range a.cache {
		if now.After(cached.Until) {
			delete(a.cache, key)
		}
	}
	if len(a.cache) >= 256 {
		a.cache = map[string]cachedSearch{}
	}
	a.cache[key] = cachedSearch{now.Add(time.Minute), rows}
	return append([]Source{}, rows...), nil
}

func pad(n int) string {
	v := strconv.Itoa(n)
	if n < 10 {
		return "0" + v
	}
	return v
}
