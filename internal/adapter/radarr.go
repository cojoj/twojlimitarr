package adapter

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"fetchbay/internal/upstream"
)

const errRadarrCheck clientError = "Radarr eligibility check failed"
const errMovieUnavailable clientError = "movie is unmonitored or already exists in Radarr"

type Radarr struct {
	base, key string
	client    *http.Client
	listing   chan struct{}
}

func NewRadarr(base, key string) *Radarr {
	return &Radarr{base: strings.TrimRight(base, "/") + "/api/v3/movie", key: key, client: upstream.NewClient(), listing: make(chan struct{}, 1)}
}

func (r *Radarr) get(ctx context.Context, path string, out any) error {
	return requestJSON(ctx, r.client, http.MethodGet, strings.TrimSuffix(r.base, "/movie")+"/"+path, nil, r.key, out)
}

type movie struct {
	ProfileID       int    `json:"qualityProfileId"`
	ID              int    `json:"id"`
	TMDB            int    `json:"tmdbId"`
	IMDB            string `json:"imdbId"`
	Title           string `json:"title"`
	OriginalTitle   string `json:"originalTitle"`
	PolishTitle     string `json:"-"`
	AlternateTitles []struct {
		Title string `json:"title"`
	} `json:"alternateTitles"`
	Year          int          `json:"year"`
	SecondaryYear int          `json:"secondaryYear"`
	Monitored     bool         `json:"monitored"`
	HasFile       *bool        `json:"hasFile"`
	MovieFileID   *int         `json:"movieFileId"`
	MovieFile     *libraryFile `json:"movieFile"`
	Available     bool         `json:"isAvailable"`
	Added         string       `json:"added"`
	ReleaseDate   string       `json:"releaseDate"`
}

func (m movie) missing() bool {
	// Radarr's compatibility field hasFile can be absent. Require positive
	// evidence that there is no file and reject contradictory responses.
	return m.ID > 0 && m.TMDB > 0 && m.Monitored && m.MovieFile == nil &&
		(m.MovieFileID != nil || m.HasFile != nil) &&
		(m.MovieFileID == nil || *m.MovieFileID == 0) && (m.HasFile == nil || !*m.HasFile)
}

func (m movie) upgrade() upgradeTarget {
	if !m.Monitored || m.ID <= 0 || m.TMDB <= 0 || m.ProfileID <= 0 ||
		m.HasFile != nil && !*m.HasFile || m.MovieFileID == nil || *m.MovieFileID <= 0 ||
		m.MovieFile == nil || m.MovieFile.ID != *m.MovieFileID || m.MovieFile.Quality.Quality.ID <= 0 {
		return upgradeTarget{}
	}
	return upgradeTarget{ProfileID: m.ProfileID, FileID: *m.MovieFileID, QualityID: m.MovieFile.Quality.Quality.ID}
}

func (m movie) eligibleFor(src Source) bool {
	if src.isUpgrade() {
		return m.upgrade() == src.Upgrade
	}
	return m.missing()
}

func (m movie) bind(s *Source) {
	s.MovieID, s.TMDB = m.ID, m.TMDB
	if id := imdbDigits(m.IMDB); validMovieID(id) {
		s.IMDB = id
	}
}

