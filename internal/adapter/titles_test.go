package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"fetchbay/internal/connector"
)

type titleProvider struct {
	*fakeProvider
	queries []string
	results map[string][]string
	fail    string
}

func (p *titleProvider) Search(_ context.Context, query string) ([]connector.Hit, error) {
	p.queries = append(p.queries, query)
	if query == p.fail {
		return nil, &upstreamHTTPError{Status: 429}
	}
	var rows []SearchRow
	for _, name := range p.results[query] {
		rows = append(rows, SearchRow{Filename: name, Size: int64(len(testData)), URL: "https://files.example.test/" + url.PathEscape(name)})
	}
	return testHits(rows), nil
}

func TestPolishRadarrSearchAndRecheck(t *testing.T) {
	a, p := standalone(t)
	const release = "Zolty.Dom.2026.1080p.mkv"
	provider := &titleProvider{fakeProvider: p, results: map[string][]string{
		"Fixture Movie 2026": {"Yellow.House.2026.mkv"},
		"Żółty Dom 2026":     {"Żółty.Dom.2024.mkv", "Żółty.Dom.2.2026.mkv"},
		"Original 2026":      {"Original.2026.mkv"},
		"Zolty Dom 2026":     {release, "Original.2026.mkv"},
	}}
	a.Config.Accounts = testRegistry(provider)
	a, _ = withRadarr(t, a)
	localized := "[" + strings.Replace(missingMovie, "Fixture Movie", "Żółty Dom", 1) + "]"
	a.radarr.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		body := "[" + missingMovie + "]"
		switch r.URL.Path {
		case "/radarr/api/v3/movie/42":
			body = missingMovie
		case "/radarr/api/v3/movie":
			if r.URL.Query().Get("languageId") == "12" {
				if r.Header.Get("X-Api-Key") != "fixture-radarr" {
					t.Fatal("missing Radarr key")
				}
				if len(provider.queries) == 0 && r.URL.Query().Get("tmdbId") != "123" {
					t.Fatal("lost movie filter")
				}
				body = localized
			}
		default:
			t.Fatal("unexpected Radarr endpoint")
		}
		return responseFor([]byte(body), 200, nil), nil
	})
	ctx := t.Context()
	var polish Source
	for _, query := range []url.Values{
		{"tmdbid": {"123"}, "q": {"Unrelated"}},
		{"t": {"movie"}, "q": {"Żółty Dom 2026"}},
		{"t": {"movie"}, "q": {"Zolty Dom"}, "year": {"2026"}},
	} {
		rows, err := a.Search(ctx, query)
		if err != nil || len(rows) != 2 {
			t.Fatal(rows, err)
		}
		for _, row := range rows {
			if row.MovieID != 42 || row.TMDB != 123 || row.Filename != release && row.Filename != "Original.2026.mkv" {
				t.Fatal(row)
			}
			if row.Filename == release {
				polish = row
			}
		}
	}
	if strings.Join(provider.queries, "|") != "Fixture Movie 2026|Żółty Dom 2026|Original 2026|Zolty Dom 2026" {
		t.Fatal(provider.queries)
	}
	d := NewDiscovery(a, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err := d.Refresh(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if rows, err := d.Releases(); err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	if m, err := a.radarr.identify(ctx, Source{Filename: release}); err != nil || m.MovieID != 42 {
		t.Fatal(m, err)
	}
	id, err := a.Queue.Add(ctx, polish.ID, false, "movies")
	if err != nil {
		t.Fatal(err)
	}
	localized = `[{"id":42,"tmdbId":999,"title":"Żółty Dom"}]`
	a.Queue.Process(ctx, id)
	if job(t, a, id).Status != "Failed" || p.resolves.Load() != 0 {
		t.Fatal("stale translation authorized a transfer")
	}
	if _, err := a.radarr.identify(ctx, Source{Filename: release}); err == nil {
		t.Fatal("partial catalog allowed generic grab")
	}
	rows, err := a.Search(ctx, url.Values{"tmdbid": {"123"}})
	if err != nil || len(rows) != 1 || rows[0].Filename != "Original.2026.mkv" {
		t.Fatal("lost original or reused stale translation", rows, err)
	}
}

func TestSonarrTitleVariants(t *testing.T) {
	a, p, c := fixture(t)
	if err := json.Unmarshal([]byte(`{"title":"Northern Sky","originalTitle":"Cielo","tmdbId":55,
        "translations":[{"title":"Noord","language":{"name":"Dutch"}},{"title":"Północ","language":{"id":12}}],
        "alternateTitles":[{"title":"Wrong Season","seasonNumber":2},{"title":"CIELO","seasonNumber":-1}]}`), &c.shows[0]); err != nil {
		t.Fatal(err)
	}
	provider := &titleProvider{fakeProvider: p, results: map[string][]string{
		"Północ S01E02": {"Północ.S01E02.mkv", "Wrong.Season.S01E02.mkv", "Noord.S01E02.mkv", "Cielo.S01E03.mkv"},
		"Cielo S01E02":  {"Cielo.S01E02.mkv", "Północ.S01E02.mkv"},
		"Polnoc S01E02": {"Polnoc.S01E02.720p.mkv", "Polnoc.S01E02E03.mkv"},
	}}
	a.Config.Accounts = testRegistry(provider)
	for _, query := range []url.Values{
		{"tvdbid": {"100"}, "season": {"1"}, "ep": {"2"}, "q": {"Unknown"}},
		{"t": {"tvsearch"}, "q": {"Północ S01E02"}},
		{"t": {"tvsearch"}, "q": {"Cielo S01E02"}},
	} {
		rows, err := a.Search(t.Context(), query)
		if err != nil || len(rows) != 3 {
			t.Fatal(rows, err)
		}
		for _, row := range rows {
			if row.SeriesID != 1 || row.Season != 1 || row.Episode != 2 {
				t.Fatal(row)
			}
		}
	}
	if strings.Join(provider.queries, "|") != "Northern Sky S01E02|Północ S01E02|Cielo S01E02|Polnoc S01E02" {
		t.Fatal(provider.queries)
	}
	c.shows = append(c.shows, c.shows[0])
	rows, err := a.Search(t.Context(), url.Values{"t": {"tvsearch"}, "q": {"Polnoc S01E02"}})
	if err != nil || len(rows) != 0 {
		t.Fatal("ambiguous Polish title", rows, err)
	}
}

func TestOptionalTVTranslations(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		want        int
	}{
		{"matched", `{"id":55,"external_ids":{"tvdb_id":100},"name":"Zima","original_name":"Invierno"}`, 3},
		{"different series", `{"id":55,"external_ids":{"tvdb_id":101},"name":"Zima"}`, 1},
		{"different TMDB", `{"id":54,"external_ids":{"tvdb_id":100},"name":"Zima"}`, 1},
		{"offline", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p, c := fixture(t)
			c.shows[0].TMDB, c.shows[0].Title = 55, "Winter"
			provider := &titleProvider{fakeProvider: p, results: map[string][]string{
				"Winter S01E02":   {"Winter.S01E02.mkv"},
				"Zima S01E02":     {"Zima.S01E02.mkv"},
				"Invierno S01E02": {"Invierno.S01E02.mkv"},
			}}
			config := a.Config
			config.TMDBToken = "fixture-token"
			a = newTestApp(config, a.Store, provider, c, a.Queue)
			calls := 0
			a.tvTitles.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Scheme != "https" || r.URL.Host != "api.themoviedb.org" || r.URL.Path != "/3/tv/55" || r.URL.Query().Get("language") != "pl-PL" || r.URL.Query().Get("append_to_response") != "external_ids" || r.Header.Get("Authorization") != "Bearer fixture-token" || strings.Contains(r.URL.String(), "fixture-token") {
					t.Fatal("unexpected TMDB request")
				}
				if tc.reply == "" {
					return responseFor(nil, 503, nil), nil
				}
				return responseFor([]byte(tc.reply), 200, nil), nil
			})
			c.candidates = []Candidate{{Source: Source{SeriesID: 1, Season: 1, Episode: 2}, show: c.shows[0]}}
			d := NewDiscovery(a, time.Now().Add(-time.Hour))
			if err := d.Refresh(t.Context(), time.Now()); err != nil {
				t.Fatal(err)
			}
			if rows, err := d.Releases(); err != nil || len(rows) != tc.want {
				t.Fatal(rows, err)
			}
			rows, err := a.Search(t.Context(), url.Values{"tvdbid": {"100"}, "season": {"1"}, "ep": {"2"}})
			if err != nil || len(rows) != tc.want || calls != 1 || len(provider.queries) != tc.want {
				t.Fatal(rows, err, calls, provider.queries)
			}
		})
	}
}

