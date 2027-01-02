package adapter

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"fetchbay/internal/upstream"
)

// A saved grab must still resolve to the same show, title and review requirement.
type mazeTitle struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Count  int    `json:"count"`
	Parent string `json:"parent"`
	Review bool   `json:"review"`
}

type mazeSeason struct {
	Number                      int
	EpisodeOrder                *int
	Name, PremiereDate, EndDate string
}

type mazeShow struct {
	ID             int
	Name, Language string
	Externals      struct{ TheTVDB int }
	Embedded       struct {
		AKAs     []struct{ Name string }
		Seasons  []mazeSeason
		Episodes []struct {
			Season, Number int
			Airdate        string
		}
	} `json:"_embedded"`
}

type mazeEntry struct {
	show  *mazeShow
	until time.Time
}

type tvMaze struct {
	client  *http.Client
	sonarr  *Sonarr
	gate    chan struct{}
	next    time.Time
	cacheMu sync.Mutex
	cache   map[int]mazeEntry
}

func newTVMaze(s *Sonarr) *tvMaze {
	return &tvMaze{client: upstream.NewClient(), sonarr: s, gate: make(chan struct{}, 1), cache: make(map[int]mazeEntry)}
}

func (m *tvMaze) cached(id int) (*mazeShow, bool) {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	entry := m.cache[id]
	return entry.show, time.Now().Before(entry.until)
}

