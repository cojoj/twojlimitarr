package adapter

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Include unmonitored shows too. A TVDB ID selects the show to search for,
// but the provider's filename must identify it independently.
type tvIndex map[string][]titleOwner

type titleOwner struct {
	id    int
	tvdb  int
	alias seriesTitle
}

func indexTV(shows []Series, translations *tvTranslations) tvIndex {
	index := make(tvIndex)
	for _, show := range shows {
		index.add(show, seriesTitle{Title: show.Title})
		for _, alias := range show.AlternateTitles {
			index.add(show, alias)
		}
		names := show.names()
		cached := translations.cached(show)
		index.add(show, seriesTitle{Title: cmp.Or(names.Polish, cached.Polish)})
		index.add(show, seriesTitle{Title: cmp.Or(names.Original, cached.Original)})
	}
	return index
}

func (index tvIndex) add(show Series, alias seriesTitle) {
	owner := titleOwner{show.ID, show.TVDB, alias}
	if key := normalize(alias.Title); key != "" && !slices.Contains(index[key], owner) {
		index[key] = append(index[key], owner)
	}
}

func (index tvIndex) enrich(ctx context.Context, show Series, t *tvTranslations) tvNames {
	names := show.names()
	if t != nil && (names.Polish == "" || names.Original == "") {
		extra := t.lookup(ctx, show)
		if names.Polish == "" {
			names.Polish = extra.Polish
			index.add(show, seriesTitle{Title: names.Polish})
		}
		if names.Original == "" {
			names.Original = extra.Original
			index.add(show, seriesTitle{Title: names.Original})
		}
	}
	return names
}

func (index tvIndex) owner(key string, season int) int {
	return index.resolve(key, season).id
}

func (index tvIndex) resolve(key string, season int) titleOwner {
	var owner titleOwner
	for _, claim := range index[key] {
		if !claim.alias.applies(season) {
			continue
		}
		if claim.id <= 0 || owner.id != 0 && (claim.id != owner.id || claim.tvdb != owner.tvdb) {
			return titleOwner{}
		}
		owner = claim
	}
	return owner
}

type parsedEpisode struct {
	prefix, tail   string
	season, number int
}

func (index tvIndex) episode(filename string) (titleOwner, parsedEpisode) {
	filename = episodeRevision.ReplaceAllString(normalizeEpisodeTokens(filename), "${1}")
	if !videoFile(filename) || multiEpisode.MatchString(filename) || len(episodeToken.FindAllString(filename, 2)) != 1 {
		return titleOwner{}, parsedEpisode{}
	}
	match := episodePattern.FindStringSubmatch(filename)
	if match == nil {
		return titleOwner{}, parsedEpisode{}
	}
	ep := parsedEpisode{prefix: match[1]}
	ep.season, _ = strconv.Atoi(match[2])
	ep.number, _ = strconv.Atoi(match[3])
	// Revisions and alternate markers change the byte offset of the title.
	stem := strings.TrimSuffix(filename, filepath.Ext(filename))
	if len(match[0]) < len(stem) {
		ep.tail = stem[len(match[0]):]
	}
	return index.resolve(normalize(ep.prefix), ep.season), ep
}

func (index tvIndex) matches(src Source) bool {
	owner, ep := index.episode(src.mediaName())
	return owner.id > 0 && owner.id == src.SeriesID && (src.TVDB == 0 || owner.tvdb == src.TVDB) &&
		ep.season == src.Season && ep.number == src.Episode
}
