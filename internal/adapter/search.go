package adapter

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/unicode/norm"
)

type cachedSearch struct {
	Until    time.Time
	Rows     []Source
	SavedIDs []string
}
type App struct {
	Config    Config
	Store     *Store
	Provider  Provider
	Catalog   Catalog
	radarr    *Radarr
	tvTitles  *tvTranslations
	Queue     *Queue
	Discovery *Discovery
	requests  chan struct{}
	failures  failureLimiter
	balance   balanceCache
	searches  minuteLimit
	searchMu  sync.Mutex
	cache     map[string]cachedSearch
}

func NewApp(c Config, s *Store, p Provider, cat Catalog, q *Queue) *App {
	q.maxFileBytes, q.dailyBytes, q.maxQueue = c.MaxFileBytes, c.DailyBytes, c.MaxQueue
	q.workers = max(1, c.MaxConcurrentDownloads)
	q.detailedLogs = c.DetailedLogs
	q.limits = c.Limits
	q.serverDownloads = c.ServerDownloadsEnabled
	q.seasonPacks = c.SeasonPacksEnabled
	if c.SeasonPackVariants && c.SeasonPacksEnabled {
		q.packVariants = NewSonarr(c.SonarrURL, c.SonarrKey)
	}
	q.sonarrUpgrades = c.SonarrUpgrades
	q.correctNumbers = c.SonarrEpisodeCorrections
	q.radarrUpgrades = c.RadarrUpgrades
	q.archives = c.ArchiveExtractionEnabled
	q.hostFallback = c.HostFallbackEnabled
	q.failureRecovery = c.FailureRecoveryEnabled
	a := &App{
		Config: c, Store: s, Provider: p, Catalog: cat, Queue: q, cache: map[string]cachedSearch{},
		requests: make(chan struct{}, 32),
		balance:  balanceCache{slots: make(chan struct{}, 32), gate: make(chan struct{}, 1)},
	}
	if c.RadarrURL != "" {
		a.radarr = NewRadarr(c.RadarrURL, c.RadarrKey)
	}
	q.radarr = a.radarr
	if c.TMDBToken != "" {
		a.tvTitles = newTVTranslations(c.TMDBToken)
	}
	q.tvTitles = a.tvTitles
	if c.TVMazeSeasonTitles {
		q.tvmaze = newTVMaze(NewSonarr(c.SonarrURL, c.SonarrKey))
	}
	if c.SonarrEpisodeTitles {
		q.episodeTitles = NewSonarr(c.SonarrURL, c.SonarrKey)
	}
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
	if p.Get("season") == "" {
		season = anySeason
	}
	ep, _ := number(p, "ep")
	seasonSearch := season > 0 && !p.Has("ep") && !episodeToken.MatchString(normalizeEpisodeTokens(title))
	if m := episodePattern.FindStringSubmatch(title + "."); m != nil {
		title = strings.TrimRight(m[1], " ._-")
		s, _ := strconv.Atoi(m[2])
		e, _ := strconv.Atoi(m[3])
		if season != anySeason && season != s || ep > 0 && ep != e {
			return nil, nil
		}
		season, ep = s, e
	}
	shows, e := a.Catalog.Series(ctx)
	if e != nil {
		return nil, e
	}
	normalized := normalize(title)
	index := indexTV(shows, a.tvTitles)
	owner := index.owner(normalized, season)
	matches := []Series{}
	for _, s := range shows {
		match := tvdb != "" && strconv.Itoa(s.TVDB) == tvdb
		if tvdb == "" {
			match = owner > 0 && s.ID == owner
		}
		if match {
			matches = append(matches, s)
		}
	}
	if len(matches) == 0 && len(index[normalized]) == 0 && strings.TrimSpace(p.Get("q")) != "" {
		// A show outside the Sonarr library still gets a plain title search; the client judges the results.
		return a.searchGeneral(ctx, p)
	}
	if len(matches) != 1 {
		return []Source{}, nil
	}
	var targets upgradeTargets
	if a.Config.SonarrUpgrades {
		if !matches[0].Monitored {
			return nil, nil
		}
		// A profile outage disables replacements but leaves confirmed missing episodes searchable.
		profiles, err := a.Catalog.QualityProfiles(ctx)
		if err != nil {
			profiles = nil
		}
		targets, e = a.Catalog.UpgradeTargets(ctx, matches[0], profiles)
		if e != nil {
			return nil, errSonarrCheck
		}
	}
	return a.searchEpisodes(ctx, index, shows, matches[0], season, ep, title, seasonSearch, targets)
}

