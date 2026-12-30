package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func seasonFixture(t *testing.T) (*App, *fakeProvider, *fakeCatalog) {
	a, p, c := fixture(t)
	a.Config.SeasonPacksEnabled = true
	a.Queue.seasonPacks = true
	season := sonarrSeason{Number: 1, Monitored: true}
	season.Statistics.Total = 3
	c.shows[0].Seasons = []sonarrSeason{season}
	c.seasonMissing = func(id, season, n int) bool { return id == 1 && season == 1 && n == 3 && !c.exists.Load() }
	p.rows = nil
	for _, i := range []int{3, 1, 2} {
		p.rows = append(p.rows, SearchRow{Filename: strings.Replace(testName, "E02", fmt.Sprintf("E%02d", i), 1), URL: fmt.Sprintf("https://files.test/%d", i), Host: "files", Size: int64(len(testData))})
	}
	return a, p, c
}
func seasonResults(t *testing.T, a *App) []Source {
	t.Helper()
	rows, err := a.Search(t.Context(), url.Values{"t": {"tvsearch"}, "tvdbid": {"100"}, "season": {"1"}})
	if err != nil {
		t.Fatal(err)
	}
	return rows
}
func seasonJob(t *testing.T, a *App) string {
	t.Helper()
	rows := seasonResults(t, a)
	if len(rows) != 4 || !rows[0].SeasonPack {
		t.Fatal("missing season", len(rows))
	}
	id, err := a.Queue.Add(t.Context(), rows[0].ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestSeasonSearch(t *testing.T) {
	a, p, c := seasonFixture(t)
	a.Config.SeasonPacksEnabled = false
	if rows := seasonResults(t, a); len(rows) != 3 {
		t.Fatal("disabled", rows)
	}
	a.Config.SeasonPacksEnabled = true
	rows := seasonResults(t, a)
	if len(rows) != 4 || !rows[0].SeasonPack || rows[0].Filename != "Przykladowy.Serial.PL.S01.COMPLETE.1080p.WEB-DL" || rows[0].Size != 3*int64(len(testData)) || rows[0].Parts[0] != p.rows[1] {
		t.Fatal(rows)
	}
	if source(t, a).SeasonPack {
		t.Fatal("episode search included pack")
	}
	c.exists.Store(true)
	if len(seasonResults(t, a)) != 3 {
		t.Fatal("cache bypassed Sonarr")
	}
	if _, err := a.Queue.Add(t.Context(), rows[0].ID, false, ""); err == nil {
		t.Fatal("accepted after library changed")
	}
	c.exists.Store(false)
	a.Queue.seasonPacks = false
	if _, err := a.Queue.Add(t.Context(), rows[0].ID, false, ""); err == nil {
		t.Fatal("disabled stale ticket accepted")
	}
}
func TestSeasonRejectUnsafeGroups(t *testing.T) {
	for _, test := range []string{"host", "domain", "quality", "gap", "duplicate", "same URL", "range", "nested", "size", "unmonitored", "too many", "two episodes"} {
		t.Run(test, func(t *testing.T) {
			a, p, c := seasonFixture(t)
			switch test {
			case "host":
				p.rows[0].Host = "other"
			case "domain":
				p.rows[0].URL = "https://other.test/3"
			case "quality":
				p.rows[0].Filename = strings.Replace(p.rows[0].Filename, "1080p", "720p", 1)
			case "gap":
				p.rows = p.rows[:2]
			case "duplicate":
				extra := p.rows[0]
				extra.URL += "x"
				p.rows = append(p.rows, extra)
			case "same URL":
				p.rows[0].URL = p.rows[1].URL
			case "range":
				p.rows[0].Filename = strings.Replace(p.rows[0].Filename, "E03", "E03-E04", 1)
			case "nested":
				for i := range p.rows {
					p.rows[i].Filename += ".zip"
				}
				a.Config.ArchiveExtractionEnabled = true
			case "size":
				a.Config.MaxFileBytes = int64(len(testData) * 2)
			case "unmonitored":
				c.shows[0].Seasons[0].Monitored = false
			case "too many":
				c.shows[0].Seasons[0].Statistics.Total = maxVolumes + 1
			case "two episodes":
				for i := range p.rows {
					p.rows[i].Filename += ".S01E04.mkv"
				}
			}
			for _, r := range seasonResults(t, a) {
				if r.SeasonPack {
					t.Fatal("unsafe pack returned")
				}
			}
		})
	}
}

func TestSeasonSonarrEligibility(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	base := func(n int) map[string]any {
		return map[string]any{"id": 100 + n, "seriesId": 10, "seasonNumber": 1, "episodeNumber": n, "monitored": true, "hasFile": false, "airDateUtc": now.Add(-time.Hour)}
	}
	for _, tc := range []struct {
		field string
		value any
	}{{"", nil}, {"seriesId", 11}, {"seasonNumber", 0}, {"episodeNumber", 1}, {"hasFile", true}, {"hasFile", nil}, {"episodeFileId", 398}, {"episodeFile", map[string]int{"id": 398}}, {"monitored", false}, {"airDateUtc", nil}, {"airDateUtc", now.Add(time.Hour)}} {
		t.Run(tc.field, func(t *testing.T) {
			row := base(2)
			row[tc.field] = tc.value
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.RequestURI() != "/api/v3/episode?seriesId=10&seasonNumber=1" {
					t.Error("wrong query")
				}
				json.NewEncoder(w).Encode([]any{row, base(1)})
			}))
			defer srv.Close()
			sonarr := NewSonarr(srv.URL, "fixture")
			ids, err := sonarr.MissingSeason(t.Context(), 10, 1, 2, now)
			if err != nil || (ids != nil) != (tc.field == "") || ids != nil && !slices.Equal(ids, []int{101, 102}) {
				t.Fatal(ids, err)
			}
			if ids, _ := sonarr.MissingSeason(t.Context(), 10, 1, 3, now); ids != nil {
				t.Fatal("partial list")
			}
		})
	}
}

