package adapter

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const mazeResponse = `{"id":42,"name":"Zorza","language":"Polish","externals":{"thetvdb":100},
"_embedded":{"seasons":[{"number":2,"name":"Zorza Ciche Dni","episodeOrder":3,"premiereDate":"2024-01-01","endDate":"2024-01-03"}],
"episodes":[{"season":2,"number":2,"airdate":"2024-01-02"},{"season":2,"number":1,"airdate":"2024-01-01"},{"season":2,"number":3,"airdate":"2024-01-03"}]}}`

const sonarrDates = `[
{"seriesId":1,"seasonNumber":2,"episodeNumber":1,"airDate":"2024-01-01","airDateUtc":"2023-12-31T23:00:00Z"},
{"seriesId":1,"seasonNumber":2,"episodeNumber":2,"airDate":"2024-01-02"},
{"seriesId":1,"seasonNumber":2,"episodeNumber":3,"airDate":"2024-01-03"}]`

type mazeFixture struct {
	*App
	p             *fakeProvider
	c             *fakeCatalog
	public, dates string
	status, calls int
}

func setupMaze(t *testing.T, inferred bool) *mazeFixture {
	t.Helper()
	a, p, c := seasonFixture(t)
	f := &mazeFixture{a, p, c, mazeResponse, sonarrDates, 200, 0}
	show := &c.shows[0]
	show.Title, show.TVMaze = "Zorza", 42
	show.Seasons[0].Number = 2
	if inferred {
		show.Title = "Zorza. Nad rzeką"
		f.public = strings.Replace(mazeResponse, `"name":"Zorza"`, `"name":"Zorza. Nad rzeką"`, 1)
		f.public = strings.Replace(f.public, "Zorza Ciche Dni", "Ciche Dni", 1)
	}
	c.seasonMissing = func(id, season, n int) bool { return id == 1 && season == 2 && n == 3 && !c.exists.Load() }
	for i := range p.rows {
		p.rows[i].Filename = strings.Replace(p.rows[i].Filename, "Przykladowy.Serial.PL.S01", "Zorza.Ciche.Dni.S02", 1)
	}
	cfg := a.Config
	cfg.SonarrURL, cfg.SonarrKey = "https://sonarr.test", "sonarr-fixture"
	cfg.TVMazeSeasonTitles = true
	cfg.Limits.Reserve = 50 * gib
	f.App = newTestApp(cfg, a.Store, p, c, a.Queue)
	m := f.Queue.tvmaze
	m.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		f.calls++
		if r.Method != "GET" || r.URL.Scheme != "https" || r.URL.Host != "api.tvmaze.com" || r.URL.Path != "/shows/42" ||
			r.URL.RawQuery != "embed%5B%5D=seasons&embed%5B%5D=episodes&embed%5B%5D=akas" || r.Header.Get("X-Api-Key") != "" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected TVmaze request")
		}
		return responseFor([]byte(f.public), f.status, nil), nil
	})
	m.sonarr.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://sonarr.test/api/v3/episode?seriesId=1&seasonNumber=2" || r.Header.Get("X-Api-Key") != cfg.SonarrKey {
			t.Error("wrong Sonarr request")
		}
		return responseFor([]byte(f.dates), 200, nil), nil
	})
	return f
}

func (f *mazeFixture) results(t *testing.T, ep string) []Source {
	t.Helper()
	p := url.Values{"t": {"tvsearch"}, "tvdbid": {"100"}, "season": {"2"}}
	if ep != "" {
		p.Set("ep", ep)
	}
	rows, err := f.Search(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestTVMazeConfig(t *testing.T) {
	for _, key := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY"} {
		t.Setenv(key, strings.Repeat("fixture-", 8))
	}
	const flag = "TVMAZE_SEASON_TITLES_ENABLED"
	t.Setenv(flag, "")
	if cfg, err := LoadConfig(); err != nil || cfg.TVMazeSeasonTitles {
		t.Fatal("default", err)
	}
	t.Setenv(flag, "true")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "Sonarr") {
		t.Fatal(err)
	}
	t.Setenv("SONARR_URL", "http://sonarr.test")
	t.Setenv("SONARR_API_KEY", "fixture")
	if cfg, err := LoadConfig(); err != nil || !cfg.TVMazeSeasonTitles {
		t.Fatal("search only", err)
	}
	t.Setenv("DOWNLOADS_ENABLED", "true")
	t.Setenv("DAILY_TRANSFER_BYTES", "4096")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), flag) {
		t.Fatal("no quote guard", err)
	}
	t.Setenv("MIN_TRANSFER_REMAINING_GIB", "50")
	if _, err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
}