func (a *App) searchEpisodes(ctx context.Context, index tvIndex, shows []Series, show Series, season, ep int, requested string, seasonSearch bool, targets upgradeTargets) ([]Source, error) {
	packs := seasonSearch && a.Config.SeasonPacksEnabled
	suffix := ""
	if season != anySeason {
		suffix += " S" + pad(season)
	}
	if ep > 0 {
		suffix += "E" + pad(ep)
	}
	if show.ID <= 0 || !targets.includes(season, ep) {
		return nil, nil
	}
	names := index.enrich(ctx, show, a.tvTitles)
	var queries []string
	for _, title := range show.titles(season, names) {
		if index.owner(normalize(title), season) == show.ID {
			queries = append(queries, stripParens.Replace(title))
		}
	}
	key := normalize(requested)
	known := index.owner(key, season) == show.ID
	if known && key != normalize(show.Title) {
		queries = append([]string{stripParens.Replace(requested)}, queries...)
	}
	prefix := "tv:" + strconv.Itoa(show.ID) + ":" + strconv.Itoa(show.TVDB) + ":"
	// Only explicit season searches get a private, augmented index. RSS shares its index.
	var maze []mazeTitle
	var guide *episodeGuide
	if targets.includesMissing(season, ep) {
		if len(shows) > 0 {
			guide = a.Queue.episodeGuide(ctx, shows, show, season)
		}
		var err error
		maze, err = a.Queue.mazeTitles(ctx, shows, show, season, index)
		if err != nil {
			return nil, err
		}
	}
	for i, title := range maze {
		index.add(show, seriesTitle{Title: title.Name, Season: season})
		queries = slices.Insert(queries, min(i+1, len(queries)), title.Name)
		prefix += fmt.Sprintf("maze:%d:%t:%d:%q:%q:", title.ID, title.Review, title.Count, title.Parent, title.Name)
	}
	correct := a.Queue.correctNumbers && guide != nil && (seasonSearch || guide.missing[ep].ID != 0)
	queries = titleQueries(queries, suffix)
	// A search for E01 cannot find a file labeled E02. Reserve one
	// query for the season, shared across individual episode requests.
	seasonQuery := ""
	if correct && ep > 0 && index.owner(normalize(show.Title), season) == show.ID {
		if names := titleQueries([]string{stripParens.Replace(show.Title)}, " S"+pad(season)); len(names) > 0 {
			seasonQuery = names[0]
			queries = append(queries[:min(len(queries), maxTitleQueries-1)], seasonQuery)
		}
	}
	var outsideSeason []Source
	count := show.seasonCount(season)
	accept := func(query string, src *Source) bool {
		owner, parsed := index.episode(src.mediaName())
		if season != anySeason && season != parsed.season {
			return false
		}
		if owner.id != show.ID {
			if owner.id != 0 {
				return false
			}
			number, match := guide.identify(index, show, *src, parsed)
			if match.ID == 0 || !targets.includesMissing(parsed.season, number) {
				return false
			}
			if number != parsed.number {
				if !correct {
					return false
				}
				src.ImportName = correctedFilename(src.Filename, number)
				if src.ImportName == "" {
					return false
				}
				parsed.number = number
			}
			src.VerifiedEpisode = match
		}
		if ep > 0 && ep != parsed.number || query == seasonQuery && !src.correctedEpisode() {
			return false
		}
		for i, title := range maze {
			if owner.alias.Title != title.Name {
				continue
			}
			if parsed.number < 1 || parsed.number > title.Count || !src.singleVideo() {
				return false
			}
			src.MazeTitle = &maze[i]
			break
		}
		src.SeriesID, src.TVDB = show.ID, show.TVDB
		src.Season, src.Episode = parsed.season, parsed.number
		// Upgrade filtering drops unknown episodes before grouping. They
		// still disprove a complete release, even when hidden as singles.
		if packs && a.Config.SeasonPackVariants && targets != nil && (src.Episode < 1 || src.Episode > count) {
			outsideSeason = append(outsideSeason, *src)
		}
		return true
	}
	rows, err := a.collectQueries(ctx, prefix, queries, accept, func(src Source) bool {
		return !known || season != anySeason || index.owner(key, src.Season) == show.ID
	}, packs || correct, targets)
	if err != nil {
		return nil, err
	}
	if correct {
		rows = a.Queue.filterCorrections(ctx, index, rows)
	}
	if packs && len(rows) > 1 {
		rows, err = a.withSeasonPacks(ctx, index, show, season, rows, outsideSeason)
		if err != nil {
			return nil, err
		}
	}
	return a.hostResults(rows)
}

var stripParens = strings.NewReplacer("(", "", ")", "")
var foldPolish = strings.NewReplacer("ą", "a", "ć", "c", "ę", "e", "ł", "l", "ń", "n", "ó", "o", "ś", "s", "ź", "z", "ż", "z",
	"Ą", "A", "Ć", "C", "Ę", "E", "Ł", "L", "Ń", "N", "Ó", "O", "Ś", "S", "Ź", "Z", "Ż", "Z")

