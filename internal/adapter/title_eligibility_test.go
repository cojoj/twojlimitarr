package adapter

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestSeasonScopedTitle(t *testing.T) {
	a, p, c := fixture(t)
	if err := json.Unmarshal([]byte(`{"title":"Main","alternateTitles":[{"title":"Zima","seasonNumber":2}]}`), &c.shows[0]); err != nil {
		t.Fatal(err)
	}
	c.exists.Store(true)
	p.rows[0].Filename = "Zima.S01E02.mkv"
	p.rows = append(p.rows, SearchRow{Filename: "Zima.S02E02.mkv", Size: 123, URL: "https://files.example.test/second"})
	p.rows = append(p.rows, SearchRow{Filename: "Zima.S00E02.mkv", Size: 123, URL: "https://files.example.test/special"})
	for _, query := range []url.Values{
		{"t": {"tvsearch"}, "q": {"Zima"}, "season": {"1"}, "ep": {"2"}},
		{"t": {"tvsearch"}, "q": {"Zima S01E02"}},
		{"t": {"tvsearch"}, "q": {"Zima S02E02"}, "season": {"1"}},
		{"t": {"tvsearch"}, "q": {"Zima"}, "season": {"0"}},
	} {
		if rows, err := a.Search(t.Context(), query); err != nil || len(rows) != 0 || p.searches.Load() != 0 {
			t.Fatal("known alias fell back to unmanaged search", rows, err)
		}
	}
	p.rows = append(p.rows, SearchRow{Filename: "Main.S01E02.mkv", Size: 123, URL: "https://files.example.test/main"})
	for _, title := range []string{"Zima", "Main", "Zima S02E02"} {
		rows, err := a.Search(t.Context(), url.Values{"t": {"tvsearch"}, "q": {title}})
		if title == "Main" {
			if err != nil || len(rows) != 2 {
				t.Fatal("mixed seasons", rows, err)
			}
			continue
		}
		if err != nil || len(rows) != 1 || rows[0].SeriesID != 1 || rows[0].Season != 2 {
			t.Fatal(title, rows, err)
		}
		if _, err := a.Queue.Add(t.Context(), rows[0].ID, false, "tv"); err == nil {
			t.Fatal("existing episode accepted")
		}
	}
}

func TestAmbiguousTVTranslation(t *testing.T) {
	a, p, c := fixture(t)
	if err := json.Unmarshal([]byte(`[{"id":1,"tvdbId":100,"monitored":true,"title":"Sky","translations":[{"title":"Zima","language":{"id":12}}]},{"id":2,"tvdbId":200,"title":"Zima"}]`), &c.shows); err != nil {
		t.Fatal(err)
	}
	a.Config.Accounts = testRegistry(&titleProvider{fakeProvider: p, results: map[string][]string{
		"Sky S01E02":  {"Sky.S01E02.mkv", "Zima.S01E02.mkv"},
		"Zima S01E02": {"Zima.S01E02.mkv"},
	}})
	for _, tvdb := range []string{"100", "200"} {
		rows, err := a.Search(t.Context(), url.Values{"tvdbid": {tvdb}, "season": {"1"}, "ep": {"2"}})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.Filename == "Zima.S01E02.mkv" {
				t.Errorf("ambiguous release bound to %d", row.SeriesID)
			}
		}
	}
	c.candidates = []Candidate{{Source: Source{SeriesID: 1, Season: 1, Episode: 2}, show: c.shows[0]}}
	d := NewDiscovery(a, time.Now().Add(-time.Hour))
	if err := d.Refresh(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if rows, err := d.Releases(); err != nil || len(rows) != 1 || rows[0].Filename != "Sky.S01E02.mkv" {
		t.Fatal("RSS must keep just the unique match", rows, err)
	}
}

