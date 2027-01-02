package adapter

import (
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestEpisodeTitleResolutionOverlap(t *testing.T) {
	for _, order := range []string{"ZIP first", "pack first", "single first", "late alias"} {
		t.Run(order, func(t *testing.T) {
			f := setupEpisodeTitles(t)
			ctx := t.Context()
			q := f.Queue
			f.Config.ArchiveExtractionEnabled, q.archives = true, true
			f.p.rows = nil
			for _, ep := range []string{"01", "02", "03"} {
				f.p.rows = append(f.p.rows, SearchRow{Filename: "Superstore.S01E" + ep + ".1080p.WEB-DL.mkv",
					URL: "https://other.test/" + ep, Size: int64(len(testData)), Host: "other"})
			}
			native := seasonResults(t, f.App)
			if len(native) != 4 || !native[0].SeasonPack {
				t.Fatal("expected a native pack")
			}
			single := source(t, f.App)
			title := "Superstore"
			if order == "late alias" {
				title = "Department.Store"
			}
			name := title + ".720p.S01E02.Back.to.Work"
			content := zipFixture(t, name+".mkv")
			f.p.rows = archiveRows([]string{name + ".zip"}, [][]byte{content})
			rows, err := f.Search(ctx, url.Values{"t": {"search"}, "q": {title}})
			if err != nil || len(rows) != 1 || len(rows[0].Parts) != 1 {
				t.Fatal(rows, err)
			}
			archive := rows[0]
			add := func(s Source) string {
				t.Helper()
				id, err := q.Add(ctx, s.ID, false, "tv")
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			switch order {
			case "ZIP first":
				id := add(archive)
				q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
					return responseFor(content, 200, nil), nil
				})
				q.Process(ctx, id)
				if j := job(t, f.App, id); j.Status != "Completed" || f.p.resolves.Load() != 1 {
					t.Fatal(j)
				}
				reopenStore(t, f.App)
				if _, err := q.Add(ctx, native[0].ID, false, "tv"); err != errSeasonOverlap {
					t.Error("pack after ZIP", err)
				}
				if _, err := q.Add(ctx, single.ID, false, "tv"); err != errGrabConflict {
					t.Error("native episode after ZIP", err)
				}
				for _, s := range native[1:] {
					if s.Episode != 2 {
						add(s)
					}
				}
			case "late alias":
				first, second := add(archive), add(native[0])
				f.c.shows[0].AlternateTitles = []seriesTitle{{Title: "Department Store", Season: 1}}
				q.Process(ctx, first)
				q.Process(ctx, second)
				if f.p.resolves.Load() != 0 {
					t.Fatal("overlapping jobs spent transfer")
				}
			default:
				first, want := native[0], errSeasonOverlap
				if order == "single first" {
					first, want = single, errGrabConflict
				}
				add(first)
				if _, err := q.Add(ctx, archive.ID, false, "tv"); err != want {
					t.Fatal("overlapping ZIP", err)
				}
			}
		})
	}
}

func TestEpisodeTitleFullOwnerThroughReservation(t *testing.T) {
	for _, mode := range []string{"direct", "server copy", "owner disappeared"} {
		t.Run(mode, func(t *testing.T) {
			f := setupEpisodeTitles(t)
			ctx := t.Context()
			f.c.shows = append(f.c.shows, Series{ID: 2, TVDB: 200, Title: "Superstore 720p", Monitored: true})
			id := addJob(t, f.App)
			f.Queue.Process(ctx, id)
			reopenStore(t, f.App)
			s := genericVideo(t, f.App, "Superstore.720p.S01E02.Real.Show.mkv")
			other, err := f.Queue.Add(ctx, s.ID, false, "tv")
			if err != nil || id == other || job(t, f.App, id).Status != "Completed" {
				t.Fatal("short name shadowed genuine full title", err)
			}
			if mode == "server copy" {
				file := finishedMirror(s.URL, "42")
				file.Name = s.Filename
				f.Queue.serverDownloads = true
				f.Queue.provider = &mirrorAccount{fakeProvider: f.p, server: true, files: []serverFile{file}}
			}
			if mode == "owner disappeared" {
				f.Queue.episodeTitles = nil
				f.Queue.provider = seasonProvider{f.p, func(s Source) (FileQuote, error) {
					f.c.shows = f.c.shows[:1]
					return FileQuote{Hash: "fixture", Charge: &s.Size}, nil
				}}
			}
			f.Queue.Process(ctx, other)
			j := job(t, f.App, other)
			switch mode {
			case "owner disappeared":
				if j.Status == "Completed" || f.p.resolves.Load() != 1 {
					t.Fatal("lost the original claim", j)
				}
			case "server copy":
				if j.Status != "Completed" || j.Server == nil || j.Server.ID != "42" || f.p.resolves.Load() != 1 {
					t.Fatal("did not reuse the existing copy", j)
				}
			default:
				if j.Status != "Completed" || f.p.resolves.Load() != 2 {
					t.Fatal("legitimate download blocked at reservation", j)
				}
			}
		})
	}
}

