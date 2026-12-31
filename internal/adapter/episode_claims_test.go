package adapter

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEpisodeClaimAcrossMirrors(t *testing.T) {
	for _, tc := range []string{"TVmaze outage", "native name", "managed first", "other episode", "removed"} {
		t.Run(tc, func(t *testing.T) {
			f := setupMaze(t, false)
			q := f.Queue
			q.sonarrUpgrades = tc != "native name" && tc != "managed first"
			f.status = http.StatusServiceUnavailable
			if rows := f.results(t, "2"); len(rows) != 0 {
				t.Fatal(rows)
			}
			alias := f.generic(t)
			generic := alias
			if !q.sonarrUpgrades {
				generic.Filename = strings.Replace(alias.Filename, "Zorza.Ciche.Dni.", "Zorza.", 1)
				var err error
				generic, err = f.Store.SaveSource(generic)
				if err != nil {
					t.Fatal(err)
				}
			}
			add := func(src Source) string {
				t.Helper()
				id, err := q.Add(t.Context(), src.ID, false, "tv")
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			var id string
			if tc != "managed first" {
				id = add(generic)
				q.Process(t.Context(), id)
				if job(t, f.App, id).Status != "Completed" || f.p.resolves.Load() != 1 {
					t.Fatal(job(t, f.App, id))
				}
				if tc == "removed" {
					if err := q.Action(id, "delete", true); err != nil {
						t.Fatal(err)
					}
				}
			}
			reopenStore(t, f.App)
			f.status = http.StatusOK
			clear(q.tvmaze.cache)
			q.tvmaze.next = time.Time{}
			for i := range f.p.rows {
				f.p.rows[i].URL += "mirror"
				f.p.rows[i].Host = "mirror"
			}
			ep := "2"
			if tc == "other episode" {
				ep = "1"
			}
			managed := f.results(t, ep)[0]
			if managed.MazeTitle == nil || managed.MazeTitle.Review || managed.sharesFile(generic) {
				t.Fatal(managed)
			}
			if tc == "other episode" || tc == "removed" {
				next := add(managed)
				q.Process(t.Context(), next)
				if next == id || job(t, f.App, next).Status != "Completed" || f.p.resolves.Load() != 2 {
					t.Fatal(job(t, f.App, next))
				}
				return
			}
			next := managed
			if tc == "managed first" {
				id = add(managed)
				q.Process(t.Context(), id)
				reopenStore(t, f.App)
				next = generic
			}
			if dup, err := q.Add(t.Context(), next.ID, false, "tv"); dup != "" || !errors.Is(err, errGrabConflict) {
				t.Fatal("overlap admitted", dup, err)
			}
			if f.p.resolves.Load() != 1 || job(t, f.App, id).Status != "Completed" {
				t.Fatal(job(t, f.App, id))
			}
		})
	}
}

func TestEpisodeClaimReaddedSeries(t *testing.T) {
	for _, tc := range []string{"TVDB", "old local key", "missing TVDB", "different show"} {
		t.Run(tc, func(t *testing.T) {
			a, p, c := fixture(t)
			first := source(t, a)
			if tc == "missing TVDB" {
				first.TVDB = 0
				var err error
				first, err = a.Store.SaveSource(first)
				if err != nil {
					t.Fatal(err)
				}
			}
			id, err := a.Queue.Add(t.Context(), first.ID, false, "tv")
			if err != nil {
				t.Fatal(err)
			}
			a.Queue.Process(t.Context(), id)
			if job(t, a, id).Status != "Completed" {
				t.Fatal(job(t, a, id))
			}
			if tc == "old local key" || tc == "different show" {
				if _, err := a.Store.db.Exec("DROP TABLE tvmaze_titles; PRAGMA user_version=8"); err != nil {
					t.Fatal(err)
				}
				if err := a.Store.Mutate(id, func(j *Job) error { j.EpisodeKey = "1:1:2"; j.SeasonTitles = nil; return nil }); err != nil {
					t.Fatal(err)
				}
			}
			reopenStore(t, a)
			var version int
			if err := a.Store.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 10 {
				t.Fatal(version, err)
			}
			p.rows[0].URL += "other"
			if tc == "different show" {
				c.shows[0].TVDB = 200
				c.shows[0].Title = "Another Show"
				p.rows[0].Filename = "Another.Show.S01E02.1080p.mkv"
				rows, err := a.Search(t.Context(), url.Values{"tvdbid": {"200"}, "season": {"1"}, "ep": {"2"}})
				if err != nil || len(rows) != 1 {
					t.Fatal(rows, err)
				}
				next, err := a.Queue.Add(t.Context(), rows[0].ID, false, "tv")
				if err != nil || next == id {
					t.Fatal(next, err)
				}
				a.Queue.Process(t.Context(), next)
				if p.resolves.Load() != 2 || job(t, a, next).Status != "Completed" {
					t.Fatal(job(t, a, next))
				}
				return
			}
			c.shows[0].ID = 2
			next := source(t, a)
			if tc != "missing TVDB" {
				pending, err := a.Store.Pending()
				if err != nil || !pending.covers(next) {
					t.Fatal("RSS missed existing episode", err)
				}
			}
			if dup, err := a.Queue.Add(t.Context(), next.ID, false, "tv"); dup != "" || !errors.Is(err, errGrabConflict) {
				t.Fatal(dup, err)
			}
			if p.resolves.Load() != 1 {
				t.Fatal("paid twice")
			}
		})
	}
}

func TestEpisodeClaimConcurrentAdmission(t *testing.T) {
	a, _, _ := fixture(t)
	first := source(t, a)
	other := first
	other.SeriesID++
	other.URL += "mirror"
	other, err := a.Store.SaveSource(other)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, src := range []Source{first, other} {
		wg.Go(func() { _, err := a.Store.Add(src, false, "tv"); results <- err })
	}
	wg.Wait()
	one, two := <-results, <-results
	if one != nil {
		one, two = two, one
	}
	if one != nil || !errors.Is(two, errGrabConflict) {
		t.Fatal(one, two)
	}
}

func TestEpisodeClaimLateDiscovery(t *testing.T) {
	f := setupMaze(t, false)
	q := f.Queue
	generic := f.generic(t)
	single, err := q.Add(t.Context(), generic.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	for i := range f.p.rows {
		f.p.rows[i].Filename = strings.Replace(f.p.rows[i].Filename, "Zorza.Ciche.Dni.", "Zorza.", 1)
		f.p.rows[i].URL += "native"
	}
	f.status = 503
	src := f.results(t, "2")[0]
	id, err := q.Add(t.Context(), src.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Mutate(id, func(j *Job) error { j.Status = "Downloading"; return nil }); err != nil {
		t.Fatal(err)
	}
	index, err := q.recheck(t.Context(), id, &src)
	if err != nil {
		t.Fatal(err)
	}
	// An unrelated search for the season learns an alias after the last check.
	f.status = 200
	clear(q.tvmaze.cache)
	q.tvmaze.next = time.Time{}
	f.results(t, "1")
	if _, err := q.reserveDownload(t.Context(), id, src.Size, src.Size, nil, &src.Size, index); err == nil || err.Error() != errGrabConflict.Error() {
		t.Fatal(err)
	}
	if job(t, f.App, id).AttemptID != 0 {
		t.Fatal("reserved transfer despite overlap")
	}
	q.Process(t.Context(), single)
	if f.p.resolves.Load() != 0 {
		t.Fatal("spent on a conflicting episode")
	}
}

func TestTVMazeReaddedSeriesMirror(t *testing.T) {
	f := setupMaze(t, false)
	src := f.results(t, "2")[0]
	id, err := f.Queue.Add(t.Context(), src.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	f.Queue.Process(t.Context(), id)
	reopenStore(t, f.App)
	f.c.shows[0].ID = 2
	f.Queue.tvmaze.sonarr.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		return responseFor([]byte(strings.ReplaceAll(f.dates, `"seriesId":1`, `"seriesId":2`)), 200, nil), nil
	})
	for i := range f.p.rows {
		f.p.rows[i].URL += "mirror"
	}
	next := f.results(t, "2")[0]
	if _, err := f.Queue.Add(t.Context(), next.ID, false, "tv"); !errors.Is(err, errGrabConflict) {
		t.Fatal(err)
	}
	if f.p.resolves.Load() != 1 {
		t.Fatal("wrong number of purchases")
	}
}

func TestEpisodeClaimLateNativeAlias(t *testing.T) {
	a, p, c := fixture(t)
	managed := addJob(t, a)
	generic, err := a.Store.SaveSource(Source{Filename: "New.Alias.1x02.mkv", URL: "https://other.test/alias", Size: int64(len(testData))})
	if err != nil {
		t.Fatal(err)
	}
	id, err := a.Queue.Add(t.Context(), generic.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	c.shows[0].AlternateTitles = []seriesTitle{{Title: "New Alias", Season: 1}}
	a.Queue.Process(t.Context(), id)
	a.Queue.Process(t.Context(), managed)
	if p.resolves.Load() != 0 {
		t.Fatal("bought an overlapping episode")
	}
	if err := a.Queue.Action(id, "delete", true); err != nil {
		t.Fatal(err)
	}
	if err := a.Queue.Action(managed, "retry", false); err != nil {
		t.Fatal(err)
	}
	a.Queue.Process(t.Context(), managed)
	if p.resolves.Load() != 1 || job(t, a, managed).Status != "Completed" {
		t.Fatal(job(t, a, managed))
	}
}

func TestMissingSourceBlocksAdmissionUntilJobRemoved(t *testing.T) {
	a, _, _ := fixture(t)
	id := addJob(t, a)
	first := job(t, a, id)
	next, err := a.Store.SaveSource(Source{Filename: "another.zip", Size: 1024, URL: "https://files.example.test/other"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.db.Exec("DELETE FROM sources WHERE id=?", first.SourceID); err != nil {
		t.Fatal(err)
	}
	if got, err := a.Store.Add(next, false, "other"); err == nil || got != "" {
		t.Fatal("admitted a job without being able to check for overlap")
	}
	if err := a.Queue.Action(id, "delete", false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.Add(next, false, "other"); err != nil {
		t.Fatal(err)
	}
}