func TestTVTitleRevalidation(t *testing.T) {
	for _, change := range []string{"original", "TMDB mapping", "during quote", "unchanged after restart"} {
		t.Run(change, func(t *testing.T) {
			a, p, _ := fixture(t)
			ctx, now := t.Context(), time.Now().Truncate(time.Second)
			show := Series{ID: 1, TVDB: 100, Title: "Sky", OriginalTitle: "Zima", Monitored: true}
			if change == "TMDB mapping" || change == "unchanged after restart" {
				show.OriginalTitle = ""
				show.TMDB = 55
			}
			son := NewSonarr("http://fixture.invalid", "fixture")
			son.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				b, _ := json.Marshal(show)
				var data string
				switch r.URL.Path {
				case "/api/v3/series":
					data = "[" + string(b) + "]"
				case "/api/v3/series/1":
					data = string(b)
				case "/api/v3/episode", "/api/v3/calendar":
					data = `[{"seriesId":1,"seasonNumber":1,"episodeNumber":2,"hasFile":false,"monitored":true,"airDateUtc":"` + now.Format(time.RFC3339) + `"}]`
				default:
					t.Fatal(r.URL.Path)
				}
				return responseFor([]byte(data), 200, nil), nil
			})
			provider := &titleProvider{fakeProvider: p, results: map[string][]string{"Zima S01E02": {"Zima.S01E02.mkv"}}}
			config := a.Config
			if show.TMDB != 0 {
				config.TMDBToken = "fixture-token"
			}
			a.Queue.catalog = son
			restart := func() {
				a = newTestApp(config, a.Store, provider, son, a.Queue)
				if a.tvTitles != nil {
					a.tvTitles.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
						data := `{"id":55,"external_ids":{"tvdb_id":100},"name":"Zima"}`
						if strings.HasSuffix(r.URL.Path, "/56") {
							data = `{"id":56,"external_ids":{"tvdb_id":100},"name":"Wiosna"}`
						}
						return responseFor([]byte(data), 200, nil), nil
					})
				}
				a.Discovery = NewDiscovery(a, now.Add(-time.Hour))
			}
			restart()
			if err := a.Discovery.Refresh(ctx, now); err != nil {
				t.Fatal(err)
			}
			r, err := a.Discovery.Releases()
			if err != nil || len(r) != 1 {
				t.Fatal(err, r)
			}
			if change == "unchanged after restart" {
				restart()
				if err := a.Discovery.Refresh(ctx, now.Add(time.Minute)); err != nil {
					t.Fatal(err)
				}
				if rows, err := a.Discovery.Releases(); err != nil || len(rows) != 1 || rows[0].ID != r[0].ID {
					t.Fatal("lost valid release", rows, err)
				}
			}
			var id string
			if change == "during quote" || change == "unchanged after restart" {
				id, err = a.Queue.Add(ctx, r[0].ID, false, "tv")
				if err != nil {
					t.Fatal(err)
				}
				if change == "during quote" {
					a.Queue.provider = &movieProvider{fakeProvider: p, onCheck: func() { show.OriginalTitle = "Corrected" }}
				}
			} else {
				if change == "original" {
					show.OriginalTitle = "Corrected"
				} else {
					show.TMDB = 56
				}
				if err := a.Discovery.Refresh(ctx, now.Add(65*time.Minute)); err != nil {
					t.Fatal(err)
				}
				if rows, err := a.Discovery.Releases(); err != nil || len(rows) != 0 {
					t.Errorf("stale RSS %v %v", rows, err)
				}
				if _, err := a.Queue.Add(ctx, r[0].ID, false, "tv"); err == nil {
					t.Error("accepted a retired title")
				}
				return
			}
			a.Queue.Process(ctx, id)
			if change == "unchanged after restart" {
				if p.resolves.Load() != 1 || job(t, a, id).Status != "Completed" {
					t.Fatal("valid transfer rejected")
				}
			} else if p.resolves.Load() != 0 || job(t, a, id).Status != "Failed" {
				t.Fatal("retired title authorized transfer")
			}
		})
	}
}

