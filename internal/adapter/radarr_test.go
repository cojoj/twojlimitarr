package adapter

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fetchbay/internal/connector"
)

const missingMovie = `{"id":42,"tmdbId":123,"imdbId":"tt0012345","title":"Fixture Movie","originalTitle":"Original","alternateTitles":[{"title":"Przykładowy Film"}],"year":2026,"secondaryYear":2025,"monitored":true,"movieFileId":0,"isAvailable":true,"added":"2026-02-01T00:00:00Z","releaseDate":"2026-01-01T00:00:00Z"}`

func withRadarr(t *testing.T, a *App) (*App, func(...string)) {
	t.Helper()
	var data atomic.Value
	set := func(movies ...string) { data.Store(movies) }
	set(missingMovie)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("X-Api-Key") != "fixture-radarr" || strings.Contains(r.URL.RawQuery, "fixture-radarr") {
			t.Error("invalid Radarr access")
			w.WriteHeader(401)
			return
		}
		movies := data.Load().([]string)
		if movies == nil {
			http.Error(w, "private error", 503)
			return
		}
		switch r.URL.Path {
		case "/radarr/api/v3/movie":
			fmt.Fprintf(w, "[%s]", strings.Join(movies, ","))
		case "/radarr/api/v3/movie/42":
			if len(movies) == 0 {
				w.WriteHeader(404)
				return
			}
			fmt.Fprint(w, movies[0])
		default:
			t.Error("unexpected Radarr endpoint", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	c := a.Config
	c.RadarrURL, c.RadarrKey = server.URL+"/radarr/", "fixture-radarr"
	return NewApp(c, a.Store, a.Catalog, a.Queue), set
}

func TestRadarrConfiguration(t *testing.T) {
	for _, name := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY"} {
		t.Setenv(name, strings.Repeat("fixture-", 8))
		t.Setenv(name+"_FILE", "")
	}
	for _, name := range []string{"TMDB_ACCESS_TOKEN", "TMDB_ACCESS_TOKEN_FILE", "SONARR_URL", "SONARR_API_KEY", "SONARR_API_KEY_FILE", "RADARR_API_KEY", "RADARR_API_KEY_FILE"} {
		t.Setenv(name, "")
	}
	t.Setenv("RSS_ENABLED", "true")
	t.Setenv("RSS_SINCE", "2025-01-01T00:00:00Z")
	t.Setenv("RADARR_URL", "http://radarr:7878/")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("missing Radarr key accepted")
	}
	path := filepath.Join(t.TempDir(), "radarr-key")
	if err := os.WriteFile(path, []byte("fixture-radarr\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RADARR_API_KEY_FILE", path)
	c, err := LoadConfig()
	if err != nil || c.RadarrURL != "http://radarr:7878" || c.RadarrKey != "fixture-radarr" || !c.RSSEnabled {
		t.Fatal("Radarr-only RSS setup failed", err)
	}
	for _, base := range []string{"", "http://radarr@host", "http://radarr?key=fixture", "file:///tmp"} {
		t.Setenv("RADARR_URL", base)
		if _, err := LoadConfig(); err == nil {
			t.Fatal("invalid Radarr URL accepted")
		}
	}
	t.Setenv("RADARR_URL", c.RadarrURL)
	t.Setenv("RADARR_API_KEY", "fixture-radarr")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("two key sources accepted")
	}
	t.Setenv("RADARR_API_KEY_FILE", "")
	t.Setenv("SONARR_URL", "http://sonarr:8989")
	t.Setenv("SONARR_API_KEY", "fixture-radarr")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("shared library key accepted")
	}
}

type movieProvider struct {
	*fakeProvider
	queries []string
	onCheck func()
}

func (p *movieProvider) Search(ctx context.Context, query string) ([]connector.Hit, error) {
	p.queries = append(p.queries, query)
	return p.fakeProvider.Search(ctx, query)
}
func (p *movieProvider) Check(ctx context.Context, s Source) (FileQuote, error) {
	if p.onCheck != nil {
		p.onCheck()
	}
	return p.fakeProvider.Check(ctx, s)
}

