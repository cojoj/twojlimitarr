package adapter

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var errRadarrCheck = errors.New("Radarr eligibility check failed")
var errMovieUnavailable = errors.New("movie is unmonitored or already exists in Radarr")

type Radarr struct {
	base, key string
	client    *http.Client
	listing   chan struct{}
}

func NewRadarr(base, key string) *Radarr {
	return &Radarr{base: strings.TrimRight(base, "/") + "/api/v3/movie", key: key, client: apiClient(), listing: make(chan struct{}, 1)}
}

type movie struct {
	ID              int    `json:"id"`
	TMDB            int    `json:"tmdbId"`
	IMDB            string `json:"imdbId"`
	Title           string `json:"title"`
	OriginalTitle   string `json:"originalTitle"`
	AlternateTitles []struct {
		Title string `json:"title"`
	} `json:"alternateTitles"`
	Year          int       `json:"year"`
	SecondaryYear int       `json:"secondaryYear"`
	Monitored     bool      `json:"monitored"`
	HasFile       *bool     `json:"hasFile"`
	MovieFileID   *int      `json:"movieFileId"`
	MovieFile     *struct{} `json:"movieFile"`
	Available     bool      `json:"isAvailable"`
	Added         string    `json:"added"`
	ReleaseDate   string    `json:"releaseDate"`
}

func (m movie) missing() bool {
	// Radarr's compatibility field hasFile can be absent. Require positive
	// evidence that there is no file and reject contradictory responses.
	return m.ID > 0 && m.TMDB > 0 && m.Monitored && m.MovieFile == nil &&
		(m.MovieFileID != nil || m.HasFile != nil) &&
		(m.MovieFileID == nil || *m.MovieFileID == 0) && (m.HasFile == nil || !*m.HasFile)
}

func (m movie) bind(s *Source) {
	s.MovieID, s.TMDB = m.ID, m.TMDB
	if id := imdbDigits(m.IMDB); validMovieID(id) {
		s.IMDB = id
	}
}

func (r *Radarr) movies(ctx context.Context, tmdb int) ([]movie, error) {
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
	return movies, nil
}

func (m movie) matchesSource(src Source) bool {
	return m.ID == src.MovieID && m.TMDB == src.TMDB && m.matchesFile(src.Filename)
}

func (r *Radarr) eligible(ctx context.Context, src Source) error {
	if r == nil {
		return errRadarrCheck
	}
	var m movie
	err := requestJSON(ctx, r.client, http.MethodGet, r.base+"/"+strconv.Itoa(src.MovieID), nil, r.key, &m)
	if err != nil || !m.matchesSource(src) || (m.MovieFileID == nil && m.HasFile == nil) {
		return errRadarrCheck
	}
	if !m.missing() {
		return errMovieUnavailable
	}
	return nil
}

func (r *Radarr) identify(ctx context.Context, src Source) (Source, error) {
	movies, err := r.movies(ctx, 0)
	if err != nil {
		return src, errRadarrCheck
	}
	for _, m := range movies {
		if !m.matchesFile(src.Filename) {
			continue
		}
		if src.MovieID != 0 || m.ID <= 0 || m.TMDB <= 0 {
			return src, errRadarrCheck
		}
		m.bind(&src)
	}
	return src, nil
}

func (r *Radarr) candidates(ctx context.Context, since, now time.Time) ([]Candidate, error) {
	movies, err := r.movies(ctx, 0)
	if err != nil {
		return nil, err
	}
	var out []Candidate
	for _, m := range movies {
		if !m.missing() || !m.Available || !m.searchable() {
			continue
		}
		added, _ := time.Parse(time.RFC3339, m.Added)
		released, _ := time.Parse(time.RFC3339, m.ReleaseDate)
		if added.After(now) || released.After(now) || (added.Before(since) && released.Before(since)) {
			continue
		}
		c := Candidate{movie: &m}
		m.bind(&c.Source)
		out = append(out, c)
	}
	return out, nil
}