func TestEpisodeTitleRenumbered(t *testing.T) {
	f := setupEpisodeTitles(t)
	ctx := t.Context()
	id := addJob(t, f.App)
	f.Queue.Process(ctx, id)
	reopenStore(t, f.App)
	if job(t, f.App, id).Status != "Completed" {
		t.Fatal("missing completed episode")
	}
	f.episodes[1].Episode, f.episodes[2].Episode = 3, 2
	f.p.rows[0].Filename = strings.Replace(resolvedName, "E02", "E03", 1)
	f.p.rows[0].URL = "https://other.test/new"
	rows := seasonResults(t, f.App)
	if len(rows) != 1 || rows[0].VerifiedEpisode.ID != 12 || rows[0].Episode != 3 {
		t.Fatal(rows)
	}
	if _, err := f.Queue.Add(ctx, rows[0].ID, false, "tv"); err != errGrabConflict {
		t.Fatal("renumbered episode admitted twice", err)
	}
	f.c.shows[0].TVDB = 200
	other, err := f.Search(ctx, url.Values{"tvdbid": {"200"}, "season": {"1"}})
	if err != nil || len(other) != 1 {
		t.Fatal(other, err)
	}
	if _, err := f.Queue.Add(ctx, other[0].ID, true, "tv"); err != nil {
		t.Fatal("local ID reuse blocked a different TVDB series", err)
	}
}

func TestEpisodeTitleBracketedTags(t *testing.T) {
	for _, tc := range []struct{ word, tags string }{
		{"Final", "[Final].WEB-DL"}, {"Final", "(Final).WEB-DL"}, {"Multi", "[MULTi].NF.WEB-DL"},
		{"Dual", "[Dual].WEB-DL"}, {"Web DL", "[WEB-DL].HEVC"},
	} {
		t.Run(tc.tags, func(t *testing.T) {
			f := setupEpisodeTitles(t)
			f.episodes[0].Title = "Back to Work"
			f.episodes[1].Title = "Back to Work " + tc.word
			for _, ep := range []string{"01", "02"} {
				f.p.rows[0].Filename = "Superstore.1080p.S01E" + ep + ".Back.to.Work." + tc.tags + ".mkv"
				expireResults(f.Config.Accounts)
				if rows := seasonResults(t, f.App); len(rows) != 0 {
					t.Error("ambiguous match", rows[0].Filename)
				}
			}
			f.episodes[1].Title = "Back to Work"
			f.episodes[0].Title = "Strike"
			if rows := seasonResults(t, f.App); len(rows) != 1 {
				t.Error("lost unambiguous title")
			}
		})
	}
}

func TestEpisodeTitleMarkerVariants(t *testing.T) {
	for _, marker := range []string{"S01.E02", "1x02", "S01E02v2", "1x02v2", "S01_E02"} {
		t.Run(marker, func(t *testing.T) {
			f := setupEpisodeTitles(t)
			name := strings.Replace(resolvedName, "S01E02", marker, 1)
			f.p.rows = nil
			for _, candidate := range []string{name, strings.Replace(name, "Back.to.Work", "Strike", 1),
				strings.Replace(name, marker, marker+"-03", 1), strings.Replace(name, marker, marker+".S01E03", 1)} {
				f.p.rows = append(f.p.rows, SearchRow{Filename: candidate, URL: "https://files.test/" + candidate, Size: int64(len(testData))})
			}
			rows, err := f.Search(t.Context(), url.Values{"t": {"tvsearch"}, "tvdbid": {"100"}, "season": {"1"}, "ep": {"2"}, "cat": {"5000,5040"}})
			if err != nil || len(rows) != 1 {
				t.Fatal("expected one TV result", rows, err)
			}
			s := rows[0]
			if s.Filename != name || s.VerifiedEpisode.ID != 12 {
				t.Fatal(s)
			}
			id, err := f.Queue.Add(t.Context(), s.ID, false, "tv")
			if err != nil {
				t.Fatal(err)
			}
			f.Queue.Process(t.Context(), id)
			if job(t, f.App, id).Status != "Completed" || f.p.resolves.Load() != 1 {
				t.Fatal("failed revalidation")
			}
		})
	}
}

