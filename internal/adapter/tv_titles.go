package adapter

import (
	"cmp"
	"context"
	"slices"
	"strconv"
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

func (index tvIndex) episode(filename string) (titleOwner, int, int) {
	filename = episodeRevision.ReplaceAllString(normalizeEpisodeTokens(filename), "${1}")
	if !videoFile(filename) || multiEpisode.MatchString(filename) || len(episodeToken.FindAllString(filename, 2)) != 1 {
		return titleOwner{}, 0, 0
	}
	match := episodePattern.FindStringSubmatch(filename)
	if match == nil {
		return titleOwner{}, 0, 0
	}
	season, _ := strconv.Atoi(match[2])
	ep, _ := strconv.Atoi(match[3])
	return index.resolve(normalize(match[1]), season), season, ep
}

func (index tvIndex) matches(src Source) bool {
	owner, season, ep := index.episode(src.mediaName())
	return owner.id > 0 && owner.id == src.SeriesID && (src.TVDB == 0 || owner.tvdb == src.TVDB) &&
		season == src.Season && ep == src.Episode
}
