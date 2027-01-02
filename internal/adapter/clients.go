package adapter

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"fetchbay/internal/upstream"
)

const apiTimeout = upstream.Timeout

type upstreamHTTPError = upstream.HTTPError

func requestJSON(ctx context.Context, client *http.Client, method, target string, form url.Values, key string, out any) error {
	return requestJSONLimit(ctx, client, method, target, form, key, out, 8<<20)
}
func requestJSONLimit(ctx context.Context, client *http.Client, method, target string, form url.Values, key string, out any, limit int64) error {
	return upstream.RequestJSON(ctx, Version, client, method, target, form, key, out, limit)
}

type Sonarr struct {
	base, key string
	client    *http.Client
}

func NewSonarr(base, key string) *Sonarr {
	return &Sonarr{base: strings.TrimRight(base, "/"), key: key, client: upstream.NewClient()}
}
func (s *Sonarr) get(ctx context.Context, path string, out any) error {
	return requestJSON(ctx, s.client, http.MethodGet, s.base+"/api/v3/"+path, nil, s.key, out)
}
func (s *Sonarr) Series(ctx context.Context) ([]Series, error) {
	var out []Series
	e := s.get(ctx, "series", &out)
	return out, e
}

type episode struct {
	Title     string       `json:"title"`
	ID        int          `json:"id"`
	FileID    *int         `json:"episodeFileId"`
	File      *libraryFile `json:"episodeFile"`
	SeriesID  int          `json:"seriesId"`
	Season    int          `json:"seasonNumber"`
	Episode   int          `json:"episodeNumber"`
	Monitored bool         `json:"monitored"`
	HasFile   *bool        `json:"hasFile"`
	AirDate   string       `json:"airDateUtc"`
}

func (v episode) missing() bool {
	return v.Monitored && v.HasFile != nil && !*v.HasFile && (v.FileID == nil || *v.FileID == 0) && v.File == nil
}

func (v episode) upgrade(show Series) upgradeTarget {
	if !show.Monitored || show.TVDB <= 0 || show.ProfileID <= 0 || !v.Monitored || v.ID <= 0 ||
		v.HasFile == nil || !*v.HasFile || v.FileID == nil || *v.FileID <= 0 || v.File == nil || v.File.ID != *v.FileID || v.File.Quality.Quality.ID <= 0 {
		return upgradeTarget{}
	}
	return upgradeTarget{FileID: *v.FileID, QualityID: v.File.Quality.Quality.ID, ProfileID: show.ProfileID, EpisodeID: v.ID}
}

func (s *Sonarr) episodes(ctx context.Context, id int, files bool) ([]episode, error) {
	path := "episode?seriesId=" + strconv.Itoa(id)
	if files {
		path += "&includeEpisodeFile=true"
	}
	var eps []episode
	err := s.get(ctx, path, &eps)
	return eps, err
}

// Only a full series listing can establish exclusive ownership. A sibling
// with an unknown or contradictory file reference makes replacement unsafe.
func fileUses(eps []episode) map[int]int {
	uses := make(map[int]int)
	for _, ep := range eps {
		id := 0
		if ep.FileID != nil {
			id = *ep.FileID
		}
		if ep.File != nil {
			if ep.File.ID <= 0 || ep.FileID != nil && id != ep.File.ID {
				return nil
			}
			id = ep.File.ID
		}
		if id < 0 || ep.HasFile == nil || *ep.HasFile != (id > 0) {
			return nil
		}
		if id > 0 {
			uses[id]++
		}
	}
	return uses
}

func (s *Sonarr) QualityProfiles(ctx context.Context) (qualityProfiles, error) {
	return loadProfiles(ctx, s)
}

func (s *Sonarr) UpgradeTargets(ctx context.Context, show Series, profiles qualityProfiles) (upgradeTargets, error) {
	eps, err := s.episodes(ctx, show.ID, len(profiles) > 0)
	if err != nil {
		return nil, err
	}
	uses := fileUses(eps)
	targets := make(upgradeTargets)
	seen := make(map[[2]int]bool)
	for _, v := range eps {
		key := [2]int{v.Season, v.Episode}
		if v.SeriesID != show.ID || seen[key] {
			return nil, errSonarrCheck
		}
		seen[key] = true
		u := v.upgrade(show)
		if v.missing() || uses[u.FileID] == 1 && u.belowCutoff(profiles) {
			targets[key] = u
		}
	}
	return targets, nil
}

func (s *Sonarr) EligibleEpisode(ctx context.Context, src Source, show Series) (int, bool, error) {
	if src.isUpgrade() && src.validateUpgrade(ctx, s) != nil {
		return 0, false, nil
	}
	eps, e := s.episodes(ctx, src.SeriesID, src.isUpgrade())
	if e != nil {
		return 0, false, e
	}
	var match *episode
	for _, v := range eps {
		if v.SeriesID == src.SeriesID && v.Season == src.Season && v.Episode == src.Episode {
			if match != nil {
				return 0, false, nil
			}
			match = &v
		}
	}
	if match == nil {
		return 0, false, nil
	}
	if !src.isUpgrade() {
		return match.ID, match.missing(), nil
	}
	return match.ID, match.upgrade(show) == src.Upgrade && fileUses(eps)[src.Upgrade.FileID] == 1, nil
}
func (s *Sonarr) Candidates(ctx context.Context, since, now time.Time, allowed qualityProfiles) ([]Candidate, []Series, error) {
	shows, e := s.Series(ctx)
	if e != nil {
		return nil, nil, e
	}
	lookup := map[int]Series{}
	for _, v := range shows {
		if v.Monitored {
			lookup[v.ID] = v
		}
	}
	q := url.Values{"start": {since.Format(time.RFC3339)}, "end": {now.Format(time.RFC3339)}, "includeUnmonitored": {"false"}}
	if len(allowed) > 0 {
		q.Set("includeEpisodeFile", "true")
	}
	var eps []episode
	if e = s.get(ctx, "calendar?"+q.Encode(), &eps); e != nil {
		return nil, nil, e
	}
	out := []Candidate{}
	seen := map[string]bool{}
	for _, v := range eps {
		show, ok := lookup[v.SeriesID]
		aired, e := time.Parse(time.RFC3339, v.AirDate)
		target := v.upgrade(show)
		if !ok || (!v.missing() && !target.belowCutoff(allowed)) || e != nil || aired.Before(since) || aired.After(now) {
			continue
		}
		c := Candidate{Source: Source{Upgrade: target, SeriesID: v.SeriesID, TVDB: show.TVDB, Season: v.Season, Episode: v.Episode}, show: show}
		if !seen[c.Key()] {
			out = append(out, c)
			seen[c.Key()] = true
		}
	}
	return out, shows, nil
}