func TestEpisodeTitleRevisionRouting(t *testing.T) {
	f := setupEpisodeTitles(t)
	f.c.shows[0].Title = "Fixture Movie (2026)"
	sonarr := f.Queue.episodeTitles
	a, _ := withRadarr(t, f.App)
	a.Queue.episodeTitles = sonarr
	server := httptest.NewServer(a)
	defer server.Close()
	a.Config.PublicURL = server.URL
	const movie = "Fixture.Movie.2026.1080p.WEB-DL.mkv"
	f.p.rows = nil
	for _, name := range []string{movie, "Fixture.Movie.2026.1080p.S01E02v2.Back.to.Work.mkv",
		"Fixture.Movie.2026.1080p.1x02v2.Back.to.Work.mkv", "Fixture.Movie.2026.1080p.S01E02v2.Strike.mkv"} {
		f.p.rows = append(f.p.rows, SearchRow{Filename: name, URL: "https://files.test/" + name, Size: int64(len(testData))})
	}
	search := func(query string) []string {
		t.Helper()
		body := apiRequest(t, server.Client(), server.URL, a.Config.APIKey, "/newznab/api?"+query, nil, "")
		var feed struct {
			Titles []string `xml:"channel>item>title"`
		}
		if err := xml.Unmarshal(body, &feed); err != nil {
			t.Fatal(err)
		}
		return feed.Titles
	}
	if titles := search("t=tvsearch&tvdbid=100&season=1&ep=2&cat=5000,5040"); len(titles) != 2 ||
		!slices.Contains(titles, f.p.rows[1].Filename) || !slices.Contains(titles, f.p.rows[2].Filename) {
		t.Error("TV results", titles)
	}
	if titles := search("t=movie&tmdbid=123&cat=2000"); len(titles) != 1 || titles[0] != movie {
		t.Error("movie results", titles)
	}
	// Older tickets and pending jobs can carry an explicit movie category.
	row := f.p.rows[3]
	old, err := a.Store.SaveSource(Source{Filename: row.Filename, URL: row.URL, Size: row.Size, Category: 2000, MovieID: 42, TMDB: 123})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Queue.Add(t.Context(), old.ID, false, "movies"); err == nil {
		t.Error("accepted a stale movie ticket")
	}
	id, err := a.Store.Add(old, false, "movies")
	if err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
	a.Queue.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Failed" || j.AttemptID != 0 || f.p.resolves.Load() != 0 {
		t.Fatal("old movie job reached submission", j.Status, f.p.resolves.Load())
	}
}

func (f *episodeTitleFixture) useSonarrCatalog(t *testing.T) {
	t.Helper()
	sonarr := f.Queue.episodeTitles
	sonarr.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		var data any
		switch r.URL.Path {
		case "/api/v3/series":
			data = f.c.shows
		case "/api/v3/episode":
			data = f.episodes
		default:
			t.Fatal("unexpected Sonarr request", r.URL.Path)
		}
		b, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		return responseFor(b, 200, nil), nil
	})
	f.Catalog, f.Queue.catalog = sonarr, sonarr
}