func TestSeasonAdmission(t *testing.T) {
	for _, scenario := range []string{"single first", "pack first", "concurrent"} {
		t.Run(scenario, func(t *testing.T) {
			a, _, _ := seasonFixture(t)
			pack := seasonResults(t, a)[0]
			single := source(t, a)
			single.URL = "https://another.test/episode"
			single, err := a.Store.SaveSource(single)
			if err != nil {
				t.Fatal(err)
			}
			add := func(id string) error { _, err := a.Queue.Add(t.Context(), id, true, ""); return err }
			switch scenario {
			case "single first":
				if add(single.ID) != nil || add(pack.ID) == nil {
					t.Fatal("overlap")
				}
			case "pack first":
				if add(pack.ID) != nil || add(pack.ID) != nil {
					t.Fatal("duplicate pack")
				}
				reopenStore(t, a)
				pending, err := a.Store.Pending()
				if err != nil || !pending.covers(single) || add(single.ID) == nil {
					t.Fatal("lost claim", pending, err)
				}
			case "concurrent":
				var wg sync.WaitGroup
				var one, two error
				wg.Go(func() { one = add(pack.ID) })
				wg.Go(func() { two = add(single.ID) })
				wg.Wait()
				if (one == nil) == (two == nil) {
					t.Fatal(one, two)
				}
			}
			jobs, err := a.Store.Jobs()
			if err != nil || len(jobs) != 1 {
				t.Fatal("admitted overlapping jobs")
			}
			if err := a.Queue.Action(jobs[0].ID, "delete", true); err != nil {
				t.Fatal(err)
			}
			if add(pack.ID) != nil {
				t.Fatal("claim not released")
			}
		})
	}
}

type seasonProvider struct {
	*fakeProvider
	check func(Source) (FileQuote, error)
}

func (p seasonProvider) Check(_ context.Context, s Source) (FileQuote, error) { return p.check(s) }
func TestSeasonSpending(t *testing.T) {
	for _, scenario := range []string{"unavailable", "unpriced", "server required", "daily", "daily remaining", "byte cap", "reserve", "space", "price increase", "changed library", "unpriced unlimited", "balance"} {
		t.Run(scenario, func(t *testing.T) {
			a, p, c := seasonFixture(t)
			id := seasonJob(t, a)
			size := int64(len(testData))
			q := a.Queue
			q.limits.Daily = 3 * size
			switch scenario {
			case "unpriced unlimited":
				q.limits.Daily = 0
			case "daily":
				q.limits.Daily--
			case "daily remaining":
				if _, err := reserveTransfer(a.Store.db, "older", 1, q.limits.Daily, q.now()); err != nil {
					t.Fatal(err)
				}
			case "byte cap":
				q.limits.Daily = 0
				q.dailyBytes = 3*size - 1
			case "reserve":
				q.limits.Reserve = 100*gib - (gib+99)/100 - 2*size
			case "space":
				q.freeSpace = func() (uint64, error) { return uint64(gib + 3*size - 1), nil }
			case "balance":
				q.limits.Daily = 0
			}
			checks := 0
			q.provider = seasonProvider{p, func(s Source) (FileQuote, error) {
				checks++
				quote := FileQuote{Hash: "test", Charge: &s.Size}
				if scenario == "balance" {
					s.Size = 40 * gib
				}
				if s.Filename == testName {
					switch scenario {
					case "unavailable":
						return FileQuote{}, errFileUnavailable
					case "unpriced", "unpriced unlimited":
						quote.Charge = nil
					case "server required":
						quote.Server = true
					case "changed library":
						c.exists.Store(true)
					}
				}
				if checks > 3 && scenario == "price increase" {
					s.Size++
				}
				return quote, nil
			}}
			q.Process(t.Context(), id)
			j := job(t, a, id)
			if p.resolves.Load() != 0 || (j.Status != "Failed" && j.Status != "Paused") {
				t.Fatal(j, p.resolves.Load())
			}
			if scenario == "daily remaining" && (j.Status != "Paused" || j.RetryAt == 0) {
				t.Fatal(j)
			}
		})
	}
}

