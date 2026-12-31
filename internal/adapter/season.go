package adapter

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const errSeasonOverlap clientError = "season pack overlaps another download"
const errSeasonUnavailable clientError = "season pack is disabled or no longer eligible"

type sonarrSeason struct {
	Number     int  `json:"seasonNumber"`
	Monitored  bool `json:"monitored"`
	Statistics struct {
		Total int `json:"totalEpisodeCount"`
	} `json:"statistics"`
}

func (show Series) seasonCount(number int) int {
	count := show.monitoredEpisodeCount(number)
	if count < 2 || count > maxVolumes {
		return 0
	}
	return count
}

func (show Series) monitoredEpisodeCount(number int) int {
	if !show.Monitored || number <= 0 {
		return 0
	}
	count := 0
	for _, s := range show.Seasons {
		if s.Number != number {
			continue
		}
		if count != 0 || !s.Monitored || s.Statistics.Total <= 0 {
			return 0
		}
		count = s.Statistics.Total
	}
	return count
}

// A partial episode listing must never turn an incomplete release into a pack.
func (s *Sonarr) MissingSeason(ctx context.Context, series, season, count int, now time.Time) ([]int, error) {
	var rows []episode
	if err := s.get(ctx, fmt.Sprintf("episode?seriesId=%d&seasonNumber=%d", series, season), &rows); err != nil {
		return nil, err
	}
	if len(rows) != count {
		return nil, nil
	}
	ids := make([]int, count)
	seen := make([]bool, count)
	for _, r := range rows {
		if r.SeriesID != series || r.Season != season || r.Episode < 1 || r.Episode > count || seen[r.Episode-1] {
			return nil, nil
		}
		aired, err := time.Parse(time.RFC3339, r.AirDate)
		if !r.missing() || err != nil || aired.IsZero() || aired.After(now) {
			return nil, nil
		}
		seen[r.Episode-1] = true
		ids[r.Episode-1] = r.ID
	}
	return ids, nil
}

type seasonRelease struct{ title, ext, host, domain string }

func seasonIdentity(s Source) (seasonRelease, string, bool) {
	name := s.Filename
	m := episodePattern.FindStringSubmatch(name)
	if s.VerifiedEpisode.ID != 0 || s.isUpgrade() || m == nil || !videoFile(name) || len(s.Parts) > 0 || !safeName(name) || !validSourceURL(s.URL) || s.Size <= 0 {
		return seasonRelease{}, "", false
	}
	if multiEpisode.MatchString(name) || len(episodeToken.FindAllString(normalizeEpisodeTokens(name), 2)) != 1 {
		return seasonRelease{}, "", false
	}
	ext := filepath.Ext(name)
	suffix := strings.TrimSuffix(name[len(m[0])-1:], ext)
	title := fmt.Sprintf("%sS%02d.COMPLETE%s", m[1], s.Season, suffix)
	return seasonRelease{title, ext, s.Host, s.primary().domain()}, suffix, safeName(title)
}