func TestRadarrNewznab(t *testing.T) {
	a, p := standalone(t)
	provider := &movieProvider{fakeProvider: p}
	a.Config.Accounts = testRegistry(provider)
	a, set := withRadarr(t, a)
	for _, name := range []string{"Original.2025.720p.mp4", "Przykladowy_Film_2026.mkv", "Fixture.Movie.1990.mkv", "Fixture.Movie.2.2026.mp4", "Fixture.Movie.S01E02.2026.mkv", "Fixture.Movie.2026.zip"} {
		p.rows = append(p.rows, SearchRow{Filename: name, URL: "https://files.example.test/" + name, Size: 123})
	}
	request := func(query string) string {
		req := httptest.NewRequest("GET", "/newznab/api?"+query, nil)
		req.Header.Set("X-Api-Key", a.Config.APIKey)
		w := httptest.NewRecorder()
		a.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		return w.Body.String()
	}
	if caps := request("t=caps"); !strings.Contains(caps, `supportedParams="q,imdbid,tmdbid"`) || strings.Contains(caps, "tvdbid") {
		t.Fatal(caps)
	}
	for _, q := range []string{"t=movie&imdbid=tt0012345", "t=movie&imdbid=12345", "t=movie&tmdbid=123", "t=movie&tmdbid=123&imdbid=0012345", "t=movie&q=Original&year=2026", "t=search&cat=2000&q=Przykladowy+Film+2026", "t=movie&q=Fixture+Movie+(2026)"} {
		body := request(q)
		for _, expected := range []string{`total="3"`, "Fixture.Movie.2026.1080p.mkv", "Original.2025.720p.mp4", "Przykladowy_Film_2026.mkv", `name="tmdbid" value="123"`, `name="imdb" value="0012345"`} {
			if !strings.Contains(body, expected) {
				t.Fatalf("%s missing %s", q, expected)
			}
		}
	}
	if strings.Join(provider.queries, "|") != "Fixture Movie 2026|Original 2026|Przykladowy Film 2026" || p.resolves.Load() != 0 {
		t.Fatal("unexpected provider calls", provider.queries)
	}
	for _, q := range []string{"imdbid=invalid", "imdbid=tt", "tmdbid=0", "tmdbid=-1", "tmdbid=123&tmdbid=321", "tmdbid=123&tvdbid=12"} {
		if !strings.Contains(request("t=movie&"+q), "<error") {
			t.Fatal("accepted invalid request", q)
		}
	}
	for _, q := range []string{"tmdbid=999&q=Fixture+Movie", "imdbid=999&tmdbid=123", "imdbid=12345&year=1990"} {
		if !strings.Contains(request("t=movie&"+q), `total="0"`) {
			t.Fatal("wrong movie returned", q)
		}
	}
	set(missingMovie, strings.Replace(missingMovie, `"tmdbId":123`, `"tmdbId":124`, 1))
	if !strings.Contains(request("t=movie&q=Fixture+Movie"), `total="0"`) {
		t.Fatal("ambiguous movie returned")
	}
	set(strings.Replace(missingMovie, `"movieFileId":0`, `"movieFileId":7`, 1))
	if !strings.Contains(request("t=movie&tmdbid=123"), `total="0"`) || p.searches.Load() != 3 {
		t.Fatal("existing movie returned from cache or unexpected fallback")
	}
	set([]string{}...)
	if body := request("t=movie&q=Outside"); !strings.Contains(body, "Fixture.Movie.2026") || strings.Contains(body, `name="tmdbid"`) {
		t.Fatal("plain title fallback lost")
	}
}

func movieSource(t *testing.T, a *App) Source {
	t.Helper()
	rows, err := a.Search(t.Context(), url.Values{"t": {"movie"}, "tmdbid": {"123"}})
	if err != nil || len(rows) != 1 {
		t.Fatal(len(rows), err)
	}
	return rows[0]
}

func TestRadarrNonLatinTitles(t *testing.T) {
	for _, tc := range []struct{ title, right, wrong string }{
		{"Дюна 2", "дюна.2", "Гладиатор.2"},
		{"映画", "映画", "劇場版"},
		{"ガラス", "ガラス", "カラス"},
	} {
		t.Run(tc.title, func(t *testing.T) {
			a, p := standalone(t)
			a, set := withRadarr(t, a)
			set(strings.Replace(missingMovie, "Fixture Movie", tc.title, 1))
			p.rows = []SearchRow{
				{Filename: tc.right + ".2026.mkv", Size: 123, URL: "https://files.example.test/right"},
				{Filename: tc.wrong + ".2026.mkv", Size: 123, URL: "https://files.example.test/wrong"},
			}
			if src := movieSource(t, a); src.Filename != tc.right+".2026.mkv" || src.TMDB != 123 {
				t.Fatal("incorrect movie identity", src.Filename)
			}
		})
	}
}