const maxTitleQueries = 4

// Prefer distinct titles over spelling variants.
func titleQueries(titles []string, suffix string) []string {
	var queries []string
	seen := map[string]bool{}
	for _, plain := range []bool{false, true} {
		for _, title := range titles {
			title = norm.NFC.String(strings.TrimSpace(title))
			if plain {
				title = foldPolish.Replace(title)
			}
			key := strings.ToLower(title)
			if seen[key] || len(title)+len(suffix) > 500 || strings.ContainsAny(title, "\x00\r\n") || normalize(title) == "" {
				continue
			}
			seen[key] = true
			queries = append(queries, title+suffix)
			if len(queries) == maxTitleQueries {
				return queries
			}
		}
	}
	return queries
}

func (a *App) collectQueries(ctx context.Context, prefix string, queries []string, accept func(string, *Source) bool, include func(Source) bool, collectAll bool, targets upgradeTargets) ([]Source, error) {
	var rows []Source
	files := map[string]bool{}
	for _, query := range queries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch, err := a.search(ctx, prefix+query, query, func(src *Source) bool { return accept(query, src) })
		if err != nil {
			// Stop on provider failure without discarding earlier matches.
			if len(rows) == 0 || errors.Is(err, errSaveResults) {
				return nil, err
			}
			break
		}
		batch, err = a.bindUpgrades(batch, targets)
		if err != nil {
			return nil, err
		}
		for _, src := range batch {
			// A caller's season-scoped alias must not narrow the shared cache
			// or let ineligible results consume the ranking and pagination limit.
			if include != nil && !include(src) {
				continue
			}
			if key := src.FileKey(); !files[key] {
				files[key] = true
				rows = append(rows, src)
				if !collectAll && len(rows) == 100 && len(a.Config.PreferredHosts) == 0 && !a.Config.HostFallbackEnabled {
					return rows, nil
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return rows, nil
}

var errSaveResults = errors.New("could not save search results")

func validSourceURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && u.User == nil && (u.Scheme == "http" || u.Scheme == "https")
}

func (a *App) search(ctx context.Context, key, query string, accept func(*Source) bool) ([]Source, error) {
	rows, err := a.providerSearch(ctx, key, query, accept)
	if err != nil || len(rows) == 0 || !a.Config.FailureRecoveryEnabled {
		return rows, err
	}
	unavailable, err := a.Store.unavailableFiles(a.Queue.recoveryTime())
	if err != nil {
		return nil, err
	}
	out := rows[:0]
	for _, row := range rows {
		if !unavailable.contains(row) {
			out = append(out, row)
		}
	}
	return out, nil
}

func (a *App) providerSearch(ctx context.Context, key, query string, accept func(*Source) bool) ([]Source, error) {
	a.searchMu.Lock()
	defer a.searchMu.Unlock()
	cached, err := a.providerCandidates(ctx, key, query)
	if err != nil {
		return nil, err
	}
	// Always bind a copy of the original candidate to the current library.
	// A previous search may have rejected it or issued a different ticket.
	rows := []Source{}
	seen := map[string]bool{}
	for i, src := range cached.Rows {
		if src.joinedSize() > maxExtractedBytes || !accept(&src) {
			continue
		}
		src, err = a.Store.saveSource(src, cached.SavedIDs[i])
		if err != nil {
			return nil, errSaveResults
		}
		cached.SavedIDs[i] = src.ID
		if !seen[src.ID] {
			rows = append(rows, src)
			seen[src.ID] = true
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return rows, nil
}

func (a *App) providerCandidates(ctx context.Context, key, query string) (cachedSearch, error) {
	now := time.Now()
	if cached, ok := a.cache[key]; ok && now.Before(cached.Until) {
		return cached, nil
	}
	if !a.searches.allow(now, 60) {
		return cachedSearch{}, errors.New("search rate limit reached")
	}
	results, err := a.Provider.Search(ctx, query)
	if err != nil {
		return cachedSearch{}, err
	}
	for key, cached := range a.cache {
		if now.After(cached.Until) {
			delete(a.cache, key)
		}
	}
	if len(a.cache) >= 256 {
		a.cache = map[string]cachedSearch{}
	}
	rows := searchSources(results[:min(len(results), 100)], a.Config.ArchiveExtractionEnabled)
	cached := cachedSearch{Until: now.Add(time.Minute), Rows: rows, SavedIDs: make([]string, len(rows))}
	a.cache[key] = cached
	return cached, nil
}

func pad(n int) string {
	v := strconv.Itoa(n)
	if n < 10 {
		return "0" + v
	}
	return v
}