func (r *Radarr) movies(ctx context.Context, tmdb int, requirePolish bool) ([]movie, error) {
	target := r.base
	limit := int64(8 << 20)
	if tmdb > 0 {
		target += "?tmdbId=" + strconv.Itoa(tmdb)
	} else {
		// Radarr returns the entire library with file metadata. Bound concurrent reads.
		select {
		case r.listing <- struct{}{}:
			defer func() { <-r.listing }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		limit = 64 << 20
	}
	var movies []movie
	if err := requestJSONLimit(ctx, r.client, http.MethodGet, target, nil, r.key, &movies, limit); err != nil {
		return nil, err
	}
	if movies == nil {
		return nil, errors.New("invalid upstream response")
	}
	if len(movies) != 0 || requirePolish {
		localized, err := r.polishMovies(ctx, tmdb, limit)
		if err == nil {
			err = mergePolishTitles(movies, localized)
		}
		if err != nil && requirePolish {
			return nil, err
		}
	}
	return movies, nil
}

// Radarr's alternate titles have no language tags.
func (r *Radarr) polishMovies(ctx context.Context, tmdb int, limit int64) ([]movie, error) {
	target := r.base + "?languageId=12"
	if tmdb > 0 {
		target += "&tmdbId=" + strconv.Itoa(tmdb)
	}
	var localized []movie
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := requestJSONLimit(ctx, r.client, http.MethodGet, target, nil, r.key, &localized, limit); err != nil {
		return nil, err
	}
	return localized, nil
}

// A generic grab may spend transfer only after both snapshots agree on
// library membership. Radarr can return the two lists in different orders.
func mergePolishTitles(movies, localized []movie) error {
	if localized == nil || len(movies) != len(localized) {
		return errRadarrCheck
	}
	byID := make(map[int]int, len(localized))
	seenTMDB := make(map[int]bool, len(movies))
	for i, m := range localized {
		if _, exists := byID[m.ID]; exists || m.ID <= 0 || m.TMDB <= 0 || strings.TrimSpace(m.Title) == "" {
			return errRadarrCheck
		}
		byID[m.ID] = i
	}
	for _, m := range movies {
		i, ok := byID[m.ID]
		if !ok || localized[i].TMDB != m.TMDB || seenTMDB[m.TMDB] {
			return errRadarrCheck
		}
		seenTMDB[m.TMDB] = true
	}
	for i, m := range movies {
		movies[i].PolishTitle = localized[byID[m.ID]].Title
	}
	return nil
}

func (m movie) bindFile(src *Source) bool {
	name := m.releaseName(src.Filename)
	if name == "" {
		return false
	}
	m.bind(src)
	if name != src.Filename {
		src.ImportName = name
	}
	return true
}

func (m movie) matchesSource(src Source) bool {
	return m.ID == src.MovieID && m.TMDB == src.TMDB && m.releaseName(src.Filename) == src.releaseName()
}

func (r *Radarr) eligible(ctx context.Context, src Source, member string) error {
	if r == nil {
		return errRadarrCheck
	}
	if src.isUpgrade() && src.validateUpgrade(ctx, r) != nil {
		return errUpgrade
	}
	var m movie
	err := requestJSON(ctx, r.client, http.MethodGet, r.base+"/"+strconv.Itoa(src.MovieID), nil, r.key, &m)
	if err != nil || m.ID != src.MovieID || m.TMDB != src.TMDB || (m.MovieFileID == nil && m.HasFile == nil) {
		return errRadarrCheck
	}
	if !m.eligibleFor(src) {
		if src.isUpgrade() {
			return errUpgrade
		}
		return errMovieUnavailable
	}
	matches := func(candidate movie) bool {
		if member == "" {
			return candidate.matchesSource(src)
		}
		// The member has no stored import name. Normalize its release group
		// independently while keeping the original library identity.
		return candidate.ID == src.MovieID && candidate.TMDB == src.TMDB && candidate.releaseName(member) != ""
	}
	if !matches(m) {
		// The translation may arrive after an import or monitoring change.
		latest, err := r.polishMovies(ctx, m.TMDB, 8<<20)
		if err != nil || len(latest) != 1 || !matches(latest[0]) || (latest[0].MovieFileID == nil && latest[0].HasFile == nil) {
			return errRadarrCheck
		}
		if !latest[0].eligibleFor(src) {
			return errMovieUnavailable
		}
	}
	return nil
}

func (r *Radarr) identify(ctx context.Context, src Source) (Source, error) {
	movies, err := r.movies(ctx, 0, true)
	if err != nil {
		return src, errRadarrCheck
	}
	for _, m := range movies {
		matched := src
		if !m.bindFile(&matched) {
			continue
		}
		if src.MovieID != 0 || m.ID <= 0 || m.TMDB <= 0 {
			return src, errRadarrCheck
		}
		src = matched
	}
	return src, nil
}

func (r *Radarr) candidates(ctx context.Context, since, now time.Time, allowed qualityProfiles) ([]Candidate, error) {
	movies, err := r.movies(ctx, 0, false)
	if err != nil {
		return nil, err
	}
	var out []Candidate
	for _, m := range movies {
		if (!m.missing() && !m.upgrade().belowCutoff(allowed)) || !m.Available || !m.searchable() {
			continue
		}
		added, _ := time.Parse(time.RFC3339, m.Added)
		released, _ := time.Parse(time.RFC3339, m.ReleaseDate)
		if added.After(now) || released.After(now) || (added.Before(since) && released.Before(since)) {
			continue
		}
		c := Candidate{movie: &m, Source: Source{Upgrade: m.upgrade()}}
		m.bind(&c.Source)
		out = append(out, c)
	}
	return out, nil
}
