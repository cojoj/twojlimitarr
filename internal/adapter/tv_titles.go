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
	alias seriesTitle
}

func indexTV(shows []Series, translations *tvTranslations) tvIndex {
	index := make(tvIndex)
	for _, show := range shows {
		index.add(show.ID, seriesTitle{Title: show.Title})
		for _, alias := range show.AlternateTitles {
			index.add(show.ID, alias)
		}
		names := show.names()
		cached := translations.cached(show)
		index.add(show.ID, seriesTitle{Title: cmp.Or(names.Polish, cached.Polish)})
		index.add(show.ID, seriesTitle{Title: cmp.Or(names.Original, cached.Original)})
	}
	return index
}

func (index tvIndex) add(id int, alias seriesTitle) {
	owner := titleOwner{id, alias}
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
			index.add(show.ID, seriesTitle{Title: names.Polish})
		}
		if names.Original == "" {
			names.Original = extra.Original
			index.add(show.ID, seriesTitle{Title: names.Original})
		}
	}
	return names
}

func (index tvIndex) owner(key string, season int) int {
	id := 0
	for _, claim := range index[key] {
		if !claim.alias.applies(season) {
			continue
		}
		if claim.id <= 0 || id != 0 && claim.id != id {
			return 0
		}
		id = claim.id
	}
	return id
}

func (index tvIndex) episode(filename string) (int, int, int) {
	if !videoFile(filename) || multiEpisode.MatchString(filename) {
		return 0, 0, 0
	}
	match := episodePattern.FindStringSubmatch(filename)
	if match == nil {
		return 0, 0, 0
	}
	season, _ := strconv.Atoi(match[2])
	ep, _ := strconv.Atoi(match[3])
	return index.owner(normalize(match[1]), season), season, ep
}

func (index tvIndex) matches(src Source) bool {
	id, season, ep := index.episode(src.mediaName())
	return id > 0 && id == src.SeriesID && season == src.Season && ep == src.Episode
}
