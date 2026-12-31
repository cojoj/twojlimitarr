package adapter

import (
	"context"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

const (
	errInvalidNumber clientError = "invalid search number"
	errInvalidQuery  clientError = "invalid search query"
	errIDSearch      clientError = "ID search is unavailable; use a title query"
)

type searchQuery struct {
	url.Values
	kind, title           string
	season, episode, year int
}

func (a *App) Search(ctx context.Context, values url.Values) ([]Source, error) {
	p := searchQuery{Values: values, kind: values.Get("t"), title: strings.TrimSpace(values.Get("q"))}
	requested, err := parseCategories(p.Get("cat"))
	if err != nil {
		return nil, err
	}
	if p.season, err = number(values, "season"); err != nil {
		return nil, err
	}
	if p.episode, err = number(values, "ep"); err != nil {
		return nil, err
	}
	if p.year, err = number(values, "year"); err != nil {
		return nil, err
	}
	if p.Get("rid") != "" || p.Get("tvmazeid") != "" {
		return nil, errIDSearch
	}
	if p.Get("tvdbid") != "" && a.Catalog == nil {
		return nil, clientError("TVDB search requires optional Sonarr configuration")
	}
	var rows []Source
	movieID := p.Get("imdbid") != "" || p.Get("tmdbid") != ""
	if movieID && a.radarr == nil {
		return nil, errIDSearch
	}
	if movieID && (p.Get("tvdbid") != "" || p.kind == "tvsearch" || p.Get("season") != "" || p.Get("ep") != "") {
		return nil, errInvalidQuery
	}
	if p.title == "" && p.Get("tvdbid") == "" && !movieID {
		if a.Discovery != nil {
			rows, err = a.Discovery.Releases()
		}
	} else if a.Catalog != nil && (p.kind == "tvsearch" || p.Get("tvdbid") != "") {
		rows, err = a.searchTV(ctx, p)
	} else if a.radarr != nil && (movieID || p.kind == "movie" || movieCategories(requested)) {
		rows, err = a.searchRadarr(ctx, p)
	} else {
		rows, err = a.searchGeneral(ctx, p)
	}
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(rows, func(row Source) bool {
		id := row.CategoryID()
		return p.kind == "movie" && id/1000 != 2 ||
			p.kind == "tvsearch" && id/1000 != 5 ||
			!matchesCategory(id, requested)
	}), nil
}

func (a *App) searchGeneral(ctx context.Context, p searchQuery) ([]Source, error) {
	query := p.title
	if query == "" || len(query) > 500 || strings.ContainsAny(query, "\x00\r\n") {
		return nil, errInvalidQuery
	}
	filterSeason := p.kind == "tvsearch" && p.Get("season") != ""
	filterEpisode := p.kind == "tvsearch" && p.Get("ep") != ""
	if filterSeason {
		query += " S" + pad(p.season)
	}
	if filterEpisode {
		query += "E" + pad(p.episode)
	}
	if p.kind == "movie" && p.Get("year") != "" {
		query += " " + p.Get("year")
	}
	key := "general:" + p.kind + ":" + p.Get("season") + ":" + p.Get("ep") + ":" + query
	rows, err := a.search(ctx, key, query, func(src *Source) bool {
		if !filterSeason && !filterEpisode {
			return true
		}
		match := episodePattern.FindStringSubmatch(src.Filename)
		if len(match) == 0 || multiEpisode.MatchString(src.Filename) {
			return false
		}
		season, _ := strconv.Atoi(match[2])
		ep, _ := strconv.Atoi(match[3])
		return (!filterSeason || season == p.season) && (!filterEpisode || ep == p.episode)
	})
	if err != nil {
		return nil, err
	}
	return a.hostResults(rows)
}
