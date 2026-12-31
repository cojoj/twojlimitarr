package adapter

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

var resolutionSuffix = regexp.MustCompile(`(?i)^(.+?)[ ._-]+(?:480p|720p|1080p|2160p)[ ._-]+$`)

const releaseTag = `(?:multi|pl|dub|dual|nf|amzn|dsnp|hmax|web[ ._-]?(?:dl|rip)|bluray|hdtv|remux|(?:ddp?|eac3|ac3|aac|dts)(?:[0-9][.][0-9])?|[hx][ ._-]?26[45]|hevc|hdr|sdr|10bit)`

var releaseSuffix = regexp.MustCompile(`(?i)^(?:final[ ._-]+)?` + releaseTag + `(?:[ ._-]+` + releaseTag + `)*(?:-[a-z0-9]+)?$`)
var tagSeparators = regexp.MustCompile(`[^\pL\pN\pM-]+`)
var placeholderTitle = regexp.MustCompile(`^(?:tba|tbd|untitled|episode[0-9]*|odcinek[0-9]*)$`)

func resolutionBase(prefix string) string {
	m := resolutionSuffix.FindStringSubmatch(prefix)
	if m == nil {
		return ""
	}
	return normalize(m[1])
}

func episodeTitleKey(title string) string {
	var b strings.Builder
	for _, r := range norm.NFC.String(strings.ToLower(title)) {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

type episodeMatch struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
}

type episodeGuide struct {
	native  tvIndex
	count   int
	titles  map[string]int
	missing map[int]episodeMatch
}

// Sonarr's parser accepts the number even when the filename names a different
// episode. Require a complete season listing to rule out duplicate titles.
func (q *Queue) episodeGuide(ctx context.Context, shows []Series, show Series, season int) *episodeGuide {
	if q.episodeTitles == nil || show.ID <= 0 || show.TVDB <= 0 {
		return nil
	}
	owners := 0
	for _, s := range shows {
		if s.ID == show.ID || s.TVDB == show.TVDB {
			owners++
		}
	}
	count := show.monitoredEpisodeCount(season)
	if owners != 1 || count == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var rows []episode
	path := fmt.Sprintf("episode?seriesId=%d&seasonNumber=%d", show.ID, season)
	if q.episodeTitles.get(ctx, path, &rows) != nil || len(rows) != count {
		return nil
	}
	g := &episodeGuide{native: indexTV(shows, nil), count: count, titles: map[string]int{}, missing: map[int]episodeMatch{}}
	ids, numbers := map[int]bool{}, map[int]bool{}
	for _, r := range rows {
		key := episodeTitleKey(r.Title)
		if r.SeriesID != show.ID || r.Season != season || r.ID <= 0 || ids[r.ID] || r.Episode < 1 || r.Episode > count || numbers[r.Episode] || key == "" {
			return nil
		}
		ids[r.ID], numbers[r.Episode] = true, true
		if _, exists := g.titles[key]; exists {
			g.titles[key] = 0
		} else {
			g.titles[key] = r.Episode
		}
		aired, err := time.Parse(time.RFC3339, r.AirDate)
		if r.missing() && err == nil && !aired.IsZero() && !aired.After(q.now()) && !placeholderTitle.MatchString(key) {
			g.missing[r.Episode] = episodeMatch{ID: r.ID, Title: key}
		}
	}
	return g
}

func (g *episodeGuide) identify(index tvIndex, show Series, src Source, ep parsedEpisode) (int, episodeMatch) {
	if g == nil || ep.number < 1 || ep.number > g.count || src.isUpgrade() || src.SeasonPack || src.MazeTitle != nil || !src.singleVideo() {
		return 0, episodeMatch{}
	}
	if len(index[normalize(ep.prefix)]) != 0 {
		return 0, episodeMatch{}
	}
	base := resolutionBase(ep.prefix)
	if base == "" || g.native.owner(base, ep.season) != show.ID || index.owner(base, ep.season) != show.ID {
		return 0, episodeMatch{}
	}
	n := g.titleNumber(ep.tail)
	return n, g.missing[n]
}

// A word like "Final" can be part of a title. Conflicting interpretations
// must not select an episode just because its number matches.
func (g *episodeGuide) titleNumber(tail string) int {
	// Brackets and extra separators cannot turn release tags into a title.
	tail = strings.Trim(tagSeparators.ReplaceAllString(tail, "."), ".-")
	if releaseSuffix.MatchString(tail) {
		return 0
	}
	found := 0
	for i := 1; i <= len(tail); i++ {
		if i < len(tail) && (tail[i-1] != '.' && tail[i-1] != '-' || !releaseSuffix.MatchString(tail[i:])) {
			continue
		}
		if n, ok := g.titles[episodeTitleKey(tail[:i])]; ok {
			if n == 0 || found != 0 && n != found {
				return 0
			}
			found = n
		}
	}
	return found
}

func (q *Queue) verifyEpisodeTitle(ctx context.Context, src Source, shows []Series, show Series, index tvIndex) error {
	if !q.limits.requiresQuote() || src.TVDB != show.TVDB {
		return errSonarrCheck
	}
	index.enrich(ctx, show, q.tvTitles)
	owner, ep := index.episode(src.Filename)
	if owner.id != 0 || ep.season != src.Season {
		return errSonarrCheck
	}
	guide := q.episodeGuide(ctx, shows, show, ep.season)
	number, match := guide.identify(index, show, src, ep)
	if match != src.VerifiedEpisode || number != src.Episode {
		return errSonarrCheck
	}
	if src.correctedEpisode() {
		if !q.correctNumbers || ep.number == number || correctedFilename(src.Filename, number) != src.ImportName ||
			!q.validCorrection(ctx, src, ep.number) {
			return errSonarrCheck
		}
	} else if ep.number != number {
		return errSonarrCheck
	}
	return nil
}