func TestSeasonRecoveryAndPublication(t *testing.T) {
	a, p, _ := seasonFixture(t)
	id := seasonJob(t, a)
	q := a.Queue
	folder, _ := q.Folder(id)
	checks := 0
	q.provider = seasonProvider{p, func(s Source) (FileQuote, error) {
		checks++
		if checks == 5 {
			return FileQuote{}, errFileUnavailable
		}
		return FileQuote{Hash: "test", Charge: &s.Size}, nil
	}}
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Volume != 1 || j.Status != "Failed" || p.resolves.Load() != 1 {
		t.Fatal(j)
	}
	if _, err := os.Stat(folder); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial season visible", err)
	}
	reopenStore(t, a)
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	j := job(t, a, id)
	if j.Status != "Completed" || j.Volume != 3 || j.Size != 3*int64(len(testData)) || j.Downloaded != j.Size || p.resolves.Load() != 3 {
		t.Fatal(j)
	}
	files, err := os.ReadDir(folder)
	if err != nil || len(files) != 3 {
		t.Fatal(files, err)
	}
	for _, r := range p.rows {
		if err := q.validate(t.Context(), filepath.Join(folder, r.Filename), r.Filename); err != nil {
			t.Fatal(err)
		}
	}
	report, err := q.transferReport(t.Context(), 1)
	if err != nil || report.Totals.Direct != 3 || report.Totals.Quoted != j.Size {
		t.Fatal(report.Totals, err)
	}
}

func TestSeasonGenericDuplicate(t *testing.T) {
	a, _, c := seasonFixture(t)
	c.shows[0].AlternateTitles = []seriesTitle{{Title: "Alternate Title"}}
	id := seasonJob(t, a)
	single, err := a.Store.SaveSource(Source{Filename: "Alternate.Title.S01E02.720p.mkv", URL: "https://another.test/single", Size: 99})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Queue.Add(t.Context(), single.ID, false, ""); err == nil {
		t.Fatal("generic alias bypassed pack")
	}
	if err = a.Queue.Action(id, "delete", true); err != nil {
		t.Fatal(err)
	}
	if _, err = a.Queue.Add(t.Context(), single.ID, false, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = a.Queue.Add(t.Context(), seasonResults(t, a)[0].ID, false, ""); err == nil {
		t.Fatal("pack bypassed generic alias")
	}
}
func TestSeasonRejectPartialPublication(t *testing.T) {
	a, p, _ := seasonFixture(t)
	id := seasonJob(t, a)
	folder, _ := a.Queue.Folder(id)
	a.Queue.validate = func(_ context.Context, _, filename string) error {
		if filename == testName {
			return fail("invalid episode")
		}
		return nil
	}
	a.Queue.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Failed" {
		t.Fatal(j)
	}
	if _, err := os.Stat(folder); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published incomplete season")
	}
	if p.resolves.Load() > 3 {
		t.Fatal("extra charge")
	}
	if err := a.Queue.Action(id, "delete", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(seasonStage(folder)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("leftover episodes")
	}
}
func TestSeasonReuseServer(t *testing.T) {
	a, p, _ := seasonFixture(t)
	id := seasonJob(t, a)
	q := a.Queue
	q.serverDownloads = true
	q.limits.Daily = 1
	provider := NewTwojLimit("user", "password")
	q.provider = provider
	var files []string
	for i, r := range p.rows {
		files = append(files, fmt.Sprintf(`{"id":"%d","url":%q,"filename_full":%q,"filesize_bytes":"%d","status":"finish","download_url":"https://direct.twojlimit.pl/%d"}`, i+1, r.URL, r.Filename, r.Size, i))
	}
	provider.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.Path {
		case "/api/rest/login":
			body = `{"logged":true,"authtoken":"fixture"}`
		case "/api/rest/files/check":
			for _, r := range p.rows {
				if req.FormValue("url") == r.URL {
					body = fmt.Sprintf(`{"file":{"filename_full":%q,"hash":"fixture","sdownload":"1","chargeuser":10000}}`, r.Filename)
				}
			}
		case "/api/rest/files/get":
			body = serverList(files...)
		default:
			t.Fatal("unexpected charge", req.URL.Path)
		}
		return responseFor([]byte(body), 200, nil), nil
	})
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Completed" {
		t.Fatal(j)
	}
	report, err := q.transferReport(t.Context(), 1)
	if err != nil || report.Totals.Reused != 3 || report.Totals.Quoted != 0 {
		t.Fatal(report.Totals, err)
	}
}