func TestTVMazeSearchScope(t *testing.T) {
	f := setupMaze(t, false)
	p := &titleProvider{fakeProvider: f.p, results: map[string][]string{
		"Zorza Ciche Dni S02E02": {"Zorza.Ciche.Dni.S02E02.mkv", "Ciche.Dni.S02E02.mkv", "Zorza.Ciche.Dni.S01E02.mkv", "Zorza.Ciche.Dni.More.S02E02.mkv", "Zorza.Ciche.Dni.S02E01E02.mkv"},
	}}
	f.Config.Accounts = testRegistry(p)
	show := &f.c.shows[0]
	show.AlternateTitles = []seriesTitle{{Title: "North"}, {Title: "Glow"}, {Title: "Aurora"}, {Title: "Polar"}}
	for _, s := range []string{"", "0", "3"} {
		if rows, err := f.Search(t.Context(), url.Values{"tvdbid": {"100"}, "season": {s}}); err != nil || len(rows) != 0 {
			t.Fatal(rows, err)
		}
	}
	if f.calls != 0 {
		t.Fatal("unscoped lookup")
	}
	p.queries = nil
	rows := f.results(t, "2")
	if len(rows) != 1 || rows[0].MazeTitle == nil || rows[0].MazeTitle.Review || len(p.queries) != 4 || p.queries[1] != "Zorza Ciche Dni S02E02" {
		t.Fatal(rows, p.queries)
	}
	index := indexTV(f.c.shows, nil)
	if rows, err := f.searchEpisodes(t.Context(), index, nil, *show, episodeQuery{season: 2, episode: 2}); err != nil || len(rows) != 0 || len(index[normalize("Zorza Ciche Dni")]) != 0 {
		t.Fatal("RSS leak", rows, err)
	}
	f.Queue.tvmaze = nil
	if len(f.results(t, "2")) != 0 || f.calls != 1 {
		t.Fatal("disabled search inherited alias")
	}
	if _, err := f.Queue.Add(t.Context(), rows[0].ID, false, "tv"); err == nil {
		t.Fatal("disabled ticket accepted")
	}
}

func TestTVMazeStrictMatching(t *testing.T) {
	for _, tc := range []struct{ name, from, to string }{
		{"wrong ID", `"id":42`, `"id":43`},
		{"TVDB", `"thetvdb":100`, `"thetvdb":101`},
		{"parent", `"name":"Zorza"`, `"name":"Other"`},
		{"season", `"number":2`, `"number":3`},
		{"duplicate season", `"seasons":[`, `"seasons":[{"number":2},`},
		{"count", `"episodeOrder":3`, `"episodeOrder":4`},
		{"duplicate episode", `"number":2,"airdate"`, `"number":1,"airdate"`},
		{"premiere", "2024-01-01", "2023-01-01"},
		{"middle date", "2024-01-02", "2024-01-01"},
		{"bare", "Zorza Ciche Dni", "Ciche Dni"},
		{"substring", "Zorza Ciche Dni", "ZorzaX Ciche Dni"},
		{"label", "Ciche Dni", "Sezon 2"},
		{"episode token", "Ciche Dni", "Ciche S02E01"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupMaze(t, false)
			f.public = strings.Replace(f.public, tc.from, tc.to, 1)
			f.p.rows = append(f.p.rows, SearchRow{Filename: "Zorza.S02E01.mkv", Size: 1, URL: "https://files.test/native"})
			rows := f.results(t, "")
			if len(rows) != 1 || rows[0].MazeTitle != nil || f.p.searches.Load() != 1 {
				t.Fatal("expected only native search", rows, f.p.searches.Load())
			}
		})
	}
}