func (a *App) withSeasonPacks(ctx context.Context, index tvIndex, show Series, season int, rows, outsideSeason []Source) ([]Source, error) {
	count := show.seasonCount(season)
	if count == 0 {
		return rows, nil
	}
	groups := map[seasonRelease][]SearchRow{}
	mazeTitles := map[seasonRelease]*mazeTitle{}
	var variants variantGroups
	if a.Config.SeasonPackVariants && a.Queue.packVariants != nil {
		variants = make(variantGroups)
	}
	candidates := rows
	if len(outsideSeason) > 0 {
		candidates = slices.Concat(rows, outsideSeason)
	}
	for _, s := range candidates {
		k, suffix, ok := seasonIdentity(s)
		if !ok {
			continue
		}
		if variants != nil && !variants.collect(s, k, suffix, count) {
			continue
		}
		parts, exists := groups[k]
		if !exists {
			parts = make([]SearchRow, count)
			groups[k] = parts
			mazeTitles[k] = s.MazeTitle
		}
		if parts == nil || s.Episode < 1 || s.Episode > count || parts[s.Episode-1].URL != "" {
			groups[k] = nil
			continue
		}
		parts[s.Episode-1] = SearchRow{Filename: s.Filename, URL: s.URL, Host: s.Host, Size: s.Size}
	}
	var packs []Source
	for k, parts := range groups {
		// Check numbering across containers before giving a standard pack precedence.
		key := k.withoutContainer()
		if group := variants[key]; group != nil && group.conflict {
			continue
		}
		if pack, ok := a.seasonSource(show, season, k, parts); ok {
			pack.MazeTitle = mazeTitles[k]
			packs = append(packs, pack)
			delete(variants, key)
		}
	}
	if len(variants) > 0 {
		packs = a.withVariants(ctx, show, season, variants, packs)
	}
	if len(packs) == 0 {
		return rows, nil
	}
	ids, err := a.Catalog.MissingSeason(ctx, show.ID, season, count, a.Queue.now())
	if err != nil || len(ids) != count {
		return rows, nil
	}
	// Generic searches lack Sonarr IDs. Remember the unambiguous aliases
	// for this season so those tickets also participate in duplicate checks.
	titles := index.seasonTitles(show.ID, season, nil)
	for i, s := range packs {
		s.SeasonTitles = titles
		saved, err := a.Store.SaveSource(s)
		if err != nil {
			return nil, errSaveResults
		}
		packs[i] = saved
	}
	slices.SortFunc(packs, func(x, y Source) int { return strings.Compare(x.ID, y.ID) })
	return append(packs, rows...), nil
}

func (a *App) seasonSource(show Series, season int, k seasonRelease, parts []SearchRow) (Source, bool) {
	if len(parts) < 2 || len(parts) != show.seasonCount(season) {
		return Source{}, false
	}
	pack := Source{
		Filename: k.title, Host: k.host, URL: parts[0].URL, Category: classify(parts[0].Filename),
		SeriesID: show.ID, TVDB: show.TVDB, Season: season, SeasonPack: true, Parts: parts,
	}
	urls := map[string]bool{}
	for _, p := range parts {
		if p.URL == "" || urls[p.URL] || p.Size <= 0 || p.Size > math.MaxInt64-pack.Size {
			return Source{}, false
		}
		urls[p.URL] = true
		pack.Size += p.Size
	}
	return pack, a.Config.MaxFileBytes == 0 || pack.Size <= a.Config.MaxFileBytes
}

func (index tvIndex) seasonTitles(id, season int, previous []string) []string {
	titles := slices.Clone(previous)
	for key := range index {
		if index.owner(key, season) == id {
			titles = append(titles, key)
		}
	}
	slices.Sort(titles)
	return slices.Compact(titles)
}

func (q *Queue) checkSeason(ctx context.Context, s *Source, show Series, index tvIndex) error {
	if !q.seasonPacks || len(s.Parts) < 2 || show.seasonCount(s.Season) != len(s.Parts) {
		return errSeasonUnavailable
	}
	index.enrich(ctx, show, q.tvTitles)
	for i, p := range s.Parts {
		owner, ep := index.episode(p.Filename)
		if owner.id != show.ID || ep.season != s.Season || ep.number != i+1 || !safeName(p.Filename) {
			return errSeasonUnavailable
		}
	}
	ids, err := q.catalog.MissingSeason(ctx, show.ID, s.Season, len(s.Parts), q.now())
	if err != nil {
		return errSonarrCheck
	}
	if len(ids) != len(s.Parts) {
		return errSeasonUnavailable
	}
	if s.reviewKind() == reviewMaze {
		if !validReviewEpisodes(ids, len(s.Parts)) || s.reviewEpisodes != nil && !slices.Equal(s.reviewEpisodes, ids) {
			return errSeasonUnavailable
		}
		s.reviewEpisodes = ids
	}
	if s.Variant != nil {
		if q.packVariants == nil || !q.limits.requiresQuote() || s.MazeTitle != nil || show.ProfileID != s.Variant.Release.ProfileID ||
			!slices.Equal(ids, s.Variant.Episodes) {
			return errSeasonUnavailable
		}
		match := q.parseSeason(ctx, *s, show.ProfileID)
		if match == nil || match.Release != s.Variant.Release || !slices.Equal(match.Episodes, s.Variant.Episodes) {
			return errSeasonUnavailable
		}
	}
	return nil
}