// Serialize cold lookups to share in-flight requests and pace traffic to TVmaze.
// Only public metadata is cached. Library ownership and dates are checked afresh.
func (m *tvMaze) fetch(ctx context.Context, id int) *mazeShow {
	if show, ok := m.cached(id); ok {
		return show
	}
	select {
	case m.gate <- struct{}{}:
		defer func() { <-m.gate }()
	case <-ctx.Done():
		return nil
	}
	if show, ok := m.cached(id); ok {
		return show
	}
	if wait := time.Until(m.next); wait > 0 {
		if wait > 500*time.Millisecond {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
	m.next = time.Now().Add(500 * time.Millisecond)
	url := fmt.Sprintf("https://api.tvmaze.com/shows/%d", id) + "?embed%5B%5D=seasons&embed%5B%5D=episodes&embed%5B%5D=akas"
	show := new(mazeShow)
	err := requestJSONLimit(ctx, m.client, http.MethodGet, url, nil, "", show, 2<<20)
	ttl := time.Hour
	if err != nil || show.ID != id {
		if ctx.Err() != nil {
			return nil
		}
		var status *upstreamHTTPError
		if errors.As(err, &status) && status.Status == http.StatusTooManyRequests {
			m.next = time.Now().Add(time.Minute)
		}
		show, ttl = nil, time.Minute
	}
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if len(m.cache) >= 128 {
		for key := range m.cache {
			delete(m.cache, key)
			break
		}
	}
	m.cache[id] = mazeEntry{show, time.Now().Add(ttl)}
	return show
}

func (m *tvMaze) lookup(ctx context.Context, shows []Series, show Series, season int, index tvIndex) []mazeTitle {
	if m == nil || len(shows) == 0 || show.TVMaze <= 0 || show.TVDB <= 0 || season <= 0 {
		return nil
	}
	count := show.seasonCount(season)
	if count == 0 {
		return nil
	}
	owners := 0
	for _, other := range shows {
		if other.ID == show.ID || other.TVDB == show.TVDB || other.TVMaze == show.TVMaze {
			owners++
		}
	}
	if owners != 1 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	data := m.fetch(ctx, show.TVMaze)
	if data == nil || data.Externals.TheTVDB != show.TVDB {
		return nil
	}
	titles, dates := data.titles(show.ID, season, count, index)
	if len(titles) == 0 || !m.sonarr.matchesDates(ctx, show.ID, season, dates) {
		return nil
	}
	return titles
}

func (s *Sonarr) matchesDates(ctx context.Context, id, season int, dates []string) bool {
	var rows []struct {
		SeriesID                    int
		SeasonNumber, EpisodeNumber int
		AirDate                     string
	}
	path := fmt.Sprintf("episode?seriesId=%d&seasonNumber=%d", id, season)
	if s.get(ctx, path, &rows) != nil || len(rows) != len(dates) {
		return false
	}
	seen := make([]bool, len(dates))
	for _, r := range rows {
		i := r.EpisodeNumber - 1
		if r.SeriesID != id || r.SeasonNumber != season || i < 0 || i >= len(dates) || seen[i] || r.AirDate != dates[i] {
			return false
		}
		seen[i] = true
	}
	return true
}

func (d *mazeShow) calendar(season, count int) (*mazeSeason, []string) {
	dates := make([]string, count)
	for _, e := range d.Embedded.Episodes {
		if e.Season != season {
			continue
		}
		if e.Airdate == "" || e.Number < 1 || e.Number > count || dates[e.Number-1] != "" {
			return nil, nil
		}
		dates[e.Number-1] = e.Airdate
	}
	for i, date := range dates {
		if _, err := time.Parse(time.DateOnly, date); err != nil || i > 0 && date < dates[i-1] {
			return nil, nil
		}
	}
	var found *mazeSeason
	for i := range d.Embedded.Seasons {
		s := &d.Embedded.Seasons[i]
		if s.Number != season {
			continue
		}
		if found != nil || (s.EpisodeOrder != nil && *s.EpisodeOrder != count) || s.PremiereDate != dates[0] || s.EndDate != dates[count-1] {
			return nil, nil
		}
		found = s
	}
	return found, dates
}

// A TVmaze-only show name needs an independent link to a title in Sonarr.
// Alternate names establish identity only. They are never searched themselves.
func (d *mazeShow) linkedByAlias(id, season int, index tvIndex) bool {
	matched := false
	for _, alias := range d.Embedded.AKAs {
		key := normalize(alias.Name)
		if len(index[key]) == 0 {
			continue
		}
		if index.owner(key, season) != id {
			return false
		}
		matched = true
	}
	return matched
}

func (d *mazeShow) titles(id, season, count int, index tvIndex) ([]mazeTitle, []string) {
	parent := normalize(d.Name)
	if !safeName(d.Name) || episodeToken.MatchString(normalizeEpisodeTokens(d.Name)) || !hasLetter.MatchString(parent) {
		return nil, nil
	}
	original := len(index[parent]) == 0
	if original {
		if utf8.RuneCountInString(parent) < 4 || genericSeason(d.Name) || !d.linkedByAlias(id, season, index) {
			return nil, nil
		}
	} else if index.owner(parent, season) != id {
		return nil, nil
	}
	s, dates := d.calendar(season, count)
	if s == nil {
		return nil, nil
	}
	var titles []mazeTitle
	if original {
		titles = append(titles, mazeTitle{ID: d.ID, Parent: d.Name, Name: d.Name, Count: count, Review: s.EpisodeOrder == nil})
	}
	title := d.qualify(s.Name, id, index)
	if title == nil || (season == 1 && title.Review) || normalize(title.Name) == parent || len(index[normalize(title.Name)]) != 0 {
		return titles, dates
	}
	for _, other := range d.Embedded.Seasons {
		if other.Number != season && (normalize(other.Name) == normalize(s.Name) || normalize(other.Name) == normalize(title.Name)) {
			return titles, dates
		}
	}
	title.Count, title.Parent = count, d.Name
	title.Review = title.Review || s.EpisodeOrder == nil
	return append(titles, *title), dates
}

var seasonLabel = regexp.MustCompile(`^(season|sezon|series|specials?|odcinek|part|chapter|volume|vol|czesc|rozdzial|complete|episode|extras|bonus|book|ksiega|s)(.*)$`)
var labelSeparator = regexp.MustCompile(`[^\pL\pN\pM]+`)
var labelDigits = regexp.MustCompile(`^\d+$`)
var labelNumber = regexp.MustCompile(`^(one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve|thirteen|fourteen|fifteen|sixteen|seventeen|eighteen|nineteen|twenty|thirty|first|second|third|fourth|fifth|sixth|seventh|eighth|ninth|tenth|pierwsz[ay]|drug[ai]|trzecia?|czwart[ay]|piat[ay]|szost[ay]|siodm[ay]|osm[ay]|dziewiat[ay]|dziesiat[ay])$`)
var romanNumber = regexp.MustCompile(`^m{0,3}(cm|cd|d?c{0,3})(xc|xl|l?x{0,3})(ix|iv|v?i{0,3})$`)

func genericSeason(name string) bool {
	key := normalize(name)
	if key == "" || romanNumber.MatchString(key) {
		return true
	}
	parts := seasonLabel.FindStringSubmatch(key)
	if parts == nil {
		return false
	}
	label, number := parts[1], parts[2]
	if labelDigits.MatchString(number) {
		return true
	}
	if label == "s" {
		return false
	}
	if number == "" || labelNumber.MatchString(number) {
		return true
	}
	// A joined Roman suffix needs explicit capitals ("PartII", not "Parti").
	if !romanNumber.MatchString(number) {
		return false
	}
	words := labelSeparator.Split(strings.TrimSpace(name), -1)
	return normalize(words[0]) == label || strings.HasSuffix(strings.TrimSpace(name), strings.ToUpper(number))
}

var namedYear = regexp.MustCompile(`^['’][0-9]{2}$`)
var hasLetter = regexp.MustCompile(`\pL`)

// A renamed season can keep a distinctive final word or acronym while
// changing the rest of the name. This is only a lead for manual review.
func renamedSeason(parent, name string) bool {
	before, after := strings.Fields(parent), strings.Fields(name)
	if len(before) < 2 || len(after) < 2 {
		return false
	}
	tail := before[len(before)-1]
	if tail != after[len(after)-1] || !titleWord.MatchString(tail) {
		return false
	}
	if !titleAcronym.MatchString(tail) && (utf8.RuneCountInString(tail) < 4 || genericSeason(tail)) {
		return false
	}
	switch tail {
	case "PL", "US", "UK", "TV", "HD", "UHD":
		return false
	}
	first := normalize(strings.Join(before[:len(before)-1], " "))
	prefix := strings.Join(after[:len(after)-1], " ")
	second := normalize(prefix)
	return first != second && !strings.HasPrefix(second, first) && !strings.HasPrefix(first, second) &&
		utf8.RuneCountInString(first) >= 4 && utf8.RuneCountInString(second) >= 4 &&
		hasLetter.MatchString(first) && hasLetter.MatchString(second) && !genericSeason(prefix)
}

var titleWord = regexp.MustCompile(`^\pL+$`)
var titleAcronym = regexp.MustCompile(`^[A-Z]{2,3}$`)

func (d *mazeShow) qualify(name string, id int, index tvIndex) *mazeTitle {
	if !safeName(name) || !safeName(d.Name) || episodeToken.MatchString(normalizeEpisodeTokens(name)) {
		return nil
	}
	root := d.Name
	suffix, full := strings.CutPrefix(name, root+" ")
	if !full && renamedSeason(root, name) {
		return &mazeTitle{ID: d.ID, Name: name, Review: true}
	}
	if !full {
		// A Polish show may be listed under its first subtitle. A later
		// subtitle alone is never a search term or permission to spend.
		stem, first, ok := strings.Cut(d.Name, ". ")
		if !ok || d.Language != "Polish" || strings.Contains(stem, ".") || strings.Contains(first, ". ") ||
			len(strings.Fields(first)) < 2 || len(strings.Fields(name)) < 2 || normalize(first) == normalize(name) {
			return nil
		}
		root, suffix = stem, name
		stemKey := normalize(stem)
		if strings.HasPrefix(normalize(name), stemKey) {
			return nil
		}
		for key := range index {
			if strings.HasPrefix(key, stemKey) && index.owner(key, anySeason) != id {
				return nil
			}
		}
	}
	key := normalize(suffix)
	if utf8.RuneCountInString(normalize(root)) < 4 || genericSeason(suffix) ||
		(!namedYear.MatchString(suffix) && (!hasLetter.MatchString(key) || utf8.RuneCountInString(key) < 3)) {
		return nil
	}
	qualified := root + " " + suffix
	if !safeName(qualified) {
		return nil
	}
	return &mazeTitle{ID: d.ID, Name: qualified, Review: !full}
}

func (q *Queue) verifyMazeTitle(ctx context.Context, src Source, shows []Series, show Series, index tvIndex) error {
	if !q.limits.requiresQuote() || src.isUpgrade() || src.TVDB != show.TVDB {
		return errSonarrCheck
	}
	index.enrich(ctx, show, q.tvTitles)
	current, err := q.mazeTitles(ctx, shows, show, src.Season, index)
	if err != nil || !slices.Contains(current, *src.MazeTitle) {
		return errSonarrCheck
	}
	for _, title := range current {
		index.add(show, seriesTitle{Title: title.Name, Season: src.Season})
	}
	return nil
}
