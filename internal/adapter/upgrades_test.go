package adapter

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestUpgradeSettings(t *testing.T) {
	for _, name := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY"} {
		t.Setenv(name, strings.Repeat("fixture-", 8))
	}
	for _, app := range []string{"SONARR", "RADARR"} {
		t.Run(app, func(t *testing.T) {
			flag := app + "_QUALITY_UPGRADES_ENABLED"
			t.Setenv(flag, "true")
			if _, err := LoadConfig(); err == nil {
				t.Fatal("enabled without library")
			}
			t.Setenv(app+"_URL", "http://fixture")
			t.Setenv(app+"_API_KEY", "library-fixture")
			if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "DAILY_TRANSFER_LIMIT_GIB") {
				t.Fatal("enabled without transfer protection", err)
			}
			t.Setenv("DAILY_TRANSFER_LIMIT_GIB", "1")
			c, err := LoadConfig()
			if err != nil || c.SonarrUpgrades != (app == "SONARR") || c.RadarrUpgrades != (app == "RADARR") {
				t.Fatal("independent opt-in failed", err)
			}
			t.Setenv(flag, "maybe")
			if _, err := LoadConfig(); err == nil {
				t.Fatal("invalid flag accepted")
			}
		})
	}
}

const upgradeProfile = `{"id":7,"upgradeAllowed":true,"cutoff":1002,"items":[
 {"quality":{"id":1},"allowed":true},
 {"id":1001,"allowed":true,"items":[{"quality":{"id":14},"allowed":true},{"quality":{"id":5},"allowed":true}]},
 {"id":1002,"allowed":true,"items":[{"quality":{"id":3},"allowed":true},{"quality":{"id":15},"allowed":true}]},
 {"quality":{"id":19},"allowed":false}]}`

type upgradeFixture struct {
	*App
	p            *fakeProvider
	query        url.Values
	mode         atomic.Value
	profilesDown atomic.Bool
	episodeReads atomic.Int32
}

