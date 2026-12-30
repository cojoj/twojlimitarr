package adapter

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTVMazeFeedSeriesIdentity(t *testing.T) {
	f := setupMaze(t, false)
	rows := f.results(t, "")
	if len(rows) != 4 || !rows[0].SeasonPack {
		t.Fatal(rows)
	}
	rows = append(rows, Source{Filename: "Unmanaged.S02E02.mkv", TVDB: 999}, Source{Filename: "Unknown.S02E02.mkv", SeriesID: 1})
	b, err := f.Feed(rows, 0, len(rows), false, 0)
	if err != nil {
		t.Fatal(err)
	}
	items := strings.Split(string(b), "<item>")[1:]
	if len(items) != len(rows) {
		t.Fatal(len(items))
	}
	for i, item := range items {
		if strings.Contains(item, `name="tvdbid"`) != (i < 4) || i < 4 && !strings.Contains(item, `name="tvdbid" value="100"`) {
			t.Error(item)
		}
	}
}

func (f *mazeFixture) generic(t *testing.T) Source {
	t.Helper()
	rows, err := f.Search(t.Context(), url.Values{"t": {"tvsearch"}, "q": {"Zorza Ciche Dni"}, "season": {"2"}, "ep": {"2"}})
	if err != nil || len(rows) != 1 || rows[0].SeriesID != 0 {
		t.Fatal(err, rows)
	}
	return rows[0]
}

func TestTVMazeGenericCannotBypassApproval(t *testing.T) {
	for _, order := range []string{"generic first", "managed first", "queued before discovery"} {
		t.Run(order, func(t *testing.T) {
			f := setupMaze(t, true)
			q := f.Queue
			q.sonarrUpgrades = true
			g := f.generic(t)
			var old string
			if order == "queued before discovery" {
				var err error
				old, err = q.Add(t.Context(), g.ID, false, "tv")
				if err != nil {
					t.Fatal(err)
				}
			}
			managed := f.results(t, "2")[0]
			if managed.MazeTitle == nil || !managed.MazeTitle.Review || managed.FileKey() != g.FileKey() || f.generic(t).ID != g.ID {
				t.Fatal("expected a cached generic ticket for the same file")
			}
			reopenStore(t, f.App)
			clear(q.tvmaze.cache)
			q.tvmaze.next = time.Time{}
			if old != "" {
				if _, err := q.Add(t.Context(), managed.ID, false, "tv"); !errors.Is(err, errGrabConflict) {
					t.Fatal(err)
				}
				q.tvmaze = nil
				q.Process(t.Context(), old)
				if f.p.resolves.Load() != 0 || job(t, f.App, old).Status == "Completed" {
					t.Fatal(job(t, f.App, old))
				}
				return
			}
			reject := func() {
				t.Helper()
				if _, err := q.Add(t.Context(), g.ID, false, "tv"); !errors.Is(err, errMazeClaim) && !errors.Is(err, errGrabConflict) {
					t.Fatalf("generic grab: %v", err)
				}
			}
			if order == "generic first" {
				reject()
			}
			id, err := q.Add(t.Context(), managed.ID, false, "tv")
			if err != nil {
				t.Fatal(err)
			}
			reject()
			q.Process(t.Context(), id)
			if j := job(t, f.App, id); j.Status != "Paused" || !j.TitleReview || f.p.resolves.Load() != 0 {
				t.Fatal(j)
			}
		})
	}
}