func TestLocalizedMovieRecheck(t *testing.T) {
	localized := strings.Replace(missingMovie, "Fixture Movie", "Zima", 1)
	for _, tc := range []struct{ name, latest string }{
		{"imported", strings.Replace(localized, `"movieFileId":0`, `"movieFileId":55,"hasFile":true`, 1)},
		{"unmonitored", strings.Replace(localized, `"monitored":true`, `"monitored":false`, 1)},
		{"corrected year", strings.Replace(localized, `"year":2026`, `"year":2024`, 1)},
		{"missing file state", strings.Replace(localized, `"movieFileId":0,`, "", 1)},
		{"unchanged", localized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p := standalone(t)
			a, _ = withRadarr(t, a)
			p.rows = p.rows[:1]
			p.rows[0].Filename = "Zima.2026.mkv"
			latest := localized
			a.radarr.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				data := missingMovie
				if !strings.HasSuffix(r.URL.Path, "/42") {
					if r.URL.Query().Get("languageId") == "12" {
						data = latest
					}
					data = "[" + data + "]"
				}
				return responseFor([]byte(data), 200, nil), nil
			})
			id, err := a.Queue.Add(t.Context(), movieSource(t, a).ID, false, "movies")
			if err != nil {
				t.Fatal(err)
			}
			a.Queue.provider = &movieProvider{fakeProvider: p, onCheck: func() { latest = tc.latest }}
			a.Queue.Process(t.Context(), id)
			j := job(t, a, id)
			if tc.name == "unchanged" {
				if j.Status != "Completed" || p.resolves.Load() != 1 {
					t.Fatal(j.Status, j.Error)
				}
			} else if j.Status != "Failed" || p.resolves.Load() != 0 || j.AttemptID != 0 {
				t.Fatal("unsafe transfer", j.Status, j.Error)
			}
		})
	}
}

func TestGenericMovieSnapshotConsistency(t *testing.T) {
	const extra = `{"id":77,"tmdbId":987,"title":"Zima","year":2026,"monitored":false,"hasFile":true}`
	const other = `{"id":88,"tmdbId":888,"title":"Other","year":2026,"monitored":true,"hasFile":false}`
	for _, tc := range []struct{ name, first, second string }{
		{"added", missingMovie, missingMovie + "," + extra},
		{"initially empty", "", extra},
		{"removed", missingMovie + "," + other, missingMovie},
		{"duplicate local ID", missingMovie + "," + missingMovie, missingMovie + "," + other},
		{"duplicate TMDB", missingMovie + "," + strings.Replace(other, "888", "123", 1), missingMovie + "," + strings.Replace(other, "888", "123", 1)},
		{"reordered", missingMovie + "," + other, other + "," + missingMovie},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p := standalone(t)
			a, _ = withRadarr(t, a)
			p.rows = p.rows[:1]
			p.rows[0].Filename = "Zima.2026.mkv"
			first, second := missingMovie, missingMovie
			a.radarr.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				body := first
				if r.URL.Query().Get("languageId") == "12" {
					body = second
				}
				return responseFor([]byte("["+body+"]"), 200, nil), nil
			})
			rows, err := a.Search(t.Context(), url.Values{"t": {"search"}, "q": {"Zima"}})
			if err != nil || len(rows) != 1 {
				t.Fatal(err, rows)
			}
			id, err := a.Queue.Add(t.Context(), rows[0].ID, false, "movies")
			if err != nil {
				t.Fatal(err)
			}
			a.Queue.provider = &movieProvider{fakeProvider: p, onCheck: func() { first, second = tc.first, tc.second }}
			a.Queue.Process(t.Context(), id)
			j := job(t, a, id)
			if tc.name == "reordered" {
				if j.Status != "Completed" || p.resolves.Load() != 1 {
					t.Fatal(j.Status, j.Error)
				}
			} else if j.Status != "Failed" || p.resolves.Load() != 0 || j.AttemptID != 0 {
				t.Fatal("unsafe transfer", j.Status, j.Error)
			}
		})
	}
}
