package adapter

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
)

func (a *App) Search(ctx context.Context, p url.Values) ([]Source, error) {
	requested, err := parseCategories(p.Get("cat"))
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"season", "ep", "year"} {
		if _, err := number(p, key); err != nil {
			return nil, err
		}
	}
	for _, key := range []string{"rid", "tvmazeid"} {
		if p.Get(key) != "" {
			return nil, errors.New("ID search is unavailable; use a title query")
		}
	}
	if p.Get("tvdbid") != "" && a.Catalog == nil {
		return nil, errors.New("TVDB search requires optional Sonarr configuration")
	}
	var rows []Source
	movieID := p.Get("imdbid") != "" || p.Get("tmdbid") != ""
	if movieID && a.radarr == nil {
		return nil, errors.New("ID search is unavailable; use a title query")
	}
	if movieID && (p.Get("tvdbid") != "" || p.Get("t") == "tvsearch" || p.Get("season") != "" || p.Get("ep") != "") {
		return nil, errors.New("invalid search query")
	}
	if strings.TrimSpace(p.Get("q")) == "" && p.Get("tvdbid") == "" && !movieID {
		if a.Discovery != nil {
			rows, err = a.Discovery.Releases()
		}
	} else if a.Catalog != nil && (p.Get("t") == "tvsearch" || p.Get("tvdbid") != "") {
		rows, err = a.searchTV(ctx, p)
	} else if a.radarr != nil && (movieID || p.Get("t") == "movie" || movieCategories(requested)) {
		rows, err = a.searchRadarr(ctx, p)
	} else {
		rows, err = a.searchGeneral(ctx, p)
	}
	if err != nil {
		return nil, err
	}
	out := []Source{}
	for _, row := range rows {
		id := row.CategoryID()
		if p.Get("t") == "movie" && id/1000 != 2 {
			continue
		}
		if p.Get("t") == "tvsearch" && id/1000 != 5 {
			continue
		}
		if matchesCategory(id, requested) {
			out = append(out, row)
		}
	}
	return out, nil
}

func (a *App) searchGeneral(ctx context.Context, p url.Values) ([]Source, error) {
	query := strings.TrimSpace(p.Get("q"))
	if query == "" || len(query) > 500 || strings.ContainsAny(query, "\x00\r\n") {
		return nil, errors.New("invalid search query")
	}
	if p.Get("t") == "tvsearch" {
		season, _ := number(p, "season")
		ep, _ := number(p, "ep")
		if p.Get("season") != "" {
			query += " S" + pad(season)
		}
		if p.Get("ep") != "" {
			query += "E" + pad(ep)
		}
	}
	if p.Get("t") == "movie" && p.Get("year") != "" {
		query += " " + p.Get("year")
	}
	key := "general:" + p.Get("t") + ":" + p.Get("season") + ":" + p.Get("ep") + ":" + query
	rows, err := a.search(ctx, key, query, func(src *Source) bool {
		if p.Get("t") != "tvsearch" || (p.Get("season") == "" && p.Get("ep") == "") {
			return true
		}
		match := episodePattern.FindStringSubmatch(src.Filename)
		if len(match) == 0 || multiEpisode.MatchString(src.Filename) {
			return false
		}
		season, _ := strconv.Atoi(match[2])
		ep, _ := strconv.Atoi(match[3])
		wantSeason, _ := number(p, "season")
		wantEP, _ := number(p, "ep")
		return (p.Get("season") == "" || season == wantSeason) && (p.Get("ep") == "" || ep == wantEP)
	})
	if err != nil {
		return nil, err
	}
	return a.hostResults(rows)
}