func TestOverlappingTVLookups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newTVTranslations("fixture-token")
		var calls atomic.Int32
		client.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			time.Sleep(time.Second)
			return responseFor([]byte(`{"id":55,"external_ids":{"tvdb_id":100},"name":"Zima"}`), 200, nil), nil
		})
		show := Series{TMDB: 55, TVDB: 100}
		results := make(chan tvNames, 8)
		for range cap(results) {
			go func() { results <- client.lookup(t.Context(), show) }()
		}
		for range cap(results) {
			if names := <-results; names.Polish != "Zima" {
				t.Fatal(names)
			}
		}
		if calls.Load() != 1 {
			t.Fatalf("sent %d requests for one show", calls.Load())
		}
		time.Sleep(24 * time.Hour)
		if client.lookup(t.Context(), show).Polish != "Zima" || calls.Load() != 2 {
			t.Fatal("did not refresh expired names")
		}
	})
}

func TestTitleSearchLimits(t *testing.T) {
	a, p, c := fixture(t)
	if err := json.Unmarshal([]byte(`{"title":"First","originalTitle":"Second","alternateTitles":[{"title":"Third"},{"title":"Fourth"},{"title":"Fifth"}]}`), &c.shows[0]); err != nil {
		t.Fatal(err)
	}
	provider := &titleProvider{fakeProvider: p, results: map[string][]string{}}
	a.Config.Accounts = testRegistry(provider)
	search := func(ep int) ([]Source, error) {
		return a.Search(t.Context(), url.Values{"tvdbid": {"100"}, "season": {"1"}, "ep": {fmt.Sprint(ep)}})
	}
	for ep := 1; ep <= 15; ep++ {
		if _, err := search(ep); err != nil || len(provider.queries) != 4*ep {
			t.Fatal(provider.queries, err)
		}
	}
	if _, err := search(16); err == nil || len(provider.queries) != 60 {
		t.Fatal("exceeded minute budget")
	}
	if _, err := search(1); err != nil || len(provider.queries) != 60 {
		t.Fatal("cache hit counted against budget", err)
	}
}

func TestTitleSearchPartialResults(t *testing.T) {
	a, p, c := fixture(t)
	c.shows[0].OriginalTitle = "Original"
	provider := &titleProvider{fakeProvider: p, fail: "Original S01E02", results: map[string][]string{"Przykładowy Serial PL S01E02": {testName}}}
	a.Config.Accounts = testRegistry(provider)
	if row := source(t, a); row.Filename != testName || len(provider.queries) != 2 {
		t.Fatal(row, provider.queries)
	}
	provider.fail = ""
	for i := range 70 {
		for _, title := range []string{"Original", "Przykladowy Serial PL"} {
			q := title + " S01E02"
			provider.results[q] = append(provider.results[q], fmt.Sprintf("%s.S01E02.%d.mkv", title, i))
		}
	}
	rows, err := a.Search(t.Context(), url.Values{"tvdbid": {"100"}, "season": {"1"}, "ep": {"2"}})
	if err != nil || len(rows) != 100 {
		t.Fatal(len(rows), err)
	}
}
