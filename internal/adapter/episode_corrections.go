package adapter

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Only rewrite a single literal SxxExx marker. Offsets in normalized
// alternate formats and revisions cannot be applied to the original name.
func correctedFilename(name string, number int) string {
	m := episodePattern.FindStringSubmatch(strings.ReplaceAll(name, "_", "."))
	if m == nil {
		return ""
	}
	end := len(m[0]) - 1
	width := len(m[3])
	corrected := name[:end-width] + fmt.Sprintf("%0*d", width, number) + name[end:]
	if !safeName(corrected) {
		return ""
	}
	return corrected
}

type parsedQuality struct {
	Quality  quality `json:"quality"`
	Revision struct {
		Version  int
		Real     int
		IsRepack bool
	} `json:"revision"`
}

// Sonarr parses the feed title, queue name and actual file independently.
// A number change must preserve quality and identify just the intended episode.
func (q *Queue) validCorrection(ctx context.Context, src Source, original int) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var before parsedQuality
	for i, name := range []string{src.Filename, src.ImportName, src.jobName()} {
		var parsed struct {
			Series   Series
			Episodes []episode
			Info     struct{ Quality parsedQuality } `json:"parsedEpisodeInfo"`
		}
		if q.episodeTitles.get(ctx, "parse?title="+url.QueryEscape(name), &parsed) != nil ||
			parsed.Series.ID != src.SeriesID || parsed.Series.TVDB != src.TVDB || !parsed.Series.Monitored || len(parsed.Episodes) != 1 {
			return false
		}
		e := parsed.Episodes[0]
		if e.SeriesID != src.SeriesID || e.Season != src.Season || e.ID <= 0 {
			return false
		}
		if i == 0 {
			before = parsed.Info.Quality
			if e.Episode != original || e.ID == src.VerifiedEpisode.ID || before.Quality.ID <= 0 || before.Revision.Version <= 0 {
				return false
			}
			continue
		}
		if e.ID != src.VerifiedEpisode.ID || e.Episode != src.Episode || !e.missing() ||
			episodeTitleKey(e.Title) != src.VerifiedEpisode.Title || parsed.Info.Quality != before {
			return false
		}
	}
	return true
}

// Keep remote parsing outside the provider cache lock. Mirrors with the
// same name share a decision only for the lifetime of this search.
func (q *Queue) filterCorrections(ctx context.Context, index tvIndex, rows []Source) []Source {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	checked := map[string]bool{}
	out := rows[:0]
	for _, src := range rows {
		if src.correctedEpisode() {
			ok, known := checked[src.Filename]
			if !known && ctx.Err() == nil {
				_, ep := index.episode(src.Filename)
				ok = q.validCorrection(ctx, src, ep.number)
				checked[src.Filename] = ok
			}
			if !ok {
				continue
			}
		}
		out = append(out, src)
	}
	return out
}