func TestEpisodeTitleMixedRenumbering(t *testing.T) {
	for _, order := range []string{"ordinary first", "verified first", "both ordinary"} {
		t.Run(order, func(t *testing.T) {
			f := setupEpisodeTitles(t)
			f.useSonarrCatalog(t)
			ctx := t.Context()
			if order != "verified first" {
				f.p.rows[0].Filename = "Superstore.S01E02.Back.To.Work.mkv"
			}
			id := addJob(t, f.App)
			f.Queue.Process(ctx, id)
			reopenStore(t, f.App)
			if job(t, f.App, id).Status != "Completed" || addJob(t, f.App) != id {
				t.Fatal("identical repeat lost the completed job")
			}
			f.episodes[1].Episode, f.episodes[2].Episode = 3, 2
			f.p.rows[0].URL = "https://other.test/renumbered"
			f.p.rows[0].Filename = "Superstore.S01E03.Back.To.Work.mkv"
			if order == "ordinary first" {
				f.p.rows[0].Filename = strings.Replace(resolvedName, "E02", "E03", 1)
			}
			rows := seasonResults(t, f.App)
			if len(rows) != 1 || rows[0].Episode != 3 {
				t.Fatal(rows)
			}
			if _, err := f.Queue.Add(ctx, rows[0].ID, false, "tv"); err != errGrabConflict {
				t.Fatal("duplicate episode after renumbering", err)
			}
			f.episodes[2].ID = 99
			f.episodes[1].ID = 13
			rows = seasonResults(t, f.App)
			if len(rows) != 1 {
				t.Fatal(rows)
			}
			if _, err := f.Queue.Add(ctx, rows[0].ID, true, "tv"); err != nil {
				t.Fatal("different episode blocked", err)
			}
		})
	}
}

func TestEpisodeTitleOrdinaryIDChangesDuringQuote(t *testing.T) {
	f := setupEpisodeTitles(t)
	f.useSonarrCatalog(t)
	f.p.rows[0].Filename = "Superstore.S01E02.Back.to.Work.mkv"
	id := addJob(t, f.App)
	reopenStore(t, f.App)
	f.Queue.provider = seasonProvider{f.p, func(s Source) (FileQuote, error) {
		f.episodes[1].ID = 90
		return FileQuote{Hash: "fixture", Charge: &s.Size}, nil
	}}
	f.Queue.Process(t.Context(), id)
	if j := job(t, f.App, id); f.episodes[1].ID != 90 || j.AttemptID != 0 || j.Status != "Failed" || f.p.resolves.Load() != 0 {
		t.Fatal(j)
	}
	if _, err := f.Queue.Add(t.Context(), source(t, f.App).ID, true, "tv"); err != errGrabConflict {
		t.Fatal("new episode inherited old job", err)
	}
}

