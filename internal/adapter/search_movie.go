package adapter

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var movieYear = regexp.MustCompile(`^(.+?)[ ._-]+[\[(]?((?:19|20)[0-9]{2})[\])]?$`)

func movieCategories(ids []int) bool {
	for _, id := range ids {
		if id/1000 != 2 {
			return false
		}
	}
	return len(ids) > 0
}

func imdbDigits(raw string) string {
	return strings.TrimPrefix(strings.ToLower(raw), "tt")
}

func validMovieID(s string) bool {
	id, err := strconv.ParseUint(s, 10, 31)
	return err == nil && id > 0 && len(s) <= 10
}

func (m movie) searchable() bool {
	return m.Year >= 1900 && m.Year < 2100 && len(m.Title) <= 490 && !strings.ContainsAny(m.Title, "\x00\r\n") && normalize(m.Title) != ""
}

func (m movie) matchesYear(year int) bool {
	return year > 0 && (year == m.Year || year == m.SecondaryYear)
}

func (m movie) matchesTitle(title string) bool {
	if title == "" {
		return false
	}
	if title == normalize(m.Title) || title == normalize(m.OriginalTitle) || title == normalize(m.PolishTitle) {
		return true
	}
	for _, alt := range m.AlternateTitles {
		if title == normalize(alt.Title) {
			return true
		}
	}
	return false
}

func (m movie) matchesTitleYear(name string) bool {
	// Try each year token because the title itself can contain a year.
	name = strings.ReplaceAll(name, "_", ".")
	for _, loc := range yearPattern.FindAllStringIndex(name, -1) {
		year, _ := strconv.Atoi(name[loc[0]:loc[1]])
		if m.matchesYear(year) && m.matchesTitle(normalize(name[:loc[0]])) {
			return true
		}
	}
	return false
}

// A dash can be part of the title. Only move a known release group,
// and only after trying the complete filename against Radarr.
func (m movie) releaseName(name string) string {
	if m.matchesTitleYear(name) {
		return name
	}
	group, rest, ok := strings.Cut(name, "-")
	if !ok || !strings.EqualFold(group, "classicalhd") || !safeName(rest) || strings.HasPrefix(rest, "-") || !m.matchesTitleYear(rest) {
		return ""
	}
	ext := filepath.Ext(rest)
	return strings.TrimSuffix(rest, ext) + "-" + group + ext
}

func (a *App) searchRadarr(ctx context.Context, p url.Values) ([]Source, error) {
	tmdb, imdb := p.Get("tmdbid"), imdbDigits(p.Get("imdbid"))
	if (tmdb != "" && !validMovieID(tmdb)) || (p.Get("imdbid") != "" && !validMovieID(imdb)) || len(p["tmdbid"]) > 1 || len(p["imdbid"]) > 1 {
		return nil, errors.New("invalid search number")
	}
	id, _ := strconv.Atoi(tmdb)
	byID := id > 0 || imdb != ""
	year, _ := number(p, "year")
	title := strings.TrimSpace(p.Get("q"))
	if len(title) > 500 || strings.ContainsAny(title, "\x00\r\n") {
		return nil, errors.New("invalid search query")
	}
	if !byID {
		if match := movieYear.FindStringSubmatch(title); match != nil {
			suffix, _ := strconv.Atoi(match[2])
			if year == 0 || year == suffix {
				title, year = match[1], suffix
			}
		}
	}
	normalized := normalize(title)
	movies, err := a.radarr.movies(ctx, id, false)
	if err != nil {
		return nil, err
	}
	var found *movie
	for i := range movies {
		m := &movies[i]
		if id > 0 && m.TMDB != id {
			continue
		}
		if imdb != "" && strings.TrimLeft(imdbDigits(m.IMDB), "0") != strings.TrimLeft(imdb, "0") {
			continue
		}
		if (!byID && !m.matchesTitle(normalized)) || (year != 0 && !m.matchesYear(year)) {
			continue
		}
		if found != nil {
			return []Source{}, nil
		}
		found = m
	}
	if found == nil && !byID {
		return a.searchGeneral(ctx, p)
	}
	if found == nil || !found.searchable() {
		return nil, nil
	}
	if !found.missing() {
		if !a.Config.RadarrUpgrades {
			return nil, nil
		}
		profiles, err := loadProfiles(ctx, a.radarr)
		if err != nil {
			return nil, errRadarrCheck
		}
		if !found.upgrade().belowCutoff(profiles) {
			return []Source{}, nil
		}
	}
	if !found.matchesTitle(normalized) || normalized == normalize(found.Title) {
		title = found.Title
	}
	if year == 0 {
		year = found.Year
	}
	return a.searchMovie(ctx, found, title, year)
}

func (a *App) searchMovie(ctx context.Context, m *movie, title string, year int) ([]Source, error) {
	titles := []string{title, m.Title, m.PolishTitle, m.OriginalTitle}
	key := fmt.Sprintf("movie:%d:%d:%s:", m.ID, m.TMDB, m.IMDB)
	var targets upgradeTargets
	if u := m.upgrade(); u != (upgradeTarget{}) {
		targets = upgradeTargets{{}: u}
	}
	rows, err := a.collectTitles(ctx, key, titles, " "+strconv.Itoa(year), func(src *Source) bool {
		if src.CategoryID() != 2000 {
			return false
		}
		if src.ID != "" {
			return m.matchesSource(*src)
		}
		return m.bindFile(src)
	}, nil, false, targets)
	if err != nil {
		return nil, err
	}
	return a.hostResults(rows)
}
