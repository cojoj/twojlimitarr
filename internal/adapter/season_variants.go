package adapter

import (
	"context"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

var finaleMarker = regexp.MustCompile(`(?i)^([ ._-])(?:finał|finale)(?:[ ._-]|$)`)
var extraMarker = regexp.MustCompile(`(?i)(?:^[ ._-][0-9]+|[ ._\[(-](?:finał|finale|f[0-9]+|e[0-9]+))(?:[ ._\])-]|$)`)
var subtitleMarker = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:pl|polish|eng|english)?(?:(?:multi|hard|soft)?(?:subs?|subbed|sub[ ._-]?titles?)|napisy)(?:pl|polish|eng|english)?(?:$|[^\pL\pN])`)
var incompleteMarker = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:samples?|trailers?|(?:cd|dis[ck]|part|pt)[ ._-]*[0-9]+(?:of[0-9]+)?|[0-9]+[ ._-]*of[ ._-]*[0-9]+)(?:$|[^\pL\pN])`)

type variantGroups map[seasonRelease]*variantGroup

func (k seasonRelease) withoutContainer() seasonRelease {
	k.ext = ""
	return k
}

// Collect a release across containers and report whether this file can
// also participate in a standard pack. Keep the provider names intact.
func (groups variantGroups) collect(s Source, k seasonRelease, suffix string, count int) (standard bool) {
	ext := strings.ToLower(k.ext)
	if (ext != ".mp4" && ext != ".mkv") || s.MazeTitle != nil || s.ImportName != "" || k.host == "" || k.domain == "" {
		return true
	}
	if incompleteMarker.MatchString(suffix) || subtitleMarker.MatchString(suffix) {
		return false
	}
	marker := finaleMarker.FindString(suffix)
	if marker != "" {
		base := strings.TrimSuffix(k.title, suffix)
		suffix = suffix[len(marker):]
		if suffix != "" {
			suffix = marker[:1] + suffix
		}
		k.title = base + suffix
	}
	key := k.withoutContainer()
	if groups[key] == nil {
		groups[key] = &variantGroup{slots: make([]variantSlot, count)}
	}
	g := groups[key]
	if s.Episode < 1 || s.Episode > count || marker != "" && s.Episode != count {
		g.conflict = true
	} else if !extraMarker.MatchString(suffix) {
		g.add(s, ext, marker != "")
	}
	return marker == ""
}

type variantSlot struct {
	selected SearchRow
	mkv, mp4 bool
	ext      string
	finale   bool
}

type variantGroup struct {
	slots               []variantSlot
	conflict, duplicate bool
}

func (g *variantGroup) add(s Source, ext string, finale bool) {
	slot := &g.slots[s.Episode-1]
	if ext == ".mkv" && slot.mkv || ext == ".mp4" && slot.mp4 {
		g.duplicate = true
		return
	}
	slot.mkv = slot.mkv || ext == ".mkv"
	slot.mp4 = slot.mp4 || ext == ".mp4"
	if slot.selected.URL == "" || s.Size < slot.selected.Size || s.Size == slot.selected.Size && ext == ".mkv" {
		slot.selected = SearchRow{Filename: s.Filename, Host: s.Host, Size: s.Size, URL: s.URL}
		slot.ext, slot.finale = ext, finale
	}
}

func (a *App) withVariants(ctx context.Context, show Series, season int, groups variantGroups, packs []Source) []Source {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for k, group := range groups {
		if group.conflict || group.duplicate {
			continue
		}
		slots := group.slots
		parts := make([]SearchRow, len(slots))
		mixed := false
		for i, slot := range slots {
			parts[i] = slot.selected
			mixed = mixed || slot.ext != slots[0].ext
		}
		if !slots[len(slots)-1].finale && !mixed {
			continue
		}
		pack, ok := a.seasonSource(show, season, k, parts)
		if !ok || ctx.Err() != nil {
			continue
		}
		pack.Variant = a.Queue.parseSeason(ctx, pack, show.ProfileID)
		if pack.Variant != nil && a.Queue.verifyMembers(ctx, pack, 0) {
			packs = append(packs, pack)
		}
	}
	return packs
}

// Persist the parser's identity in the signed source so a renumbered
// season or a changed profile cannot inherit a prior approval.
type seasonMatch struct {
	Release  seasonMetadata
	Episodes []int
}