func TestEpisodeTitleLegacyJobRechecksRenumberedClaim(t *testing.T) {
	f := setupEpisodeTitles(t)
	f.useSonarrCatalog(t)
	ctx := t.Context()
	first := addJob(t, f.App)
	f.Queue.Process(ctx, first)
	if job(t, f.App, first).Status != "Completed" {
		t.Fatal("missing verified download")
	}
	// A pre-upgrade job only recorded the season and episode number.
	f.p.rows[0].Filename = "Superstore.S01E03.WEB-DL.mkv"
	f.p.rows[0].URL = "https://other.test/episode"
	rows := seasonResults(t, f.App)
	if len(rows) != 1 {
		t.Fatal(rows)
	}
	legacy, err := f.Store.Add(rows[0], false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	reopenStore(t, f.App)
	f.episodes[1].Episode, f.episodes[2].Episode = 3, 2
	f.Queue.Process(ctx, legacy)
	if j := job(t, f.App, legacy); j.Status != "Failed" || j.AttemptID != 0 || f.p.resolves.Load() != 1 {
		t.Fatal("old job purchased the same episode", j)
	}
}

func TestEpisodeTitleAmbiguousPlainAlias(t *testing.T) {
	for _, mode := range []string{"admission", "quote", "upgrades", "other season", "other episode", "pack"} {
		t.Run(mode, func(t *testing.T) {
			f := setupEpisodeTitles(t)
			ctx := t.Context()
			if mode == "pack" {
				f.p.rows = nil
				for _, ep := range []string{"01", "02", "03"} {
					f.p.rows = append(f.p.rows, SearchRow{Filename: "Superstore.S01E" + ep + ".mkv", URL: "https://files.test/" + ep, Size: int64(len(testData))})
				}
				seasonJob(t, f.App)
			} else {
				id := addJob(t, f.App)
				f.Queue.Process(ctx, id)
				if job(t, f.App, id).Status != "Completed" {
					t.Fatal("missing initial download")
				}
			}
			reopenStore(t, f.App)
			f.Queue.sonarrUpgrades = mode == "upgrades"
			name := "Department.Store.S01E02.Back.To.Work.720p.mkv"
			if mode == "other episode" {
				name = "Department.Store.S01E01.Strike.mkv"
			}
			generic := genericVideo(t, f.App, name)
			learn := func() {
				season := 1
				if mode == "other season" {
					season = 2
				}
				f.c.shows[0].AlternateTitles = []seriesTitle{{Title: "Department Store", Season: season}}
				f.c.shows = append(f.c.shows, Series{ID: 3, TVDB: 300, Title: "Department Store"})
			}
			if mode == "admission" || mode == "pack" {
				learn()
				want := errGrabConflict
				if mode == "pack" {
					want = errSeasonOverlap
				}
				if _, err := f.Queue.Add(ctx, generic.ID, false, "tv"); err != want {
					t.Fatal("ambiguous alias admitted", err)
				}
				return
			}
			next, err := f.Queue.Add(ctx, generic.ID, false, "tv")
			if err != nil {
				t.Fatal(err)
			}
			f.Queue.provider = seasonProvider{f.p, func(s Source) (FileQuote, error) {
				learn()
				return FileQuote{Hash: "fixture", Charge: &s.Size}, nil
			}}
			f.Queue.Process(ctx, next)
			j := job(t, f.App, next)
			if mode == "other season" || mode == "other episode" {
				if j.Status != "Completed" || f.p.resolves.Load() != 2 {
					t.Fatal("unrelated episode blocked", j)
				}
			} else if len(f.c.shows) != 2 || j.Status != "Failed" || j.AttemptID != 0 || f.p.resolves.Load() != 1 {
				t.Fatal("missed overlap during quote", j)
			}
		})
	}
}

func genericVideo(t *testing.T, a *App, name string) Source {
	t.Helper()
	s, err := a.Store.SaveSource(Source{Filename: name, URL: "https://mirror.test/file", Size: int64(len(testData))})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEpisodeTitleNewAliasAfterCompletion(t *testing.T) {
	f := setupEpisodeTitles(t)
	ctx := t.Context()
	id := addJob(t, f.App)
	f.Queue.Process(ctx, id)
	reopenStore(t, f.App)
	if job(t, f.App, id).Status != "Completed" {
		t.Fatal("expected a completed job awaiting import")
	}
	f.c.shows[0].ID = 42
	f.c.shows[0].AlternateTitles = []seriesTitle{{Title: "Department Store", Season: 1}}
	s := genericVideo(t, f.App, "Department.Store.720p.S01E02.Back.to.Work.mkv")
	if _, err := f.Queue.Add(ctx, s.ID, false, "tv"); err == nil {
		t.Fatal("new alias allowed a duplicate")
	}
	f.Queue.episodeTitles = nil
	if _, err := f.Queue.Add(ctx, s.ID, false, "tv"); err != errGrabConflict {
		t.Fatal("lost the original TVDB claim after disabling matching", err)
	}
	f.c.shows = append(f.c.shows, Series{ID: 3, TVDB: 300, Title: "Department Store"})
	if _, err := f.Queue.Add(ctx, s.ID, false, "tv"); err != errGrabConflict {
		t.Fatal("ambiguous alias lost the existing claim", err)
	}
	f.c.shows = append(f.c.shows, Series{ID: 2, TVDB: 200, Title: "Department Store 720p"})
	if _, err := f.Queue.Add(ctx, s.ID, true, "tv"); err != nil {
		t.Fatal("blocked a distinct series with a genuine resolution name", err)
	}
}

func TestEpisodeTitleGenericMazeClaim(t *testing.T) {
	f := setupMaze(t, true)
	ctx := t.Context()
	f.Queue.episodeTitles = f.Queue.tvmaze.sonarr
	s := genericVideo(t, f.App, "Zorza.Ciche.Dni.1080p.S02E02.Wrong.Title.mkv")
	id, err := f.Queue.Add(ctx, s.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	rows := f.results(t, "2")
	if len(rows) != 1 || rows[0].MazeTitle == nil || !rows[0].MazeTitle.Review {
		t.Fatal("expected a newly learned title requiring review")
	}
	reopenStore(t, f.App)
	if err := f.Store.prune(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.Queue.Process(ctx, id)
	if f.p.resolves.Load() != 0 || job(t, f.App, id).Status == "Completed" {
		t.Fatal("queued generic ticket bypassed approval")
	}
	if _, err := f.Queue.Add(ctx, s.ID, false, "tv"); err != errMazeClaim {
		t.Fatal("known alias was not blocked at admission", err)
	}
	for _, name := range []string{"Zorza.Ciche.Dni.1080p.S01E02.Title.mkv", "Other.1080p.S02E02.Title.mkv"} {
		if _, err := f.Queue.Add(ctx, genericVideo(t, f.App, name).ID, true, "tv"); err != nil {
			t.Fatal(name, err)
		}
	}
}

func TestEpisodeTitleMazeClaimAtReservation(t *testing.T) {
	f := setupMaze(t, true)
	ctx := t.Context()
	s := genericVideo(t, f.App, "Zorza.Ciche.Dni.1080p.S02E02.Title.mkv")
	id, err := f.Queue.Add(ctx, s.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Store.Mutate(id, func(j *Job) error { j.Status = "Downloading"; return nil }); err != nil {
		t.Fatal(err)
	}
	index, err := f.Queue.recheck(ctx, id, &s)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.results(t, "2")) != 1 {
		t.Fatal("expected alias discovery between recheck and reservation")
	}
	if _, err := f.Queue.reserveDownload(ctx, id, s.Size, s.Size, nil, &s.Size, index); err == nil || err.Error() != errMazeClaim.Error() {
		t.Fatal(err)
	}
	if job(t, f.App, id).AttemptID != 0 {
		t.Fatal("reserved transfer for a protected alias")
	}
}

func TestEpisodeTitleGenericOwner(t *testing.T) {
	for _, reason := range []string{"other season", "ambiguous"} {
		t.Run(reason, func(t *testing.T) {
			f := setupEpisodeTitles(t)
			ctx := t.Context()
			s := genericVideo(t, f.App, "Superstore.1080p.S01E02.Strike.mkv")
			const full = "Superstore 1080p"
			f.c.shows = append(f.c.shows, Series{ID: 2, TVDB: 200, Title: full})
			id, err := f.Queue.Add(ctx, s.ID, false, "tv")
			if err != nil {
				t.Fatal("genuine full title rejected", err)
			}
			f.Queue.provider = seasonProvider{f.p, func(s Source) (FileQuote, error) {
				if reason == "other season" {
					f.c.shows[1].Title = "Other"
					f.c.shows[1].AlternateTitles = []seriesTitle{{Title: full, Season: 2}}
				} else {
					f.c.shows = append(f.c.shows, Series{ID: 3, TVDB: 300, Title: full})
				}
				return FileQuote{Hash: "fixture", Charge: &s.Size}, nil
			}}
			f.Queue.Process(ctx, id)
			if f.p.resolves.Load() != 0 || job(t, f.App, id).Status == "Completed" {
				t.Error("purchased without a unique owner for season 1")
			}
			if _, err := f.Queue.Add(ctx, s.ID, false, "tv"); err != errSonarrCheck {
				t.Error("generic ticket accepted at admission", err)
			}
		})
	}
}

func TestEpisodeTitleMetadataOnly(t *testing.T) {
	f := setupEpisodeTitles(t)
	f.episodes[1].Title = "Final"
	f.p.rows = nil
	for _, tail := range []string{".Final.WEB-DL", " - FINAL MULTi NF WEB-DL DDP5.1 H.264-GROUP", "...Final.WEB-DL", ".[Final].WEB-DL", " (FINAL) [WEB-DL]"} {
		name := "Superstore.1080p.S01E02" + tail + ".mkv"
		f.p.rows = append(f.p.rows, SearchRow{Filename: name, URL: "https://files.test/" + url.PathEscape(name), Size: 123})
	}
	if rows := seasonResults(t, f.App); len(rows) != 0 {
		t.Fatal("release metadata accepted as a title", rows)
	}
}

func TestEpisodeTitleJobIdentity(t *testing.T) {
	for _, state := range []string{"pending", "completed", "recovery"} {
		t.Run(state, func(t *testing.T) {
			f := setupEpisodeTitles(t)
			ctx := t.Context()
			f.Queue.failureRecovery = state == "recovery"
			id := addJob(t, f.App)
			if state == "completed" {
				f.Queue.Process(ctx, id)
				if job(t, f.App, id).Status != "Completed" {
					t.Fatal("expected a completed download")
				}
			}
			reopenStore(t, f.App)
			if again := addJob(t, f.App); again != id {
				t.Fatal("identical grab lost its job")
			}
			for _, changed := range []episodeMatch{{99, "Back to Work"}, {12, "Back to Work Multi"}} {
				f.episodes[1].ID, f.episodes[1].Title = changed.ID, changed.Title
				expireResults(f.Config.Accounts)
				s := source(t, f.App)
				if _, err := f.Queue.Add(ctx, s.ID, false, "tv"); err != errGrabConflict {
					t.Error("inherited a job with different episode evidence", changed, err)
				}
			}
		})
	}
}

func TestEpisodeTitleCacheRefresh(t *testing.T) {
	f := setupEpisodeTitles(t)
	f.episodes[1].Monitored = false
	if rows := seasonResults(t, f.App); len(rows) != 0 {
		t.Fatal(rows)
	}
	f.episodes[1].Monitored = true
	rows := seasonResults(t, f.App)
	if len(rows) != 1 {
		t.Fatal("newly monitored episode missing from warm cache")
	}
	old := rows[0]
	f.episodes[1].Title = "Strike"
	if rows := seasonResults(t, f.App); len(rows) != 0 {
		t.Fatal("cached title survived correction")
	}
	f.episodes[1].ID, f.episodes[1].Title = 99, "Back to Work Multi"
	rows = seasonResults(t, f.App)
	if len(rows) != 1 || rows[0].ID == old.ID || rows[0].VerifiedEpisode.ID != 99 || f.p.searches.Load() != 1 {
		t.Fatal("expected freshly bound ticket from the same provider search", rows)
	}
	if _, err := f.Queue.Add(t.Context(), old.ID, false, "tv"); err == nil {
		t.Fatal("old ticket inherited new evidence")
	}
	if _, err := f.Queue.Add(t.Context(), rows[0].ID, false, "tv"); err != nil {
		t.Fatal(err)
	}
}

func TestEpisodeTitleCacheDuringOutage(t *testing.T) {
	f := setupEpisodeTitles(t)
	f.p.rows = append(f.p.rows, SearchRow{Filename: "Superstore.S01E01.mkv", Size: 123, URL: "https://files.test/native"})
	for _, status := range []int{200, 503, 200} {
		f.status = status
		rows := seasonResults(t, f.App)
		if status == 503 && (len(rows) != 1 || rows[0].Episode != 1) || status == 200 && len(rows) != 2 {
			t.Fatal(status, rows)
		}
	}
	if n := f.p.searches.Load(); n != 1 {
		t.Fatal("Sonarr outage repeated a provider query", n)
	}
}

func TestEpisodeTitleArchiveScope(t *testing.T) {
	for _, mode := range []string{"enabled", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			f := setupEpisodeTitles(t)
			if mode == "disabled" {
				f.Queue.episodeTitles = nil
			}
			f.Config.ArchiveExtractionEnabled, f.Queue.archives = true, true
			f.p.rows = append(f.p.rows,
				SearchRow{Filename: "Superstore.1080p.S01E01.Strike.zip", Size: 100, URL: "https://a.test/1"},
				SearchRow{Filename: "Superstore.1080p.S01E03.Wedding.part1.rar", Size: 100, URL: "https://a.test/2"},
				SearchRow{Filename: "Superstore.1080p.S01E03.Wedding.part2.rar", Size: 50, URL: "https://a.test/3"})
			rows, err := f.Search(t.Context(), url.Values{"t": {"search"}, "q": {"Superstore"}})
			if err != nil || len(rows) != 3 {
				t.Fatal(rows, err)
			}
			for _, s := range rows {
				_, err := f.Queue.Add(t.Context(), s.ID, true, "tv")
				if mode == "enabled" && len(s.Parts) == 0 {
					if err != errSonarrCheck {
						t.Error("unverified direct video", err)
					}
				} else if err != nil {
					t.Error(s.Filename, err)
				}
			}
		})
	}
}
