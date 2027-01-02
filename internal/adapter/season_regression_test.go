package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSeasonMultiEpisodeOverlap(t *testing.T) {
	for _, token := range []string{"S01E01E02", "1x01x02", "S01E01v2"} {
		t.Run(token, func(t *testing.T) { checkSeasonOverlap(t, token) })
	}
}

func checkSeasonOverlap(t *testing.T, token string) {
	t.Helper()
	for _, order := range []string{"pack first", "multi first", "alias added later", "different season"} {
		t.Run(order, func(t *testing.T) {
			a, p, c := seasonFixture(t)
			pack := seasonResults(t, a)[0]
			name := "Przykladowy.Serial.PL." + token + ".720p.mkv"
			switch order {
			case "alias added later":
				name = "Alternate_Title_" + token + "_720p.mkv"
			case "different season":
				name = strings.NewReplacer("S01", "S02", "1x", "2x").Replace(name)
			}
			p.rows = []SearchRow{{Filename: name, URL: "https://other.test/multi", Size: int64(len(testData))}}
			rows, err := a.Search(t.Context(), url.Values{"t": {"search"}, "q": {name}})
			if err != nil || len(rows) != 1 || rows[0].SeriesID != 0 {
				t.Fatal(rows, err)
			}
			first, second := pack, rows[0]
			if order == "multi first" {
				first, second = second, first
			}
			id, err := a.Queue.Add(t.Context(), first.ID, false, "tv")
			if err != nil {
				t.Fatal(err)
			}
			reopenStore(t, a)
			next, err := a.Queue.Add(t.Context(), second.ID, false, "tv")
			if order == "pack first" || order == "multi first" {
				if err != errSeasonOverlap {
					t.Fatal("expected overlap", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if order == "alias added later" {
				c.shows[0].AlternateTitles = []seriesTitle{{Title: "Alternate Title"}}
				a.Queue.Process(t.Context(), next)
				a.Queue.Process(t.Context(), id)
				if p.resolves.Load() != 0 {
					t.Fatal("spent on overlapping jobs", p.resolves.Load())
				}
			}
		})
	}
}

func TestSeasonReaddedSeries(t *testing.T) {
	for _, scenario := range []string{"same files", "new host", "single", "single first", "renamed", "new alias", "unrelated"} {
		t.Run(scenario, func(t *testing.T) {
			a, p, c := seasonFixture(t)
			var id string
			if scenario == "single first" {
				id = addJob(t, a)
			} else {
				id = seasonJob(t, a)
			}
			// Leave a paid episode staged when Sonarr removes the series.
			c.seasonMissing = func(_, _, _ int) bool { return p.resolves.Load() == 0 }
			a.Queue.Process(t.Context(), id)
			if p.resolves.Load() != 1 || scenario != "single first" && job(t, a, id).Volume != 1 {
				t.Fatal("expected one purchase")
			}
			reopenStore(t, a)
			c.shows[0].ID = 2
			c.seasonMissing = func(id, season, n int) bool { return id == 2 && season == 1 && n == 3 }
			if scenario == "renamed" || scenario == "unrelated" {
				c.shows[0].Title = "Another Title"
				if scenario == "unrelated" {
					c.shows[0].TVDB = 200
				}
				for i := range p.rows {
					p.rows[i].Filename = strings.Replace(p.rows[i].Filename, "Przykladowy.Serial.PL", "Another.Title", 1)
				}
			}
			if scenario != "same files" {
				for i := range p.rows {
					p.rows[i].URL = strings.Replace(p.rows[i].URL, "files.test", "other.test", 1)
				}
			}
			params := url.Values{"t": {"tvsearch"}, "season": {"1"}, "tvdbid": {fmt.Sprint(c.shows[0].TVDB)}}
			switch scenario {
			case "single":
				params.Set("ep", "2")
			case "new alias":
				c.shows[0].AlternateTitles = []seriesTitle{{Title: "Alternate Title"}}
				p.rows = []SearchRow{{Filename: "Alternate.Title.S01E01.720p.mkv", URL: "https://other.test/alias", Size: int64(len(testData))}}
				params = url.Values{"t": {"search"}, "q": {"Alternate Title"}}
			}
			rows, err := a.Search(t.Context(), params)
			if err != nil || len(rows) == 0 || rows[0].SeasonPack != (scenario != "single" && scenario != "new alias") {
				t.Fatal("unexpected search", len(rows), err)
			}
			next, err := a.Queue.Add(t.Context(), rows[0].ID, false, "tv")
			if scenario == "unrelated" {
				if err != nil || next == id {
					t.Fatal("blocked a different show", err)
				}
				return
			}
			if err != errSeasonOverlap {
				t.Fatal("expected overlap, reused stale job:", next == id, err)
			}
			if err := a.Queue.Action(id, "delete", true); err != nil {
				t.Fatal(err)
			}
			if _, err := a.Queue.Add(t.Context(), rows[0].ID, false, "tv"); err != nil {
				t.Fatal("claim not released", err)
			}
		})
	}
}

func TestSeasonByteLimitRequiresManualRetry(t *testing.T) {
	a, p, _ := seasonFixture(t)
	id := seasonJob(t, a)
	q := a.Queue
	q.dailyBytes = 3 * int64(len(testData))
	if err := reserveUTC(a.Store.db, q.now(), 1, q.dailyBytes); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if p.resolves.Load() != 0 {
		t.Fatal("spent before reset")
	}
	reopenStore(t, a)
	midnight := nextMidnight(q.now().UTC())
	q.now = func() time.Time { return midnight }
	if q.Process(t.Context(), id) || p.resolves.Load() != 0 {
		t.Fatal("automatically retried at midnight", p.resolves.Load())
	}
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if job(t, a, id).Status != "Completed" || p.resolves.Load() != 3 {
		t.Fatal("manual retry did not complete")
	}
}

func TestSeasonReaddedSeriesRSS(t *testing.T) {
	a, p, c := seasonFixture(t)
	id := seasonJob(t, a)
	c.shows[0].ID = 2
	c.candidates = []Candidate{{Source: Source{SeriesID: 2, TVDB: 100, Season: 1, Episode: 2}, show: c.shows[0]}}
	now := time.Now()
	d := NewDiscovery(a, now.Add(-time.Hour))
	before := p.searches.Load()
	if err := d.Refresh(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if rows, err := d.Releases(); err != nil || len(rows) != 0 || p.searches.Load() != before {
		t.Fatal("rediscovered an episode covered by a pack", len(rows), err)
	}
	if err := a.Queue.Action(id, "delete", true); err != nil {
		t.Fatal(err)
	}
	if err := d.Refresh(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if rows, err := d.Releases(); err != nil || len(rows) != 1 || rows[0].SeriesID != 2 {
		t.Fatal("expected episode after pack removal", len(rows), err)
	}
}

func TestSeasonLegacyEpisodeClaim(t *testing.T) {
	a, _, c := seasonFixture(t)
	legacy := source(t, a)
	legacy.TVDB = 0
	legacy.URL = "https://other.test/legacy"
	legacy, err := a.Store.SaveSource(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Queue.Add(t.Context(), legacy.ID, false, "tv"); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
	c.shows[0].ID = 2
	c.seasonMissing = func(id, season, n int) bool { return id == 2 && season == 1 && n == 3 }
	pack := seasonResults(t, a)[0]
	if _, err := a.Queue.Add(t.Context(), pack.ID, false, "tv"); err != errSeasonOverlap {
		t.Fatal("lost pre-upgrade episode claim", err)
	}
}

func TestSeasonReusedSonarrID(t *testing.T) {
	a, p, c := seasonFixture(t)
	id := seasonJob(t, a)
	c.shows[0].TVDB = 200
	a.Queue.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Failed" || p.resolves.Load() != 0 {
		t.Fatal("spent against the wrong series", j.Status, p.resolves.Load())
	}
}

func TestSeasonUnrelatedSeriesReusingID(t *testing.T) {
	a, p, c := seasonFixture(t)
	old := seasonJob(t, a)
	a.Queue.Process(t.Context(), old)
	reopenStore(t, a)
	c.shows[0].TVDB, c.shows[0].Title = 200, "Another Show"
	for i := range p.rows {
		p.rows[i].Filename = strings.Replace(p.rows[i].Filename, "Przykladowy.Serial.PL", "Another.Show", 1)
		p.rows[i].URL += "-new"
	}
	c.candidates = []Candidate{{Source: Source{SeriesID: 1, TVDB: 200, Season: 1, Episode: 2}, show: c.shows[0]}}
	d := NewDiscovery(a, time.Now().Add(-time.Hour))
	if err := d.Refresh(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if rows, err := d.Releases(); err != nil || len(rows) != 1 || rows[0].TVDB != 200 {
		t.Error("unrelated episode hidden from RSS", len(rows), err)
	}
	rows, err := a.Search(t.Context(), url.Values{"t": {"tvsearch"}, "tvdbid": {"200"}, "season": {"1"}})
	if err != nil || len(rows) == 0 || !rows[0].SeasonPack {
		t.Fatal("expected second series", err)
	}
	id, err := a.Queue.Add(t.Context(), rows[0].ID, false, "tv")
	if err != nil || id == old {
		t.Fatal("unrelated pack blocked or reused old job", err)
	}
	a.Queue.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != 6 {
		t.Fatal(j.Status, j.Error, p.resolves.Load())
	}
}

func TestSeasonAliasLifetime(t *testing.T) {
	for _, when := range []string{"admission", "before purchase", "after disabling packs"} {
		t.Run(when, func(t *testing.T) {
			a, p, c := seasonFixture(t)
			pack := seasonResults(t, a)[0]
			alias := []seriesTitle{{Title: "Alternate Title", Season: 1}}
			if when == "admission" {
				c.shows[0].AlternateTitles = alias
			}
			id, err := a.Queue.Add(t.Context(), pack.ID, false, "tv")
			if err != nil {
				t.Fatal(err)
			}
			c.shows[0].AlternateTitles = nil
			if when == "before purchase" {
				a.Queue.provider = seasonProvider{p, func(s Source) (FileQuote, error) {
					c.shows[0].AlternateTitles = alias
					return FileQuote{Hash: "fixture", Charge: &s.Size}, nil
				}}
			}
			c.seasonMissing = func(_, _, _ int) bool { return p.resolves.Load() == 0 }
			a.Queue.Process(t.Context(), id)
			if j := job(t, a, id); j.Volume != 1 || j.SourceID != pack.ID {
				t.Fatal("expected a staged episode under the original ticket")
			}
			reopenStore(t, a)
			c.shows[0].AlternateTitles = nil
			if when == "after disabling packs" {
				a.Config.SeasonPacksEnabled, a.Queue.seasonPacks = false, false
				c.shows[0].AlternateTitles = alias
			}
			single, err := a.Store.SaveSource(Source{Filename: "Alternate.Title.S01E01.720p.mkv", URL: "https://other.test/alias", Size: int64(len(testData))})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.Queue.Add(t.Context(), single.ID, false, "tv"); err != errSeasonOverlap {
				t.Fatal("lost claim on staged episode", err)
			}
			if err := a.Queue.Action(id, "delete", true); err != nil {
				t.Fatal(err)
			}
			// Without outstanding packs a generic grab must not depend on Sonarr.
			a.Queue.catalog = nil
			if _, err := a.Queue.Add(t.Context(), single.ID, false, "tv"); err != nil {
				t.Fatal("claim not released", err)
			}
		})
	}
}

func TestSeasonStageBeforeRetry(t *testing.T) {
	for _, name := range []string{".DS_Store", "orphan.avi", strings.Replace(testName, "E02", "E03", 1), testName + ".part"} {
		t.Run(name, func(t *testing.T) {
			a, p, c := seasonFixture(t)
			id := seasonJob(t, a)
			c.seasonMissing = func(_, _, _ int) bool { return p.resolves.Load() == 0 }
			a.Queue.Process(t.Context(), id)
			if job(t, a, id).Volume != 1 {
				t.Fatal("expected one staged episode")
			}
			folder, _ := a.Queue.Folder(id)
			path := filepath.Join(seasonStage(folder), name)
			if err := os.WriteFile(path, []byte("partial"), 0600); err != nil {
				t.Fatal(err)
			}
			reopenStore(t, a)
			c.seasonMissing = func(_, _, _ int) bool { return true }
			if err := a.Queue.Action(id, "retry", false); err != nil {
				t.Fatal(err)
			}
			a.Queue.Process(t.Context(), id)
			j := job(t, a, id)
			if name == testName+".part" {
				if j.Status != "Completed" || p.resolves.Load() != 3 {
					t.Fatal("valid partial rejected", j.Error)
				}
				return
			}
			if j.Status != "Failed" || p.resolves.Load() != 1 || j.Volume != 1 {
				t.Fatal("spent before checking staging", j.Status, j.Error, p.resolves.Load())
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "partial" {
				t.Fatal("unexpected file altered", err)
			}
		})
	}
}

func TestSeasonResumeVerifiedPartial(t *testing.T) {
	a, p, _ := seasonFixture(t)
	id := seasonJob(t, a)
	q := a.Queue
	validate := q.validate
	q.validate = func(context.Context, string, string) error { return fail("probe unavailable") }
	q.Process(t.Context(), id)
	j := job(t, a, id)
	if !j.VolumeVerified || j.Volume != 0 || p.resolves.Load() != 1 {
		t.Fatal("expected a synced first episode")
	}
	// Reproduce a stop between recording clean EOF and renaming the file.
	folder, _ := q.Folder(id)
	src, err := a.Store.Source(j.SourceID)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(seasonStage(folder), src.Parts[0].Filename)
	if err := os.Rename(path, path+".part"); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
	q.validate = validate
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != 3 {
		t.Fatal(j.Status, j.Error, p.resolves.Load())
	}
}

func TestSeasonExplicitSearch(t *testing.T) {
	a, _, _ := seasonFixture(t)
	for _, params := range []url.Values{
		{"tvdbid": {"100"}, "season": {"1"}, "q": {"Przykladowy Serial PL 1x01x02"}},
		{"tvdbid": {"100"}, "season": {"1"}, "q": {"Przykladowy Serial PL S01E01v2"}},
		{"q": {"Przykladowy Serial PL S01E00"}},
		{"q": {"Przykladowy Serial PL S01E00"}, "season": {"1"}},
		{"tvdbid": {"100"}, "season": {"1"}, "ep": {"0"}},
		{"tvdbid": {"100"}, "season": {"1"}, "q": {"Przykladowy_Serial_PL_S01E00"}},
		{"tvdbid": {"100"}, "season": {"1"}, "ep": {""}},
		{"tvdbid": {"100"}},
	} {
		params.Set("t", "tvsearch")
		rows, err := a.Search(t.Context(), params)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range rows {
			if s.SeasonPack {
				t.Errorf("%v returned a full season", params)
			}
		}
	}
	if !seasonResults(t, a)[0].SeasonPack {
		t.Fatal("missing explicit pack")
	}
}

func TestSeasonProbeBeforeNextCharge(t *testing.T) {
	a, p, _ := seasonFixture(t)
	id := seasonJob(t, a)
	folder, _ := a.Queue.Folder(id)
	validate := a.Queue.validate
	a.Queue.validate = func(_ context.Context, _, filename string) error {
		if strings.Contains(filename, "S01E01") {
			return fail("rejected E01")
		}
		return nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			reopenStore(t, a)
			if err := a.Queue.Action(id, "retry", false); err != nil {
				t.Fatal(err)
			}
		}
		a.Queue.Process(t.Context(), id)
		j := job(t, a, id)
		if j.Status != "Failed" || j.Error != "rejected E01" || p.resolves.Load() != 1 {
			t.Fatalf("attempt %d: status=%s error=%q purchases=%d", attempt, j.Status, j.Error, p.resolves.Load())
		}
		if _, err := os.Stat(folder); !os.IsNotExist(err) {
			t.Fatal("published incomplete season")
		}
	}
	a.Queue.validate = validate
	if err := a.Queue.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	a.Queue.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != 3 {
		t.Fatal(j.Status, j.Error, p.resolves.Load())
	}
}

func TestSeasonAliasRefresh(t *testing.T) {
	for _, order := range []string{"pack first", "single first", "both queued", "unrelated"} {
		t.Run(order, func(t *testing.T) {
			a, p, c := seasonFixture(t)
			pack := seasonResults(t, a)[0]
			p.rows = []SearchRow{{Filename: "Alternate.Title.S01E02.720p.WEB-DL.mkv", URL: "https://other.test/2", Size: int64(len(testData))}}
			rows, err := a.Search(t.Context(), url.Values{"t": {"search"}, "q": {"Alternate Title S01E02"}})
			if err != nil || len(rows) != 1 || rows[0].SeriesID != 0 {
				t.Fatal(rows, err)
			}
			first, second := pack, rows[0]
			if order == "single first" {
				first, second = second, first
			}
			id, err := a.Queue.Add(t.Context(), first.ID, false, "tv")
			if err != nil {
				t.Fatal(err)
			}
			reopenStore(t, a)
			alias := []seriesTitle{{Title: "Alternate Title", Season: 1}}
			if order == "single first" || order == "pack first" {
				c.shows[0].AlternateTitles = alias
			}
			next, err := a.Queue.Add(t.Context(), second.ID, false, "tv")
			if order == "single first" || order == "pack first" {
				if err == nil || publicError(err) != "season pack overlaps another download" {
					t.Fatal("expected overlap", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if order == "both queued" {
				c.shows[0].AlternateTitles = alias
			}
			a.Queue.Process(t.Context(), id)
			a.Queue.Process(t.Context(), next)
			if order == "both queued" {
				if p.resolves.Load() != 0 {
					t.Fatal("spent after alias change", p.resolves.Load())
				}
				if err := a.Queue.Action(next, "delete", true); err != nil {
					t.Fatal(err)
				}
				if err := a.Queue.Action(id, "retry", false); err != nil {
					t.Fatal(err)
				}
				a.Queue.Process(t.Context(), id)
				if job(t, a, id).Status != "Completed" || p.resolves.Load() != 3 {
					t.Fatal("claim not released")
				}
			} else if job(t, a, id).Status != "Completed" || job(t, a, next).Status != "Completed" {
				t.Fatal("blocked unrelated series")
			}
		})
	}
}

func TestSeasonDifferentPackConflicts(t *testing.T) {
	for _, change := range []string{"quality", "host", "episode count"} {
		t.Run(change, func(t *testing.T) {
			a, p, c := seasonFixture(t)
			id := seasonJob(t, a)
			old := job(t, a, id)
			if again, err := a.Queue.Add(t.Context(), old.SourceID, false, "tv"); err != nil || again != id {
				t.Fatal("identical retry", again, err)
			}
			switch change {
			case "quality":
				for i := range p.rows {
					p.rows[i].Filename = strings.Replace(p.rows[i].Filename, "1080p", "720p", 1)
					p.rows[i].URL += "new"
				}
			case "host":
				for i := range p.rows {
					p.rows[i].Host = "new"
					p.rows[i].URL = strings.Replace(p.rows[i].URL, "files.test", "other.test", 1)
				}
			case "episode count":
				p.rows = append(p.rows, SearchRow{Filename: strings.Replace(testName, "E02", "E04", 1), URL: "https://files.test/4", Host: "files", Size: int64(len(testData))})
				c.shows[0].Seasons[0].Statistics.Total = 4
				c.seasonMissing = func(_, _, n int) bool { return n == 4 }
				a.Queue.Process(t.Context(), id)
				if job(t, a, id).Status != "Failed" {
					t.Fatal("obsolete pack still eligible")
				}
			}
			expireResults(a.Config.Accounts)
			desired := seasonResults(t, a)[0]
			if !desired.SeasonPack || desired.ID == old.SourceID {
				t.Fatal("missing replacement")
			}
			_, err := a.Sab(t.Context(), url.Values{"mode": {"addurl"}, "name": {a.resultLink(desired.ID)}}, nil)
			if err == nil || publicError(err) != "season pack overlaps another download" {
				t.Fatal("different pack reported as success", err)
			}
			if j := job(t, a, id); j.SourceID != old.SourceID || j.Archived || p.resolves.Load() != 0 {
				t.Fatal("original job changed")
			}
		})
	}
}

type seasonServerFixture struct{ *fakeProvider }

func (p seasonServerFixture) Check(_ context.Context, s Source) (FileQuote, error) {
	return FileQuote{Charge: &s.Size, Hash: "fixture", Server: s.Filename == testName}, nil
}
func (p seasonServerFixture) serverFiles(context.Context) ([]serverFile, error) {
	return []serverFile{{ID: json.Number("42"), Original: "https://files.test/2", Size: json.Number(fmt.Sprint(len(testData))), Name: testName, Status: json.RawMessage(`"finish"`), URL: "https://cdn.example.test/unsupported"}}, nil
}
func (p seasonServerFixture) startServer(context.Context, string, func() error) error {
	panic("unexpected job")
}

func TestSeasonCheckFinishedCopyBeforeSpending(t *testing.T) {
	a, p, _ := seasonFixture(t)
	a.Queue.provider = seasonServerFixture{p}
	a.Queue.serverDownloads = true
	id := seasonJob(t, a)
	a.Queue.Process(t.Context(), id)
	j := job(t, a, id)
	if p.resolves.Load() != 0 || j.Status != "Failed" || j.Error != "unsafe download URL" {
		t.Errorf("known unusable E02, purchases=%d, volume=%d, error=%s", p.resolves.Load(), j.Volume, j.Error)
	}
	if ready, err := (serverFile{Status: json.RawMessage(`"pending"`)}).ready(); err != nil || ready {
		t.Fatal("pending file needs no URL", err)
	}
}