type seasonMetadata struct {
	ProfileID int
	MinScore  int
	Quality   parsedQuality
	Group     string
	Languages string
}

type seasonParse struct {
	Series            Series
	Episodes          []episode
	CustomFormatScore *int
	Languages         []languageTag
	Info              struct {
		Quality         parsedQuality
		ReleaseGroup    string
		Languages       []languageTag
		FullSeason      bool
		IsPartialSeason bool
		IsMultiSeason   bool
		IsSeasonExtra   bool
		Special         bool
		IsSplitEpisode  bool
	} `json:"parsedEpisodeInfo"`
}

type languageTag struct{ Name string }

func (q *Queue) parseRelease(ctx context.Context, s Source, name string, full bool, meta seasonMetadata) (seasonMetadata, []episode, bool) {
	var parsed seasonParse
	if q.packVariants.get(ctx, "parse?title="+url.QueryEscape(name), &parsed) != nil {
		return meta, nil, false
	}
	show, info := parsed.Series, parsed.Info
	if show.ID != s.SeriesID || show.TVDB != s.TVDB || !show.Monitored || show.ProfileID != meta.ProfileID ||
		info.FullSeason != full || info.IsPartialSeason || info.IsMultiSeason || info.IsSeasonExtra || info.Special || info.IsSplitEpisode ||
		info.Quality.Quality.ID <= 0 || info.Quality.Revision.Version <= 0 || strings.TrimSpace(info.ReleaseGroup) == "" ||
		parsed.CustomFormatScore == nil || *parsed.CustomFormatScore < meta.MinScore {
		return meta, nil, false
	}
	var languages []string
	for _, lang := range info.Languages {
		if (lang.Name == "Polish" || lang.Name == "English") && slices.Contains(parsed.Languages, lang) {
			languages = append(languages, lang.Name)
		}
	}
	if len(languages) == 0 {
		return meta, nil, false
	}
	slices.Sort(languages)
	meta.Languages = strings.Join(languages, ",")
	meta.Group, meta.Quality = info.ReleaseGroup, info.Quality
	return meta, parsed.Episodes, true
}

func (q *Queue) parseSeason(ctx context.Context, s Source, profileID int) *seasonMatch {
	if s.TVDB <= 0 || profileID <= 0 {
		return nil
	}
	profiles, err := q.packVariants.QualityProfiles(ctx)
	profile := profiles[profileID]
	if err != nil || profile.MinFormatScore == nil {
		return nil
	}
	meta, episodes, ok := q.parseRelease(ctx, s, s.Filename, true, seasonMetadata{ProfileID: profileID, MinScore: *profile.MinFormatScore})
	if !ok || len(episodes) != len(s.Parts) || !profile.allows(meta.Quality.Quality.ID) {
		return nil
	}
	ids := make([]int, len(episodes))
	for _, e := range episodes {
		if e.ID <= 0 || e.SeriesID != s.SeriesID || e.Season != s.Season || !e.missing() || e.Episode < 1 || e.Episode > len(ids) ||
			ids[e.Episode-1] != 0 || slices.Contains(ids, e.ID) {
			return nil
		}
		ids[e.Episode-1] = e.ID
	}
	return &seasonMatch{Release: meta, Episodes: ids}
}

func (p qualityProfile) allows(id int) bool {
	for _, tier := range p.Items {
		if !tier.Allowed {
			continue
		}
		if tier.Quality != nil && tier.Quality.ID == id {
			return true
		}
		for _, item := range tier.Items {
			if item.Allowed && item.Quality != nil && item.Quality.ID == id {
				return true
			}
		}
	}
	return false
}

func (q *Queue) verifyMembers(ctx context.Context, s Source, start int) bool {
	for i := start; i < len(s.Parts); i++ {
		if !q.verifyMember(ctx, s, i) {
			return false
		}
	}
	return true
}

func (q *Queue) verifyMember(ctx context.Context, s Source, i int) bool {
	meta, episodes, ok := q.parseRelease(ctx, s, s.Parts[i].Filename, false, s.Variant.Release)
	if !ok || meta != s.Variant.Release || len(episodes) != 1 {
		return false
	}
	e := episodes[0]
	return e.SeriesID == s.SeriesID && e.Season == s.Season && e.Episode == i+1 && e.ID == s.Variant.Episodes[i] && e.missing()
}