func TestTVMazeNativePackLearnsLaterAliases(t *testing.T) {
	for _, order := range []string{"pack first", "generic first", "late pack grab"} {
		t.Run(order, func(t *testing.T) {
			f := setupMaze(t, true)
			q := f.Queue
			g := f.generic(t)
			var single string
			if order == "generic first" {
				var err error
				single, err = q.Add(t.Context(), g.ID, false, "tv")
				if err != nil {
					t.Fatal(err)
				}
			}
			original := slices.Clone(f.p.rows)
			f.status = http.StatusServiceUnavailable
			for i := range f.p.rows {
				f.p.rows[i].Filename = strings.Replace(f.p.rows[i].Filename, "Zorza.Ciche.Dni", "Zorza.Nad.rzeka", 1)
				f.p.rows[i].URL += "native"
			}
			pack := f.results(t, "")[0]
			if !pack.SeasonPack || pack.MazeTitle != nil {
				t.Fatal(pack)
			}
			addPack := func() string {
				t.Helper()
				id, err := q.Add(t.Context(), pack.ID, false, "tv")
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			var id string
			if order != "late pack grab" {
				id = addPack()
			}
			f.p.rows = original
			f.status = http.StatusOK
			clear(q.tvmaze.cache)
			q.tvmaze.next = time.Time{}
			if rows := f.results(t, ""); len(rows) != 4 || rows[0].MazeTitle == nil {
				t.Fatal(rows)
			}
			reopenStore(t, f.App)
			q.tvmaze = nil
			if id == "" {
				id = addPack()
			}
			if !slices.Contains(job(t, f.App, id).SeasonTitles, normalize("Zorza Ciche Dni")) {
				t.Fatal("lost the newly discovered title")
			}
			if single != "" {
				q.Process(t.Context(), id)
				q.Process(t.Context(), single)
				if f.p.resolves.Load() != 0 {
					t.Fatal("overlapping jobs spent transfer")
				}
				return
			}
			if _, err := q.Add(t.Context(), g.ID, false, "tv"); !errors.Is(err, errSeasonOverlap) {
				t.Fatal(err)
			}
			q.Process(t.Context(), id)
			if j := job(t, f.App, id); j.Status != "Completed" || f.p.resolves.Load() != 3 {
				t.Fatal(j, f.p.resolves.Load())
			}
		})
	}
}

func TestTVMazeCompetingOriginalNames(t *testing.T) {
	for _, order := range [][]string{{"100", "200"}, {"200", "100"}} {
		t.Run(order[0]+" first", func(t *testing.T) {
			f := setupMazeNames(t, "Northern Lights", "", "3")
			show := f.c.shows[0]
			show.Title = "Different"
			show.ID = 2
			show.TVDB = 200
			show.TVMaze = 43
			f.c.shows = append(f.c.shows, show)
			m := f.Queue.tvmaze
			m.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				f.calls++
				s := f.public
				if r.URL.Path == "/shows/43" {
					s = strings.NewReplacer("42", "43", "100", "200", "Zorza", "Different").Replace(s)
				}
				return responseFor([]byte(s), 200, nil), nil
			})
			m.sonarr.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				return responseFor([]byte(strings.ReplaceAll(f.dates, `"seriesId":1`, `"seriesId":`+r.URL.Query().Get("seriesId"))), 200, nil), nil
			})
			f.p.rows[0].Filename = "Northern.Lights.S02E02.mkv"
			search := func(tvdb string) []Source {
				t.Helper()
				m.next = time.Time{}
				f.p.rows[0].URL = "https://files.test/" + tvdb
				rows, err := f.Search(t.Context(), url.Values{"t": {"tvsearch"}, "tvdbid": {tvdb}, "season": {"2"}, "ep": {"2"}})
				if err != nil {
					t.Fatal(err)
				}
				return rows
			}
			rows := search(order[0])
			if len(rows) != 1 || rows[0].MazeTitle == nil || rows[0].MazeTitle.Review || f.calls != 1 {
				t.Fatal(rows, f.calls)
			}
			id, err := f.Queue.Add(t.Context(), rows[0].ID, false, "tv")
			if err != nil {
				t.Fatal(err)
			}
			clear(m.cache)
			if other := search(order[1]); len(other) != 0 || f.calls != 2 {
				t.Fatal(other, f.calls)
			}
			if err := f.Store.prune(time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			reopenStore(t, f.App)
			clear(m.cache)
			if first := search(order[0]); len(first) != 0 {
				t.Fatal(first)
			}
			if _, err := f.Queue.Add(t.Context(), rows[0].ID, false, "tv"); !errors.Is(err, errSonarrCheck) {
				t.Fatal(err)
			}
			f.Queue.Process(t.Context(), id)
			if f.p.resolves.Load() != 0 || job(t, f.App, id).Status == "Completed" {
				t.Fatal("spent transfer on a shared title")
			}
		})
	}
}

func TestTVMazeDiscoveryBeforeReservation(t *testing.T) {
	f := setupMaze(t, true)
	g := f.generic(t)
	q := f.Queue
	id, err := q.Add(t.Context(), g.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Mutate(id, func(j *Job) error { j.Status = "Downloading"; return nil }); err != nil {
		t.Fatal(err)
	}
	index, err := q.recheck(t.Context(), id, &g)
	if err != nil {
		t.Fatal(err)
	}
	// Another search finishes after eligibility but before the transfer charge.
	if len(f.results(t, "2")) != 1 {
		t.Fatal("missing title")
	}
	if _, err := q.reserveDownload(t.Context(), id, g.Size, g.Size, nil, &g.Size, index); err == nil || err.Error() != errMazeClaim.Error() {
		t.Fatal(err)
	}
	if job(t, f.App, id).AttemptID != 0 {
		t.Fatal("recorded an attempt for a blocked transfer")
	}
}

func TestTVMazeGenericScopeAndExpiry(t *testing.T) {
	f := setupMaze(t, true)
	if len(f.results(t, "2")) != 1 {
		t.Fatal("missing title")
	}
	for _, name := range []string{"Other.S02E02.mkv", "Zorza.Ciche.Dni.S03E02.mkv"} {
		other, err := f.Store.SaveSource(Source{Filename: name, URL: "https://files.test/" + name, Size: 1})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Queue.Add(t.Context(), other.ID, false, "tv"); err != nil {
			t.Fatal(err)
		}
	}
	generic := f.generic(t)
	if _, err := f.Queue.Add(t.Context(), generic.ID, false, "tv"); !errors.Is(err, errMazeClaim) {
		t.Fatal(err)
	}
	if err := f.Store.prune(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	generic, err := f.Store.SaveSource(generic)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Queue.Add(t.Context(), generic.ID, false, "tv"); err != nil {
		t.Fatal(err)
	}
}