func TestRadarrLateMatch(t *testing.T) {
	for _, stage := range []string{"still outside", "already imported", "now queued", "now missing", "offline"} {
		t.Run(stage, func(t *testing.T) {
			a, p := standalone(t)
			a, set := withRadarr(t, a)
			a.Queue.limits.Daily = gib
			ctx := t.Context()
			set([]string{}...)
			rows, err := a.Search(ctx, url.Values{"t": {"movie"}, "q": {"Fixture Movie"}, "year": {"2026"}})
			if err != nil || len(rows) != 1 || rows[0].MovieID != 0 {
				t.Fatal(rows, err)
			}
			id, err := a.Queue.Add(ctx, rows[0].ID, false, "movies")
			if err != nil {
				t.Fatal(err)
			}
			p.rows = []SearchRow{{Filename: "Fixture.Movie.2026.720p.mkv", Size: int64(len(testData)), URL: "https://files.example.test/other"}}
			addOther := func() string {
				t.Helper()
				other, err := a.Queue.Add(ctx, movieSource(t, a).ID, false, "movies")
				if err != nil {
					t.Fatal(err)
				}
				return other
			}
			var other string
			switch stage {
			case "already imported":
				set(strings.Replace(missingMovie, `"movieFileId":0`, `"movieFileId":12`, 1))
			case "now queued":
				set(missingMovie)
				other = addOther()
			case "now missing":
				a.Queue.provider = &movieProvider{fakeProvider: p, onCheck: func() { set(missingMovie) }}
			case "offline":
				set()
			}
			a.Queue.Process(ctx, id)
			j := job(t, a, id)
			if stage == "still outside" || stage == "now missing" {
				if j.Status != "Completed" || p.resolves.Load() != 1 {
					t.Fatal(j.Status, j.Error)
				}
				if stage == "now missing" && addOther() != id {
					t.Fatal("later release bypassed the newly matched job")
				}
				return
			}
			if j.Status != "Failed" || j.AttemptID != 0 || p.resolves.Load() != 0 {
				t.Error("unsafe generic grab", j.Status, j.AttemptID, p.resolves.Load())
			}
			if other != "" {
				a.Queue.Process(ctx, other)
				if job(t, a, other).Status != "Completed" || p.resolves.Load() != 1 {
					t.Fatal("expected one paid request", p.resolves.Load())
				}
			}
		})
	}
}

func TestRadarrCorrectedMetadata(t *testing.T) {
	for _, tc := range []struct{ file, removed string }{
		{"Original.2025.mkv", `"secondaryYear":2025,`},
		{"Original.2026.mkv", `"originalTitle":"Original",`},
		{"Przykladowy.Film.2026.mkv", `"alternateTitles":[{"title":"Przykładowy Film"}],`},
	} {
		t.Run(tc.file, func(t *testing.T) {
			a, p := standalone(t)
			a, set := withRadarr(t, a)
			p.rows = []SearchRow{{Filename: tc.file, Size: int64(len(testData)), URL: "https://files.example.test/movie"}}
			ctx, now := t.Context(), time.Now()
			src := movieSource(t, a)
			d := NewDiscovery(a, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))
			if err := d.Refresh(ctx, now); err != nil {
				t.Fatal(err)
			}
			if rows, err := d.Releases(); err != nil || len(rows) != 1 {
				t.Fatal(rows, err)
			}
			corrected := strings.Replace(missingMovie, tc.removed, "", 1)
			set(corrected)
			if rows, err := a.Search(ctx, url.Values{"t": {"movie"}, "tmdbid": {"123"}}); err != nil || len(rows) != 0 {
				t.Error("stale search", rows, err)
			}
			if err := d.Refresh(ctx, now.Add(15*time.Minute)); err != nil {
				t.Fatal(err)
			}
			if rows, err := d.Releases(); err != nil || len(rows) != 0 {
				t.Error("stale RSS", rows, err)
			}
			if _, err := a.Queue.Add(ctx, src.ID, false, "movies"); err == nil {
				t.Error("accepted a stale reference")
			}
			set(missingMovie)
			id, err := a.Queue.Add(ctx, src.ID, false, "movies")
			if err != nil {
				t.Fatal(err)
			}
			a.Queue.provider = &movieProvider{fakeProvider: p, onCheck: func() { set(corrected) }}
			a.Queue.Process(ctx, id)
			if job(t, a, id).Status != "Failed" || p.resolves.Load() != 0 {
				t.Fatal("metadata changed during quote but download proceeded")
			}
		})
	}
}