func setupUpgrade(t *testing.T, tv bool) *upgradeFixture {
	t.Helper()
	a, p, _ := fixture(t)
	f := &upgradeFixture{p: p}
	f.mode.Store("")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "fixture-library" || r.Method != "GET" {
			t.Error("unexpected library access")
			w.WriteHeader(401)
			return
		}
		if f.profilesDown.Load() && strings.HasPrefix(r.URL.Path, "/api/v3/qualityprofile") {
			w.WriteHeader(503)
			return
		}
		mode := f.mode.Load().(string)
		fileID, current, next := 11, 5, 3
		profile := upgradeProfile
		monitored := true
		switch mode {
		case "missing":
			fileID = 0
		case "imported":
			fileID = 12
		case "cutoff", "limit":
			current = 3
		case "same group":
			next = 14
		case "lower":
			next = 1
		case "unknown":
			next = 0
		case "disallowed":
			next = 19
		case "unmonitored":
			monitored = false
		case "disabled":
			profile = strings.Replace(profile, "true", "false", 1)
		case "ambiguous":
			profile = strings.Replace(profile, `"id":1}`, `"id":3}`, 1)
		}
		file := fmt.Sprintf(`{"id":%d,"quality":{"quality":{"id":%d}}}`, fileID, current)
		if fileID == 0 {
			file = "null"
		}
		if mode == "conflict" {
			fileID++
		}
		switch r.URL.Path {
		case "/api/v3/qualityprofile":
			fmt.Fprintf(w, "[%s]", profile)
		case "/api/v3/qualityprofile/7":
			fmt.Fprint(w, profile)
		case "/api/v3/parse":
			if mode == "changed during parsing" {
				f.mode.Store("imported")
			}
			if mode == "unavailable" {
				w.WriteHeader(503)
				return
			}
			if r.URL.Query().Get("title") != p.rows[0].Filename {
				t.Error("wrong release submitted for parsing")
			}
			id := 42
			if mode == "wrong item" {
				id++
			}
			if tv {
				state := `{"id":1,"monitored":true,"qualityProfileId":7}`
				switch mode {
				case "series unmonitored":
					state = `{"id":1,"monitored":false,"qualityProfileId":7}`
				case "series profile changed":
					state = `{"id":1,"monitored":true,"qualityProfileId":8}`
				case "series incomplete", "fallback unmonitored", "fallback profile changed":
					state = `{"id":1}`
				}
				fmt.Fprintf(w, `{"series":%s,"episodes":[{"id":%d}],"parsedEpisodeInfo":{"quality":{"quality":{"id":%d}}}}`, state, id, next)
			} else {
				fmt.Fprintf(w, `{"movie":{"id":%d},"parsedMovieInfo":{"quality":{"quality":{"id":%d}}}}`, id, next)
			}
		case "/api/v3/series/1":
			profileID := 7
			if mode == "fallback profile changed" {
				profileID = 8
			}
			fmt.Fprintf(w, `{"id":1,"tvdbId":100,"monitored":%t,"qualityProfileId":%d}`, mode != "fallback unmonitored", profileID)
		case "/api/v3/series":
			if mode == "outside" {
				fmt.Fprint(w, "[]")
				return
			}
			fmt.Fprint(w, `[{"id":1,"tvdbId":100,"title":"Przykładowy Serial PL","monitored":true,"qualityProfileId":7}]`)
		case "/api/v3/episode", "/api/v3/calendar":
			if mode == "unknown ownership" {
				fmt.Fprint(w, `[{"id":42,"seriesId":1,"seasonNumber":1,"episodeNumber":2,"airDateUtc":"2026-02-01T00:00:00Z","monitored":true}]`)
				return
			}
			fmt.Fprintf(w, `[{"id":42,"seriesId":1,"seasonNumber":1,"episodeNumber":2,"airDateUtc":"2026-02-01T00:00:00Z","monitored":%t,"hasFile":%t,"episodeFileId":%d,"episodeFile":%s}`, monitored, fileID > 0, fileID, file)
			if r.URL.Path == "/api/v3/episode" {
				f.episodeReads.Add(1)
			}
			if mode == "mixed" || mode == "limit" {
				fmt.Fprint(w, `,{"id":41,"seriesId":1,"seasonNumber":1,"episodeNumber":1,"airDateUtc":"2026-02-01T00:00:00Z","monitored":true,"hasFile":false,"episodeFileId":0}`)
			}
			if mode == "two upgrades" {
				fmt.Fprint(w, `,{"id":44,"seriesId":1,"seasonNumber":1,"episodeNumber":4,"airDateUtc":"2026-02-01T00:00:00Z","monitored":true,"hasFile":true,"episodeFileId":14,"episodeFile":{"id":14,"quality":{"quality":{"id":5}}}}`)
			}
			if mode == "shared" || mode == "hidden sibling" && r.URL.Path == "/api/v3/episode" {
				fmt.Fprint(w, `,{"id":43,"seriesId":1,"seasonNumber":1,"episodeNumber":3,"episodeFileId":11,"hasFile":true}`)
			}
			if r.URL.Path == "/api/v3/episode" {
				switch mode {
				case "nested sibling":
					fmt.Fprint(w, `,{"id":43,"seriesId":1,"seasonNumber":1,"episodeNumber":3,"episodeFile":{"id":11},"hasFile":true}`)
				case "conflicting sibling":
					fmt.Fprint(w, `,{"id":43,"seriesId":1,"seasonNumber":1,"episodeNumber":3,"episodeFileId":12,"episodeFile":{"id":11},"hasFile":true}`)
				case "unknown sibling":
					fmt.Fprint(w, `,{"id":43,"seriesId":1,"seasonNumber":1,"episodeNumber":3,"hasFile":true}`)
				}
			}
			fmt.Fprint(w, "]")
		case "/api/v3/movie", "/api/v3/movie/42", "/api/v3/movie/43":
			const missing = `{"id":43,"tmdbId":124,"title":"Missing Film","year":2026,"added":"2026-02-01T00:00:00Z","isAvailable":true,"monitored":true,"hasFile":false,"movieFileId":0}`
			if r.URL.Path == "/api/v3/movie/43" {
				fmt.Fprint(w, missing)
				return
			}
			movie := fmt.Sprintf(`{"id":42,"tmdbId":123,"title":"Fixture Movie","year":2026,"added":"2026-02-01T00:00:00Z","isAvailable":true,"qualityProfileId":7,"monitored":%t,"hasFile":%t,"movieFileId":%d,"movieFile":%s}`, monitored, fileID > 0, fileID, file)
			if mode == "mixed" && r.URL.Path == "/api/v3/movie" {
				movie += "," + missing
			}
			if mode == "alternate title" {
				movie = strings.Replace(movie, `"year":2026`, `"year":2026,"originalTitle":"Original Film"`, 1)
			}
			if r.URL.Path == "/api/v3/movie" {
				movie = "[" + movie + "]"
			}
			fmt.Fprint(w, movie)
		default:
			t.Error("unexpected library path", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	c := a.Config
	c.Limits.Daily = gib
	var cat Catalog
	if tv {
		c.SonarrURL, c.SonarrKey, c.SonarrUpgrades = server.URL, "fixture-library", true
		cat = NewSonarr(c.SonarrURL, c.SonarrKey)
		f.query = url.Values{"t": {"tvsearch"}, "tvdbid": {"100"}, "season": {"1"}, "ep": {"2"}}
	} else {
		c.RadarrURL, c.RadarrKey, c.RadarrUpgrades = server.URL, "fixture-library", true
		p.rows[0].Filename = "Fixture.Movie.2026.1080p.WEB-DL.mkv"
		f.query = url.Values{"t": {"movie"}, "tmdbid": {"123"}}
	}
	a.Queue.catalog = cat
	f.App = newTestApp(c, a.Store, p, cat, a.Queue)
	return f
}

func (f *upgradeFixture) result(t *testing.T) Source {
	t.Helper()
	rows, err := f.Search(t.Context(), f.query)
	if err != nil || len(rows) != 1 {
		t.Fatal("expected one result", err, len(rows))
	}
	return rows[0]
}

func TestQualityUpgrades(t *testing.T) {
	for _, app := range []string{"sonarr", "radarr"} {
		t.Run(app, func(t *testing.T) {
			setup := func(t *testing.T) *upgradeFixture { return setupUpgrade(t, app == "sonarr") }
			t.Run("import candidate survives restart", func(t *testing.T) {
				f := setup(t)
				src := f.result(t)
				id, err := f.Queue.Add(t.Context(), src.ID, false, "")
				if err != nil {
					t.Fatal(err)
				}
				reopenStore(t, f.App)
				if dup, e := f.Queue.Add(t.Context(), src.ID, false, ""); e != nil || dup != id {
					t.Fatal("duplicate", dup, e)
				}
				f.Queue.Process(t.Context(), id)
				if j := job(t, f.App, id); j.Status != "Completed" || f.p.resolves.Load() != 1 || j.AttemptID == 0 {
					t.Fatal(j.Status, j.Error)
				}
			})
			t.Run("plain tickets cannot replace files", func(t *testing.T) {
				f := setup(t)
				results, err := f.Search(t.Context(), url.Values{"t": {"search"}, "q": {"Fixture"}})
				if err != nil || len(results) != 1 {
					t.Fatal(err, len(results))
				}
				if _, err = f.Queue.Add(t.Context(), results[0].ID, false, ""); err == nil {
					t.Fatal("generic release bypassed upgrade checks")
				}
			})
			t.Run("a previous job cannot stand in for an upgrade", func(t *testing.T) {
				f := setup(t)
				f.mode.Store("missing")
				id, err := f.Queue.Add(t.Context(), f.result(t).ID, false, "")
				if err != nil {
					t.Fatal(err)
				}
				f.Queue.Process(t.Context(), id)
				f.mode.Store("")
				if _, err = f.Queue.Add(t.Context(), f.result(t).ID, false, ""); err != errUpgradeConflict {
					t.Fatal("stale job returned", err)
				}
			})
			t.Run("cached results retain original intent", func(t *testing.T) {
				f := setup(t)
				f.mode.Store("missing")
				missing := f.result(t)
				searches := f.p.searches.Load()
				f.mode.Store("")
				upgrade := f.result(t)
				if missing.ID == upgrade.ID || f.p.searches.Load() != searches {
					t.Fatal("expected cached result with fresh binding")
				}
				if _, err := f.Queue.Add(t.Context(), missing.ID, false, ""); err == nil {
					t.Fatal("missing ticket upgraded")
				}
				for _, mode := range []string{"same group", "lower", "unknown", "disallowed", "wrong item", "unavailable", "unmonitored", "disabled", "conflict", "ambiguous", "missing", "imported", "cutoff"} {
					f.mode.Store(mode)
					if _, err := f.Queue.Add(t.Context(), upgrade.ID, false, ""); err == nil {
						t.Fatal("accepted", mode)
					}
				}
				if rows, err := f.Search(t.Context(), f.query); err != nil || len(rows) != 0 {
					t.Fatal("offered at cutoff", err)
				}
			})
			blocked := []string{"changed during parsing", "imported", "missing", "disabled", "wrong item", "unavailable", "unmonitored", "same group", "feature off", "daily limit", "reserve"}
			if app == "sonarr" {
				blocked = append(blocked, "series unmonitored", "series profile changed", "fallback unmonitored", "fallback profile changed")
			}
			for _, mode := range blocked {
				t.Run("blocked before spending "+mode, func(t *testing.T) {
					f := setup(t)
					id, err := f.Queue.Add(t.Context(), f.result(t).ID, false, "")
					if err != nil {
						t.Fatal(err)
					}
					switch mode {
					case "feature off":
						f.Queue.sonarrUpgrades, f.Queue.radarrUpgrades = false, false
					case "daily limit":
						f.Queue.limits.Daily = 1
					case "reserve":
						f.Queue.limits.Reserve = 100 * gib
					default:
						f.Queue.provider = &movieProvider{fakeProvider: f.p, onCheck: func() { f.mode.Store(mode) }}
					}
					f.Queue.Process(t.Context(), id)
					if j := job(t, f.App, id); j.Status != "Failed" || j.AttemptID != 0 || f.p.resolves.Load() != 0 {
						t.Fatal(j.Status, j.Error)
					}
				})
			}
			t.Run("RSS drops stale results", func(t *testing.T) {
				f := setup(t)
				now := time.Now()
				d := NewDiscovery(f.App, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
				for _, mode := range []string{"", "imported", "cutoff", "missing"} {
					f.mode.Store(mode)
					if err := d.Refresh(t.Context(), now); err != nil {
						t.Fatal(err)
					}
					rows, err := d.Releases()
					if err != nil {
						t.Fatal(err)
					}
					if mode == "" && (len(rows) != 1 || !rows[0].isUpgrade()) || mode != "" && len(rows) > 0 {
						t.Fatal(mode, len(rows), err)
					}
				}
			})
		})
	}
}

func TestSharedEpisodeFileCannotBeUpgraded(t *testing.T) {
	f := setupUpgrade(t, true)
	id, err := f.Queue.Add(t.Context(), f.result(t).ID, false, "")
	if err != nil {
		t.Fatal(err)
	}
	f.Queue.provider = &movieProvider{fakeProvider: f.p, onCheck: func() { f.mode.Store("shared") }}
	f.Queue.Process(t.Context(), id)
	if j := job(t, f.App, id); j.Status != "Failed" || f.p.resolves.Load() != 0 {
		t.Fatal("shared file replacement", j.Status)
	}
	if rows, err := f.Search(t.Context(), f.query); err != nil || len(rows) != 0 {
		t.Fatal("offered shared file", err)
	}
}
