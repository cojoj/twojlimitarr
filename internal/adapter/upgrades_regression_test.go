package adapter

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

func (f *upgradeFixture) plain(t *testing.T) Source {
	t.Helper()
	rows, err := f.Search(t.Context(), url.Values{"t": {"search"}, "q": {"Przykladowy Serial PL"}})
	if err != nil || len(rows) != 1 {
		t.Fatal(len(rows), err)
	}
	return rows[0]
}

func TestGenericEpisodeProtection(t *testing.T) {
	for _, tc := range []struct {
		token    string
		multiple bool
	}{
		{"S01E02", false}, {"1x02", false}, {"S01.E02", false}, {"S01E02v2", false},
		{"S01E02E03", true}, {"S01E02-03", true}, {"S01E02_E03", true}, {"1x02x03", true}, {"S01E02.S01E03", true},
	} {
		t.Run(tc.token, func(t *testing.T) {
			f := setupUpgrade(t, true)
			f.p.rows[0].Filename = strings.Replace(testName, "S01E02", tc.token, 1)
			f.mode.Store("cutoff")
			src := f.plain(t)
			if _, err := f.Queue.Add(t.Context(), src.ID, false, "tv"); err == nil {
				t.Fatal("admitted known episode at cutoff")
			}
			f.mode.Store("missing")
			id, err := f.Queue.Add(t.Context(), src.ID, false, "tv")
			if tc.multiple {
				if err == nil {
					t.Fatal("accepted ambiguous multi-episode ticket")
				}
				return
			}
			if err != nil {
				t.Fatal("missing episode", err)
			}
			f.Queue.provider = &movieProvider{fakeProvider: f.p, onCheck: func() { f.mode.Store("cutoff") }}
			f.Queue.Process(t.Context(), id)
			if j := job(t, f.App, id); j.Status != "Failed" || j.AttemptID != 0 || f.p.resolves.Load() != 0 || f.mode.Load() != "cutoff" {
				t.Fatal("late library change", j.Status, j.Error)
			}
		})
	}
	t.Run("outside library", func(t *testing.T) {
		f := setupUpgrade(t, true)
		f.p.rows[0].Filename = "Unrelated.1x02x03.mkv"
		if _, err := f.Queue.Add(t.Context(), f.plain(t).ID, true, "tv"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestUpgradeConflictsWithPlainJob(t *testing.T) {
	for _, status := range []string{"Paused", "Completed"} {
		t.Run(status, func(t *testing.T) {
			f := setupUpgrade(t, true)
			f.mode.Store("missing")
			// A job created before opt-in still has its original file key.
			f.Queue.sonarrUpgrades = false
			original := f.plain(t)
			id, err := f.Queue.Add(t.Context(), original.ID, status == "Paused", "other")
			if err != nil {
				t.Fatal(err)
			}
			if status == "Completed" {
				f.Queue.Process(t.Context(), id)
			}
			f.Queue.sonarrUpgrades = true
			f.mode.Store("")
			if dup, e := f.Queue.Add(t.Context(), f.result(t).ID, false, "tv"); e != errUpgradeConflict || dup != "" {
				t.Fatal("conflicting upgrade", dup, e)
			}
			if j := job(t, f.App, id); j.Status != status || j.SourceID != original.ID || j.Category != "other" {
				t.Fatal("original job changed", j)
			}
		})
	}
}

func TestUpgradeRefreshesIncompleteSeries(t *testing.T) {
	f := setupUpgrade(t, true)
	f.mode.Store("series incomplete")
	if _, err := f.Queue.Add(t.Context(), f.result(t).ID, true, "tv"); err != nil {
		t.Fatal("current series should confirm upgrade", err)
	}
}

func TestUpgradeFilteringBeforeTitleLimit(t *testing.T) {
	for _, app := range []string{"sonarr", "radarr"} {
		t.Run(app, func(t *testing.T) {
			f := setupUpgrade(t, app == "sonarr")
			first, second, excluded, want := "Fixture Movie 2026", "Original Film 2026", "Fixture.Movie.2026.group%d.zip", f.p.rows[0].Filename
			f.mode.Store("alternate title")
			f.Config.ArchiveExtractionEnabled = true
			if app == "sonarr" {
				first, second = "Przykładowy Serial PL S01", "Przykladowy Serial PL S01"
				excluded = "Przykladowy.Serial.PL.S01E02.group%d.mkv"
				want = strings.Replace(testName, "S01E02", "S01E01", 1)
				f.query.Del("ep")
				f.mode.Store("limit")
			}
			p := &titleProvider{fakeProvider: f.p, results: map[string][]string{second: {want}}}
			for i := range 100 {
				p.results[first] = append(p.results[first], fmt.Sprintf(excluded, i))
			}
			f.Config.Accounts = testRegistry(p)
			for _, fallback := range []bool{false, true, false} {
				f.Config.HostFallbackEnabled = fallback
				if src := f.result(t); src.Filename != want {
					t.Fatal("wrong release", src.Filename)
				}
			}
			if len(p.queries) != 2 {
				t.Fatal("expected both spellings and cached repeats", p.queries)
			}
		})
	}
}

func TestRSSRechecksSharedEpisodeOutsideCalendar(t *testing.T) {
	f := setupUpgrade(t, true)
	now := time.Now()
	d := NewDiscovery(f.App, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	for _, mode := range []string{"", "hidden sibling", "", "hidden sibling"} {
		f.mode.Store(mode)
		f.episodeReads.Store(0)
		if err := d.Refresh(t.Context(), now); err != nil {
			t.Fatal(err)
		}
		rows, err := d.Releases()
		if err != nil || mode == "" && len(rows) != 1 || mode != "" && len(rows) != 0 {
			t.Fatal(mode, len(rows), err)
		}
		if got := f.episodeReads.Load(); got != 1 {
			t.Fatal("series reads", got)
		}
		now = now.Add(15 * time.Minute)
	}
}

func TestRSSReusesEpisodeListing(t *testing.T) {
	f := setupUpgrade(t, true)
	f.mode.Store("two upgrades")
	f.p.rows = append(f.p.rows, SearchRow{Filename: strings.Replace(testName, "E02", "E04", 1), URL: "https://files.example.test/four", Size: int64(len(testData))})
	d := NewDiscovery(f.App, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err := d.Refresh(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	rows, err := d.Releases()
	if err != nil || len(rows) != 2 || f.episodeReads.Load() != 1 {
		t.Fatal(len(rows), err, f.episodeReads.Load())
	}
}

func TestUpgradeProfileOutage(t *testing.T) {
	for _, app := range []string{"sonarr", "radarr"} {
		t.Run(app, func(t *testing.T) {
			f := setupUpgrade(t, app == "sonarr")
			f.mode.Store("mixed")
			missing := url.Values{"t": {"movie"}, "tmdbid": {"124"}}
			name := "Missing.Film.2026.mkv"
			if app == "sonarr" {
				missing = url.Values{"t": {"tvsearch"}, "tvdbid": {"100"}, "season": {"1"}, "ep": {"1"}}
				name = strings.Replace(testName, "S01E02", "S01E01", 1)
			}
			f.p.rows = append(f.p.rows, SearchRow{Filename: name, Size: int64(len(testData)), URL: "https://files.example.test/missing"})
			now := time.Now()
			d := NewDiscovery(f.App, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
			upgrade := f.result(t)
			for _, down := range []bool{false, true, false} {
				f.profilesDown.Store(down)
				err := d.Refresh(t.Context(), now)
				health, ok := d.Health()
				if (err != nil) != down || ok == down || health["ready"] != true {
					t.Fatal("discovery health", err, health)
				}
				rows, err := d.Releases()
				if err != nil || down && (len(rows) != 1 || rows[0].Filename != name) || !down && len(rows) != 2 {
					t.Fatal("RSS results", down, len(rows), err)
				}
				if down {
					got, e := f.Search(t.Context(), missing)
					if e != nil || len(got) != 1 || got[0].Filename != name || got[0].isUpgrade() {
						t.Fatal("missing search", len(got), e)
					}
					id, e := f.Queue.Add(t.Context(), got[0].ID, false, "")
					if e != nil {
						t.Fatal("missing grab", e)
					}
					f.Queue.Process(t.Context(), id)
					if j := job(t, f.App, id); j.Status != "Completed" {
						t.Fatal("missing download", j.Status, j.Error)
					}
					if e := f.Queue.Action(id, "delete", true); e != nil {
						t.Fatal(e)
					}
					if got, _ := f.Search(t.Context(), f.query); len(got) != 0 {
						t.Fatal("offered upgrade during outage")
					}
					if _, e := f.Queue.Add(t.Context(), upgrade.ID, false, ""); e == nil {
						t.Fatal("accepted old upgrade during outage")
					}
				}
				now = now.Add(15 * time.Minute)
			}
		})
	}
}

func TestGenericEpisodeWithRadarr(t *testing.T) {
	for _, initial := range []string{"missing", "outside"} {
		t.Run(initial, func(t *testing.T) {
			f := setupUpgrade(t, true)
			f.App, _ = withRadarr(t, f.App)
			f.mode.Store(initial)
			f.p.rows[0].Filename = strings.Replace(testName, "S01E02", "S01E02v2.2026", 1)
			src := f.plain(t)
			id, err := f.Queue.Add(t.Context(), src.ID, false, "tv")
			if err != nil {
				t.Fatal(err)
			}
			f.Queue.provider = &movieProvider{fakeProvider: f.p, onCheck: func() { f.mode.Store("cutoff") }}
			f.Queue.Process(t.Context(), id)
			if j := job(t, f.App, id); f.mode.Load() != "cutoff" || j.Status != "Failed" || j.AttemptID != 0 || f.p.resolves.Load() != 0 {
				t.Fatal("late Sonarr ownership ignored", j.Status, j.Error)
			}
		})
	}
	t.Run("conflicting identities", func(t *testing.T) {
		f := setupUpgrade(t, true)
		app, set := withRadarr(t, f.App)
		f.App = app
		f.mode.Store("missing")
		f.p.rows[0].Filename = strings.Replace(testName, "S01E02", "S01E02v2.2026", 1)
		set(strings.Replace(missingMovie, "Fixture Movie", "Przykladowy Serial PL S01E02v2", 1))
		if _, err := f.Queue.Add(t.Context(), f.plain(t).ID, false, "tv"); err != errSonarrCheck {
			t.Fatal("ambiguous movie and episode", err)
		}
	})
	t.Run("unrelated movie", func(t *testing.T) {
		f := setupUpgrade(t, true)
		f.App, _ = withRadarr(t, f.App)
		f.p.rows[0].Filename = "Unrelated.Film.2026.mkv"
		id, err := f.Queue.Add(t.Context(), f.plain(t).ID, false, "movies")
		if err != nil {
			t.Fatal(err)
		}
		f.Queue.Process(t.Context(), id)
		if j := job(t, f.App, id); j.Status != "Completed" || f.p.resolves.Load() != 1 {
			t.Fatal(j.Status, j.Error)
		}
	})
}

func TestGenericEpisodeOptOutAfterRestart(t *testing.T) {
	for _, tc := range []struct {
		paused bool
		mode   string
	}{
		{false, "cutoff"}, {true, "cutoff"}, {true, "missing"},
	} {
		t.Run(fmt.Sprintf("paused=%t/%s", tc.paused, tc.mode), func(t *testing.T) {
			f := setupUpgrade(t, true)
			f.mode.Store("missing")
			f.p.rows[0].Filename = strings.Replace(testName, "S01E02", "1x02", 1)
			src := f.plain(t)
			id, err := f.Queue.Add(t.Context(), src.ID, tc.paused, "tv")
			if err != nil {
				t.Fatal(err)
			}
			reopenStore(t, f.App)
			c := f.Config
			c.SonarrUpgrades = false
			f.App = newTestApp(c, f.Store, f.p, f.Catalog, f.Queue)
			f.mode.Store(tc.mode)
			if original, err := f.Store.Source(src.ID); err != nil || original.SeriesID != 0 || original.Filename != src.Filename {
				t.Fatal("signed ticket changed", err)
			}
			if tc.paused {
				if err := f.Queue.Action(id, "resume", false); err != nil {
					t.Fatal(err)
				}
			}
			f.Queue.Process(t.Context(), id)
			j := job(t, f.App, id)
			if tc.mode == "missing" {
				if j.Status != "Completed" || f.p.resolves.Load() != 1 || j.Name != src.jobName() {
					t.Fatal("missing episode", j.Status, j.Error, j.Name)
				}
			} else if j.Status != "Failed" || j.AttemptID != 0 || f.p.resolves.Load() != 0 {
				t.Fatal("owned episode", j.Status, j.Error)
			}
		})
	}
}

func TestSonarrIncompleteOwnership(t *testing.T) {
	for _, mode := range []string{"unknown ownership", "nested sibling", "conflicting sibling", "unknown sibling"} {
		t.Run(mode, func(t *testing.T) {
			f := setupUpgrade(t, true)
			if mode == "unknown ownership" {
				f.mode.Store("missing")
			}
			src := f.result(t)
			id, err := f.Queue.Add(t.Context(), src.ID, false, "tv")
			if err != nil {
				t.Fatal(err)
			}
			f.Queue.provider = &movieProvider{fakeProvider: f.p, onCheck: func() { f.mode.Store(mode) }}
			f.Queue.Process(t.Context(), id)
			if j := job(t, f.App, id); f.mode.Load() != mode || j.Status != "Failed" || j.AttemptID != 0 || f.p.resolves.Load() != 0 {
				t.Fatal("incomplete ownership", j.Status, j.Error)
			}
			if err := f.Queue.Action(id, "delete", true); err != nil {
				t.Fatal(err)
			}
			if rows, err := f.Search(t.Context(), f.query); err != nil || len(rows) != 0 {
				t.Fatal("interactive results", len(rows), err)
			}
			d := NewDiscovery(f.App, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
			if err := d.Refresh(t.Context(), time.Now()); err != nil {
				t.Fatal(err)
			}
			if rows, err := d.Releases(); err != nil || len(rows) != 0 {
				t.Fatal("RSS results", len(rows), err)
			}
		})
	}
}

func TestManagedEpisodeRejectsMultipleTokens(t *testing.T) {
	for _, token := range []string{"S01E01.S01E02", "S01E01_1x02", "S01E01.S01.E02v2"} {
		t.Run(token, func(t *testing.T) {
			f := setupUpgrade(t, true)
			f.mode.Store("mixed")
			f.query.Set("ep", "1")
			f.p.rows[0].Filename = strings.Replace(testName, "S01E02", token, 1)
			if rows, err := f.Search(t.Context(), f.query); err != nil || len(rows) != 0 {
				t.Fatal("ambiguous episode offered", len(rows), err)
			}
			old := f.plain(t)
			old.SeriesID, old.TVDB, old.Season, old.Episode = 1, 100, 1, 1
			old, err := f.Store.SaveSource(old)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Queue.Add(t.Context(), old.ID, false, "tv"); err != errSonarrCheck {
				t.Fatal("accepted old ambiguous ticket", err)
			}
		})
	}
}

func TestSonarrIneligibleSearchPreservesQuota(t *testing.T) {
	f := setupUpgrade(t, true)
	f.mode.Store("limit")
	for i := 2; i <= 62; i++ {
		f.query.Set("ep", fmt.Sprint(i))
		if rows, err := f.Search(t.Context(), f.query); err != nil || len(rows) != 0 {
			t.Fatal(i, len(rows), err)
		}
	}
	f.query.Del("ep")
	f.query.Set("season", "2")
	if rows, err := f.Search(t.Context(), f.query); err != nil || len(rows) != 0 || f.p.searches.Load() != 0 {
		t.Fatal("ineligible queries reached provider", f.p.searches.Load(), err)
	}
	f.p.rows[0].Filename = strings.Replace(testName, "E02", "E01", 1)
	f.query.Set("season", "1")
	f.query.Set("ep", "1")
	f.result(t)
	f.query.Del("ep")
	f.result(t)
	f.query.Del("season")
	f.result(t)
}