func TestRadarrDuplicateAndImportChecks(t *testing.T) {
	a, p := standalone(t)
	a, set := withRadarr(t, a)
	ctx := t.Context()
	src := movieSource(t, a)
	for _, invalid := range []string{
		strings.Replace(missingMovie, `"monitored":true`, `"monitored":false`, 1),
		strings.Replace(missingMovie, `"movieFileId":0`, `"movieFileId":10,"hasFile":false`, 1),
		strings.Replace(missingMovie, `"movieFileId":0`, `"movieFileId":0,"hasFile":true`, 1),
		strings.Replace(missingMovie, `"movieFileId":0`, `"movieFile":{}`, 1),
		strings.Replace(missingMovie, `"movieFileId":0,`, "", 1),
		strings.Replace(missingMovie, `"tmdbId":123`, `"tmdbId":124`, 1),
	} {
		set(invalid)
		if _, err := a.Queue.Add(ctx, src.ID, false, "movies"); err == nil {
			t.Fatal("unsafe admission", invalid)
		}
	}
	set()
	if _, err := a.Queue.Add(ctx, src.ID, false, "movies"); err != errRadarrCheck {
		t.Fatal("unavailable Radarr allowed grab", err)
	}
	set(missingMovie)
	generic, err := a.Search(ctx, url.Values{"t": {"search"}, "q": {"Fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	var id string
	for _, s := range generic {
		if s.CategoryID() == 2000 {
			id, err = a.Queue.Add(ctx, s.ID, false, "")
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if j := job(t, a, id); j.DownloadCategory() != "movies" || j.SourceID != src.ID {
		t.Fatal("generic match lost its library identity")
	}
	other, err := a.Store.SaveSource(Source{Filename: "Original.2025.720p.mp4", URL: "https://files.example.test/other", Size: 123})
	if err != nil {
		t.Fatal(err)
	}
	if other.ID == src.ID {
		t.Fatal("test requires distinct releases")
	}
	if second, err := a.Queue.Add(ctx, other.ID, false, "movies"); err != nil || id != second {
		t.Fatal("duplicate movie job", second, err)
	}
	a.Queue.Process(ctx, id)
	if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != 1 {
		t.Fatal(j.Status, j.Error)
	}
}

func TestRadarrRecheckBeforeBilling(t *testing.T) {
	for _, stage := range []string{"before worker", "during quote", "configuration removed"} {
		t.Run(stage, func(t *testing.T) {
			a, p := standalone(t)
			a, set := withRadarr(t, a)
			id, err := a.Queue.Add(t.Context(), movieSource(t, a).ID, false, "movies")
			if err != nil {
				t.Fatal(err)
			}
			importMovie := func() { set(strings.Replace(missingMovie, `"movieFileId":0`, `"movieFileId":12`, 1)) }
			switch stage {
			case "before worker":
				importMovie()
			case "during quote":
				a.Queue.provider = &movieProvider{fakeProvider: p, onCheck: importMovie}
			case "configuration removed":
				a.Queue.radarr = nil
			}
			a.Queue.limits.Daily = gib
			a.Queue.Process(t.Context(), id)
			if j := job(t, a, id); j.Status != "Failed" || !strings.Contains(j.Error, "Radarr") || p.resolves.Load() != 0 || j.AttemptID != 0 {
				t.Fatal(j.Status, j.Error)
			}
		})
	}
}

func TestRadarrDiscovery(t *testing.T) {
	a, p := standalone(t)
	a, set := withRadarr(t, a)
	ctx := t.Context()
	now := time.Now()
	since := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	a.Discovery = NewDiscovery(a, since)
	for _, bad := range []string{
		strings.Replace(missingMovie, "2026-02-01", "2026-01-01", 1),
		strings.Replace(missingMovie, "2026-01-01", "2999-01-01", 1),
		strings.Replace(missingMovie, `"isAvailable":true`, `"isAvailable":false`, 1),
		strings.Replace(missingMovie, `"monitored":true`, `"monitored":false`, 1),
		strings.Replace(missingMovie, `"movieFileId":0`, `"hasFile":true`, 1),
	} {
		set(bad)
		if err := a.Discovery.Refresh(ctx, now); err != nil {
			t.Fatal(err)
		}
		if h, ok := a.Discovery.Health(); !ok || h["eligible_movies"] != 0 || p.searches.Load() != 0 {
			t.Fatal(h)
		}
	}
	set(missingMovie)
	if err := a.Discovery.Refresh(ctx, now); err != nil {
		t.Fatal(err)
	}
	rows, err := a.Search(ctx, url.Values{"t": {"movie"}})
	if err != nil || len(rows) != 1 || rows[0].TMDB != 123 || rows[0].Published.IsZero() {
		t.Fatal(rows, err)
	}
	// A recently released movie added before the cutoff is still eligible after a restart.
	set(strings.NewReplacer("2026-01-01", "2026-02-01", "2026-02-01", "2026-01-01").Replace(missingMovie))
	a.Discovery = NewDiscovery(a, since)
	if err := a.Discovery.Refresh(ctx, now.Add(15*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if again, err := a.Discovery.Releases(); err != nil || len(again) != 1 || p.searches.Load() != 2 {
		t.Fatal(again, err)
	}
	if _, err := a.Queue.Add(ctx, rows[0].ID, true, "movies"); err != nil {
		t.Fatal(err)
	}
	if again, err := a.Discovery.Releases(); err != nil || len(again) != 0 {
		t.Fatal("pending movie in RSS", err)
	}
	set()
	if err := a.Discovery.Refresh(ctx, now); err == nil || err.Error() != "radarr catalog: upstream returned HTTP 503" {
		t.Fatal(err)
	}
	if h, ok := a.Discovery.Health(); ok || h["ready"] != false {
		t.Fatal(h)
	}
}

func TestMixedDiscoveryUsesOneSonarrSnapshot(t *testing.T) {
	a, p, _ := fixture(t)
	a, _ = withRadarr(t, a)
	var reads atomic.Int32
	sonarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/series":
			if reads.Add(1) > 1 {
				w.WriteHeader(503)
				return
			}
			fmt.Fprint(w, `[{"id":1,"tvdbId":100,"title":"Przykładowy Serial (PL)","monitored":true}]`)
		case "/api/v3/calendar":
			fmt.Fprint(w, `[{"seriesId":1,"seasonNumber":1,"episodeNumber":2,"monitored":true,"hasFile":false,"airDateUtc":"2026-01-01T00:00:00Z"}]`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer sonarr.Close()
	a.Catalog = NewSonarr(sonarr.URL, "fixture-sonarr")
	p.rows = append(p.rows, SearchRow{Filename: "Fixture.Movie.2026.mkv", Size: 123, URL: "https://files.example.test/movie"})
	d := NewDiscovery(a, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))
	ctx, now := t.Context(), time.Now()
	if err := d.Refresh(ctx, now); err != nil {
		t.Fatal(err)
	}
	if rows, err := d.Releases(); err != nil || len(rows) != 2 || reads.Load() != 1 {
		t.Fatal(rows, err, reads.Load())
	}
	if err := d.Refresh(ctx, now.Add(15*time.Minute)); err == nil {
		t.Fatal("Sonarr outage hidden")
	}
	if rows, err := d.Releases(); err != nil || len(rows) != 1 || rows[0].TMDB != 123 {
		t.Fatal("healthy Radarr feed lost", rows, err)
	}
}

func TestMixedDiscoveryKeepsHealthyLibrary(t *testing.T) {
	a, p, c := fixture(t)
	a, set := withRadarr(t, a)
	c.candidates = []Candidate{{Source: Source{SeriesID: 1, Season: 1, Episode: 2}, show: c.shows[0]}}
	p.rows = append(p.rows, SearchRow{Filename: "Fixture.Movie.2026.mkv", Size: 123, URL: "https://files.example.test/movie"})
	a.Discovery = NewDiscovery(a, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))
	ctx := t.Context()
	now := time.Now()
	if err := a.Discovery.Refresh(ctx, now); err != nil {
		t.Fatal(err)
	}
	if h, ok := a.Discovery.Health(); !ok || h["eligible_movies"] != 1 || h["eligible_episodes"] != 1 {
		t.Fatal(h)
	}
	for _, kind := range []string{"tvsearch", "movie"} {
		if rows, err := a.Search(ctx, url.Values{"t": {kind}}); err != nil || len(rows) != 1 || (rows[0].TMDB > 0) != (kind == "movie") {
			t.Fatal(kind, rows, err)
		}
	}
	set()
	if err := a.Discovery.Refresh(ctx, now); err == nil {
		t.Fatal("Radarr outage hidden")
	}
	if rows, err := a.Discovery.Releases(); err != nil || len(rows) != 1 || rows[0].SeriesID != 1 {
		t.Fatal(rows, err)
	}
	set(missingMovie)
	c.err = fmt.Errorf("private failure")
	if err := a.Discovery.Refresh(ctx, now); err == nil {
		t.Fatal("Sonarr outage hidden")
	}
	if rows, err := a.Discovery.Releases(); err != nil || len(rows) != 1 || rows[0].TMDB != 123 {
		t.Fatal(rows, err)
	}
}