func TestTVMazeInferredApproval(t *testing.T) {
	f := setupMaze(t, true)
	rows := f.results(t, "")
	if len(rows) != 4 || !rows[0].SeasonPack {
		t.Fatal(rows)
	}
	for _, s := range rows {
		if s.MazeTitle == nil || !s.MazeTitle.Review || s.MazeTitle.Name != "Zorza Ciche Dni" {
			t.Fatal(s)
		}
	}
	q := f.Queue
	id, err := q.Add(t.Context(), rows[0].ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	reopenStore(t, f.App)
	clear(q.tvmaze.cache)
	q.tvmaze.next = time.Time{}
	if dup, err := q.Add(t.Context(), rows[0].ID, false, "tv"); err != nil || dup != id {
		t.Fatal(dup, err)
	}
	if _, err := q.Add(t.Context(), rows[1].ID, false, "tv"); !errors.Is(err, errSeasonOverlap) {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	j := job(t, f.App, id)
	if j.Status != "Paused" || j.RetryAt != 0 || f.p.resolves.Load() != 0 {
		t.Fatal(j)
	}
	out, err := f.Sab(t.Context(), url.Values{"mode": {"queue"}}, nil)
	b, _ := json.Marshal(out)
	if err != nil || !strings.Contains(string(b), "Review the TVmaze title") {
		t.Fatal(string(b), err)
	}
	f.Config.DownloadKey = "download-only"
	for _, test := range []struct {
		key, query string
		want       int
	}{
		{f.Config.DownloadKey, "mode=queue&name=resume", 403},
		{f.Config.DownloadKey, "mode=history&name=resume", 403},
		{f.Config.APIKey, "mode=queue&name=resume", 200},
	} {
		if err := q.Action(id, "retry", false); err == nil {
			t.Fatal("retry approved inferred title")
		}
		req := httptest.NewRequest("GET", "/api?"+test.query+"&value="+id, nil)
		req.Header.Set("X-Api-Key", test.key)
		w := httptest.NewRecorder()
		f.ServeHTTP(w, req)
		if w.Code != test.want {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if q.Process(t.Context(), id) {
		t.Fatal("resume approved title")
	}
	if err := q.action(id, "approve", false, "1"); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if j := job(t, f.App, id); j.Status != "Completed" || f.p.resolves.Load() != 3 || f.calls != 2 {
		t.Fatal(j, f.calls, f.p.resolves.Load())
	}
}

func TestTVMazeBeforeSpending(t *testing.T) {
	for _, reason := range []string{"reserve", "no guard", "collision", "changed dates", "duplicate episode", "unmonitored", "disabled", "TVDB", "changed after quote", "expired", "429", "already imported"} {
		t.Run(reason, func(t *testing.T) {
			f := setupMaze(t, false)
			q := f.Queue
			rows := f.results(t, "2")
			if len(rows) != 1 {
				t.Fatal(rows)
			}
			id, err := q.Add(t.Context(), rows[0].ID, false, "tv")
			if err != nil || job(t, f.App, id).Status != "Queued" {
				t.Fatal(err)
			}
			switch reason {
			case "reserve":
				q.limits.Reserve = 100 * gib
			case "no guard":
				q.limits = TransferLimits{}
			case "collision":
				f.c.shows = append(f.c.shows, Series{ID: 5, Title: "Zorza Ciche Dni"})
			case "changed dates":
				f.dates = strings.Replace(f.dates, "2024-01-02", "2024-01-03", 1)
			case "duplicate episode":
				f.dates = strings.Replace(f.dates, `"episodeNumber":3`, `"episodeNumber":2`, 1)
			case "unmonitored":
				f.c.shows[0].Seasons[0].Monitored = false
			case "disabled":
				q.tvmaze = nil
			case "TVDB":
				f.c.shows[0].TVDB++
			case "changed after quote":
				q.provider = seasonProvider{f.p, func(s Source) (FileQuote, error) {
					f.dates = "[]"
					return FileQuote{Hash: "test", Charge: &s.Size}, nil
				}}
			case "expired", "429":
				q.tvmaze.cache[42] = mazeEntry{}
				q.tvmaze.next = time.Time{}
				if reason == "429" {
					f.status = 429
				} else {
					f.public = strings.Replace(f.public, "Ciche Dni", "Cold Days", 1)
				}
			case "already imported":
				f.c.exists.Store(true)
			}
			q.Process(t.Context(), id)
			if j := job(t, f.App, id); !slices.Contains([]string{"Paused", "Failed"}, j.Status) || f.p.resolves.Load() != 0 {
				t.Fatal(j, f.p.resolves.Load())
			}
		})
	}
}

func TestTVMazeAliasCannotUpgrade(t *testing.T) {
	f := setupMaze(t, false)
	shows := f.c.shows
	search := func(target upgradeTarget) []Source {
		rows, err := f.searchEpisodes(t.Context(), indexTV(shows, nil), shows, shows[0], episodeQuery{season: 2, episode: 2, targets: upgradeTargets{{2, 2}: target}})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if len(search(upgradeTarget{FileID: 7})) != 0 || len(search(upgradeTarget{})) != 1 || len(search(upgradeTarget{FileID: 7})) != 0 {
		t.Fatal("cached results ignored current eligibility")
	}
}

func TestTVMazePackKeepsOriginalClaim(t *testing.T) {
	f := setupMaze(t, false)
	for i := range f.p.rows {
		f.p.rows[i].Filename = strings.Replace(f.p.rows[i].Filename, "Zorza.Ciche.Dni.", "Zorza.", 1)
	}
	q := f.Queue
	m := q.tvmaze
	q.tvmaze = nil
	old := f.results(t, "")[0]
	id, err := q.Add(t.Context(), old.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	q.tvmaze = m
	fresh := f.results(t, "")[0]
	if !fresh.SeasonPack || old.ID == fresh.ID || fresh.MazeTitle != nil {
		t.Fatal("expected same native release with an extra known title", fresh)
	}
	if next, err := q.Add(t.Context(), fresh.ID, false, "tv"); err != nil || next != id {
		t.Fatal(next, err)
	}
	generic, err := f.Store.SaveSource(Source{Filename: "Zorza.Ciche.Dni.S02E02.mkv", Size: 1, URL: "https://files.test/other"})
	if err != nil {
		t.Fatal(err)
	}
	q.tvmaze = nil
	if _, err := q.Add(t.Context(), generic.ID, false, "tv"); !errors.Is(err, errSeasonOverlap) {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if j := job(t, f.App, id); j.Status != "Completed" || f.p.resolves.Load() != 3 {
		t.Fatal(j, f.p.resolves.Load())
	}
}

func TestTVMazeInferredScope(t *testing.T) {
	for _, reason := range []string{"same stem", "shared TVMaze ID", "shared TVDB ID", "other language", "ambiguous parent", "single word", "no monitoring"} {
		t.Run(reason, func(t *testing.T) {
			f := setupMaze(t, true)
			other := Series{ID: 5, TVDB: 101, TVMaze: 43, Title: "Other"}
			switch reason {
			case "same stem":
				other.Title = "Zorza. Inna historia"
			case "shared TVMaze ID":
				other.TVMaze = 42
			case "shared TVDB ID":
				other.TVDB = 100
			case "other language":
				f.public = strings.Replace(f.public, "Polish", "English", 1)
			case "ambiguous parent":
				other.Title = f.c.shows[0].Title
			case "single word":
				f.public = strings.Replace(f.public, "Ciche Dni", "Cisza", 1)
			case "no monitoring":
				f.c.shows[0].Monitored = false
			}
			f.c.shows = append(f.c.shows, other)
			if rows := f.results(t, ""); len(rows) != 0 {
				t.Fatal(rows)
			}
		})
	}
}

func TestTVMazeRateLimitFallback(t *testing.T) {
	f := setupMaze(t, false)
	f.status = 429
	f.p.rows[0].Filename = "Zorza.S02E01.mkv"
	for range 2 {
		if rows := f.results(t, ""); len(rows) != 1 || rows[0].MazeTitle != nil {
			t.Fatal(rows)
		}
	}
	f.Queue.tvmaze.fetch(t.Context(), 43)
	if f.calls != 1 {
		t.Fatal("TVmaze cooldown ignored", f.calls)
	}
}

func setupMazeNames(t *testing.T, parent, season, order string) *mazeFixture {
	t.Helper()
	f := setupMaze(t, false)
	f.public = strings.NewReplacer(
		`"name":"Zorza"`, `"name":"`+parent+`"`,
		`Zorza Ciche Dni`, season,
		`"episodeOrder":3`, `"episodeOrder":`+order,
		`"_embedded":{`, `"_embedded":{"akas":[{"name":"Zorza"},{"name":"Other translation"}],`,
	).Replace(f.public)
	return f
}

func TestTVMazeOriginalTitle(t *testing.T) {
	f := setupMazeNames(t, "Noc nad rzeką", "", "3")
	p := &titleProvider{fakeProvider: f.p, results: map[string][]string{
		"Noc nad rzeką S02E02": {"Noc.nad.rzeka.S02E02.mkv", "Other.translation.S02E02.mkv", "Noc.nad.rzeka.S03E02.mkv"},
	}}
	f.Config.Accounts = testRegistry(p)
	rows := f.results(t, "2")
	if len(rows) != 1 || rows[0].MazeTitle == nil || rows[0].MazeTitle.Review || rows[0].MazeTitle.Name != "Noc nad rzeką" ||
		!slices.Equal(p.queries, []string{"Zorza S02E02", "Noc nad rzeką S02E02", "Noc nad rzeka S02E02"}) {
		t.Fatal(rows, p.queries)
	}
	id, err := f.Queue.Add(t.Context(), rows[0].ID, false, "tv")
	if err != nil || job(t, f.App, id).Status != "Queued" {
		t.Fatal(err)
	}
	f.Queue.Process(t.Context(), id)
	if j := job(t, f.App, id); j.Status != "Completed" || f.p.resolves.Load() != 1 {
		t.Fatal(j, f.p.resolves.Load())
	}
}

func TestTVMazeOriginalNeedsIndependentMatch(t *testing.T) {
	for _, reason := range []string{"unknown", "wrong season", "ambiguous", "original owned", "conflicting alias", "wrong dates", "count mismatch", "missing episode", "short", "generic"} {
		t.Run(reason, func(t *testing.T) {
			f := setupMazeNames(t, "Northern Lights", "", "3")
			switch reason {
			case "unknown":
				f.public = strings.Replace(f.public, `"name":"Zorza"`, `"name":"Zorza extra"`, 1)
			case "wrong season":
				f.c.shows[0].Title = "Aurora"
				f.c.shows[0].AlternateTitles = []seriesTitle{{Title: "Zorza", Season: 1}}
			case "ambiguous":
				f.c.shows = append(f.c.shows, Series{ID: 2, Title: "Zorza"})
			case "original owned":
				f.c.shows = append(f.c.shows, Series{ID: 2, Title: "Northern Lights"})
			case "conflicting alias":
				f.c.shows = append(f.c.shows, Series{ID: 2, Title: "Other translation"})
			case "wrong dates":
				f.dates = strings.Replace(f.dates, "2024-01-02", "2024-02-02", 1)
			case "count mismatch":
				f.public = strings.Replace(f.public, `"episodeOrder":3`, `"episodeOrder":0`, 1)
			case "missing episode":
				f.public = strings.Replace(f.public, `"season":2`, `"season":3`, 1)
			case "short":
				f.public = strings.Replace(f.public, "Northern Lights", "ABC", 1)
			case "generic":
				f.public = strings.Replace(f.public, "Northern Lights", "Season 2", 1)
			}
			p := &titleProvider{fakeProvider: f.p}
			f.Config.Accounts = testRegistry(p)
			f.results(t, "2")
			for _, q := range p.queries {
				if q != "Zorza S02E02" && q != "Aurora S02E02" {
					t.Fatal("unverified query", p.queries)
				}
			}
		})
	}
}

func TestTVMazeOriginalAndRenamedSeason(t *testing.T) {
	f := setupMazeNames(t, "Podróże XD", "Wakacje XD", "3")
	show := &f.c.shows[0]
	show.AlternateTitles = []seriesTitle{{Title: "Aurora"}, {Title: "Polar"}, {Title: "Lights"}}
	p := &titleProvider{fakeProvider: f.p, results: map[string][]string{
		"Podróże XD S02": {"Podroze.XD.S02E01.mkv"},
		"Wakacje XD S02": {"Wakacje.XD.S02E01.mkv", "Wakacje.XD.S02E02.mkv", "Wakacje.XD.S02E03.mkv", "Wakacje.XD.S02E04.mkv", "Wakacje.S02E02.mkv"},
	}}
	f.Config.Accounts = testRegistry(p)
	rows := f.results(t, "")
	if len(rows) != 5 || !rows[0].SeasonPack || !slices.Equal(p.queries, []string{"Zorza S02", "Podróże XD S02", "Wakacje XD S02", "Aurora S02"}) {
		t.Fatal(rows, p.queries)
	}
	for _, row := range rows {
		if row.MazeTitle == nil || row.MazeTitle.Review != strings.HasPrefix(row.Filename, "Wakacje.") {
			t.Fatal(row)
		}
	}
	id, err := f.Queue.Add(t.Context(), rows[0].ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	if j := job(t, f.App, id); !j.TitleReview || j.Status != "Paused" || f.Queue.Process(t.Context(), id) {
		t.Fatal(j)
	}
	for _, row := range rows[1:] {
		if _, err := f.Queue.Add(t.Context(), row.ID, false, "tv"); !errors.Is(err, errSeasonOverlap) {
			t.Fatal(err)
		}
	}
	if err := f.Queue.action(id, "approve", false, "1"); err != nil {
		t.Fatal(err)
	}
	// A later change to the translation must invalidate the approved ticket.
	f.public = strings.Replace(f.public, `"name":"Zorza"`, `"name":"Unrelated"`, 1)
	clear(f.Queue.tvmaze.cache)
	f.Queue.tvmaze.next = time.Time{}
	f.Queue.Process(t.Context(), id)
	if j := job(t, f.App, id); j.Status != "Failed" || f.p.resolves.Load() != 0 {
		t.Fatal(j, f.p.resolves.Load())
	}
}

func TestTVMazeRenameWithoutDeclaredCount(t *testing.T) {
	f := setupMazeNames(t, "Podróże XD", "Wakacje XD", "null")
	f.c.shows[0].AlternateTitles = []seriesTitle{{Title: "Podroze XD"}}
	f.Config.Accounts = testRegistry(&titleProvider{fakeProvider: f.p, results: map[string][]string{"Wakacje XD S02E02": {"Wakacje.XD.S02E02.mkv"}}})
	rows := f.results(t, "2")
	if len(rows) != 1 {
		t.Fatal(rows)
	}
	id, err := f.Queue.Add(t.Context(), rows[0].ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	if j := job(t, f.App, id); j.Status != "Paused" || !j.TitleReview || f.Queue.Process(t.Context(), id) {
		t.Fatal(j)
	}
	if err := f.Queue.action(id, "approve", false, "1"); err != nil {
		t.Fatal(err)
	}
	f.Queue.limits.Reserve = 100 * gib
	f.Queue.Process(t.Context(), id)
	if j := job(t, f.App, id); j.Status == "Completed" || f.p.resolves.Load() != 0 {
		t.Fatal(j)
	}
}

func TestTVMazeRejectUnrelatedSeason(t *testing.T) {
	for _, reason := range []string{"different ending", "bare subtitle", "repeat", "generic", "language suffix", "wrong count", "missing episode", "wrong date", "collision", "episode token", "wrong parent"} {
		t.Run(reason, func(t *testing.T) {
			f := setupMazeNames(t, "Podróże XD", "Wakacje XD", "null")
			f.c.shows[0].Title = "Podróże XD"
			switch reason {
			case "different ending":
				f.public = strings.Replace(f.public, "Wakacje XD", "Wakacje XX", 1)
			case "bare subtitle":
				f.public = strings.Replace(f.public, "Wakacje XD", "Ciche Dni", 1)
			case "repeat":
				f.public = strings.Replace(f.public, `"seasons":[`, `"seasons":[{"number":1,"name":"Wakacje XD"},`, 1)
			case "generic":
				f.public = strings.Replace(f.public, "Wakacje XD", "Sezon 2 XD", 1)
			case "language suffix":
				f.public = strings.ReplaceAll(f.public, " XD", " PL")
				f.c.shows[0].Title = "Podróże PL"
			case "wrong count":
				f.public = strings.Replace(f.public, "null", "2", 1)
			case "missing episode":
				f.public = strings.Replace(f.public, `"season":2`, `"season":1`, 1)
			case "wrong date":
				f.dates = strings.Replace(f.dates, "2024-01-02", "2024-01-03", 1)
			case "collision":
				f.c.shows = append(f.c.shows, Series{ID: 2, Title: "Wakacje XD"})
			case "episode token":
				f.public = strings.Replace(f.public, "Wakacje XD", "Wakacje S02E03 XD", 1)
			case "wrong parent":
				f.c.shows[0].Title = "Northern Nights"
			}
			p := &titleProvider{fakeProvider: f.p}
			f.Config.Accounts = testRegistry(p)
			f.results(t, "2")
			for _, q := range p.queries {
				if !strings.HasPrefix(q, "Podróże ") && !strings.HasPrefix(q, "Podroze ") && !strings.HasPrefix(q, "Northern Nights ") {
					t.Fatal(p.queries)
				}
			}
		})
	}
}

func TestTVMazePreservesUpgradeQueries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ep    int
		mixed bool
	}{
		{"upgrade only", 2, false}, {"upgrades for season", 0, false}, {"upgrade in mixed season", 2, true}, {"mixed season", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupMaze(t, false)
			show := f.c.shows[0]
			show.AlternateTitles = []seriesTitle{{Title: "North"}, {Title: "Lights"}, {Title: "Aurora"}}
			targets := upgradeTargets{{2, 2}: {FileID: 7, QualityID: 1, ProfileID: 1, EpisodeID: 2}}
			if tc.mixed {
				targets[[2]int{2, 1}] = upgradeTarget{}
			}
			p := &titleProvider{fakeProvider: f.p, results: map[string][]string{
				"Aurora S02E02":       {"Aurora.S02E02.1080p.mkv"},
				"Aurora S02":          {"Aurora.S02E02.1080p.mkv"},
				"Zorza Ciche Dni S02": {"Zorza.Ciche.Dni.S02E01.mkv", "Zorza.Ciche.Dni.S02E02.mkv"},
			}}
			f.Config.Accounts = testRegistry(p)
			shows := []Series{show}
			rows, err := f.searchEpisodes(t.Context(), indexTV(shows, nil), shows, show, episodeQuery{season: 2, episode: tc.ep, targets: targets})
			if err != nil || len(p.queries) != 4 || len(rows) != 1 {
				t.Fatal(err, p.queries, rows)
			}
			if tc.mixed && tc.ep == 0 {
				if f.calls != 1 || rows[0].Episode != 1 || rows[0].MazeTitle == nil || rows[0].isUpgrade() {
					t.Fatal(p.queries, rows)
				}
			} else if f.calls != 0 || !rows[0].isUpgrade() || rows[0].Filename != "Aurora.S02E02.1080p.mkv" {
				t.Fatal(p.queries, rows, f.calls)
			}
		})
	}
}

func TestTVMazeWholeLabels(t *testing.T) {
	for _, tc := range []struct {
		title string
		allow bool
	}{
		{"Vivid", true}, {"Civil", true}, {"Mild", true}, {"Parti", true}, {"Party Down", true}, {"Parter", true}, {"Booksmart", true}, {"Special Ops", true},
		{"PartII", false}, {"SeasonTwo", false}, {"Season Eleven", false}, {"Część druga", false}, {"Sezon 2", false}, {"Part II", false}, {"Part Two", false}, {"Część 3", false}, {"Book 1", false}, {"Specials", false}, {"Season 02", false},
	} {
		t.Run(tc.title, func(t *testing.T) {
			f := setupMazeNames(t, tc.title, "", "3")
			p := &titleProvider{fakeProvider: f.p}
			f.Config.Accounts = testRegistry(p)
			f.results(t, "2")
			if slices.Contains(p.queries, tc.title+" S02E02") != tc.allow {
				t.Fatal(p.queries)
			}
		})
	}
}

func TestTVMazeNumberedSeasonCannotAuthorizePurchase(t *testing.T) {
	for _, name := range []string{"PartII", "SeasonTwo", "Season Eleven", "Część druga", "S 02", "Part II", "Season 2", "Party Down"} {
		t.Run(name, func(t *testing.T) {
			f := setupMaze(t, false)
			f.public = strings.Replace(f.public, "Ciche Dni", name, 1)
			for i := range f.p.rows {
				f.p.rows[i].Filename = strings.Replace(f.p.rows[i].Filename, "Ciche.Dni", strings.ReplaceAll(name, " ", "."), 1)
			}
			rows := f.results(t, "2")
			if name != "Party Down" {
				if len(rows) != 0 {
					t.Fatal("numbered label offered as a release", rows)
				}
				return
			}
			if len(rows) != 1 || rows[0].MazeTitle == nil || rows[0].MazeTitle.Review {
				t.Fatal(rows)
			}
			id, err := f.Queue.Add(t.Context(), rows[0].ID, false, "tv")
			if err != nil {
				t.Fatal(err)
			}
			f.Queue.Process(t.Context(), id)
			if job(t, f.App, id).Status != "Completed" || f.p.resolves.Load() != 1 {
				t.Fatal(job(t, f.App, id))
			}
		})
	}
}

func TestTVMazeWarmGrabDuringColdLookup(t *testing.T) {
	f := setupMaze(t, false)
	m := f.Queue.tvmaze
	id, err := f.Queue.Add(t.Context(), f.results(t, "2")[0].ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	m.next = time.Time{}
	started := make(chan struct{})
	release := make(chan struct{})
	var requests atomic.Int32
	m.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/shows/43" {
			t.Error("unexpected request for cached show")
		}
		if requests.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return responseFor([]byte(`{"id":43}`), 200, nil), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})
	cold := make(chan *mazeShow, 2)
	go func() { cold <- m.fetch(t.Context(), 43) }()
	<-started
	go func() { cold <- m.fetch(t.Context(), 43) }()
	// A cached job must finish while both callers for the other ID wait.
	f.Queue.Process(t.Context(), id)
	close(release)
	for range 2 {
		if result := <-cold; result == nil || result.ID != 43 {
			t.Fatal("cold lookup lost")
		}
	}
	if j := job(t, f.App, id); j.Status != "Completed" || requests.Load() != 1 || f.p.resolves.Load() != 1 {
		t.Fatal("failed warm job or repeated cold request", j.Status, j.Error, requests.Load())
	}
}