// A generic grab may contain several episodes (S01E01E02), even though
// only single-episode releases qualify as pack members.
var seasonEpisode = regexp.MustCompile(`(?i)^(.*?)\bS([0-9]{1,3})(?:E[0-9]{1,4})+(?:v[0-9]+)?\b`)

var episodeRevision = regexp.MustCompile(`(?i)(\bS[0-9]+E[0-9]+)v[0-9]+\b`)

func hasEpisodeMarker(name string) bool {
	return seasonEpisode.MatchString(normalizeEpisodeTokens(name))
}

func (s Source) genericEpisode() bool {
	return s.SeriesID == 0 && s.MovieID == 0 && hasEpisodeMarker(s.mediaName())
}

func (index tvIndex) seasonOverlap(a, b Source) bool {
	return a.overlapsSeason(b, index) || b.overlapsSeason(a, index)
}

func (s Source) overlapsSeason(other Source, index tvIndex) bool {
	return s.SeasonPack && len(s.Parts) > 0 && s.matchesSeason(other, index)
}

// A generic ticket has only a file key. Compare it to the names held by
// the managed job, regardless of which one was admitted first.
func (index tvIndex) episodeOverlap(a, b Source) bool {
	if a.SeasonPack || b.SeasonPack || a.MovieID != 0 || b.MovieID != 0 {
		return false
	}
	if a.SeriesID == 0 || (a.TVDB == 0 && b.TVDB > 0) {
		a, b = b, a
	}
	if a.SeriesID == 0 {
		return false
	}
	if b.SeriesID != 0 {
		// Sonarr can renumber an episode while its first copy awaits import.
		// Local episode IDs are only comparable within the same series.
		if a.episodeID() > 0 && a.episodeID() == b.episodeID() &&
			a.SeriesID == b.SeriesID && a.TVDB > 0 && a.TVDB == b.TVDB {
			return true
		}
		return a.Episode == b.Episode && a.matchesSeason(b, index)
	}
	if !a.matchesSeason(b, index) {
		return false
	}
	name := episodeRevision.ReplaceAllString(normalizeEpisodeTokens(b.mediaName()), "${1}")
	// A range or ambiguous token cannot disprove overlap.
	match := episodePattern.FindStringSubmatch(name)
	if match == nil || multiEpisode.MatchString(name) || len(episodeToken.FindAllString(name, 2)) != 1 {
		return true
	}
	ep, _ := strconv.Atoi(match[3])
	if ep == a.Episode {
		return true
	}
	// A generic mirror still carries the provider's original number.
	if a.correctedEpisode() {
		_, original := index.episode(a.Filename)
		return ep == original.number
	}
	return false
}

func (s Source) matchesSeason(other Source, index tvIndex) bool {
	if other.SeriesID != 0 {
		if s.Season != other.Season {
			return false
		}
		// Local IDs can change or be reused when the library is rebuilt.
		if s.TVDB > 0 && other.TVDB > 0 {
			return s.TVDB == other.TVDB
		}
		if s.SeriesID == other.SeriesID {
			return true
		}
	}
	// Generic grabs and pre-upgrade tickets lack a stable series ID.
	season, title, base := other.episodeNames()
	if season != s.Season || title == "" {
		return false
	}
	_, original, verifiedBase := s.episodeNames()
	if original == title || slices.Contains(s.SeasonTitles, title) {
		return true
	}
	// A proven full name takes precedence over an inferred shorter one.
	owner := index.resolve(title, season)
	if s.TVDB > 0 && owner.tvdb > 0 {
		return s.TVDB == owner.tvdb
	}
	// Ambiguity prevents binding a show, but cannot rule out a duplicate.
	if owner.id == s.SeriesID || index.possibleOwner(title, s) {
		return true
	}
	if other.SeriesID != 0 || base == "" {
		return false
	}
	// A decorated generic file can overlap a native single or pack even
	// when it cannot itself qualify for verified title matching.
	if base == original || base == verifiedBase || slices.Contains(s.SeasonTitles, base) {
		return true
	}
	return index.possibleOwner(base, s)
}

func (index tvIndex) possibleOwner(name string, s Source) bool {
	for _, claim := range index[name] {
		if claim.alias.applies(s.Season) && (s.TVDB > 0 && claim.tvdb == s.TVDB || s.TVDB == 0 && claim.id == s.SeriesID) {
			return true
		}
	}
	return false
}
