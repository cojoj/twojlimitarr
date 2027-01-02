package adapter

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

const resolvedName = "Superstore.1080p.S01E02.Back.to.Work.MULTi.NF.WEB-DL.DDP5.1.H.264-GROUP.mkv"

type episodeTitleFixture struct {
	*App
	p             *fakeProvider
	c             *fakeCatalog
	episodes      []episode
	status, calls int
}

func setupEpisodeTitles(t *testing.T) *episodeTitleFixture {
	t.Helper()
	a, p, c := seasonFixture(t)
	c.shows[0].Title = "Superstore"
	p.rows = p.rows[:1]
	p.rows[0].Filename = resolvedName
	f := &episodeTitleFixture{p: p, c: c, status: 200}
	for i, title := range []string{"Strike", "Back to Work", "Cheyenne’s Wedding"} {
		f.episodes = append(f.episodes, episode{ID: 11 + i, SeriesID: 1, Season: 1, Episode: i + 1, Title: title, Monitored: true, HasFile: new(bool), AirDate: "2022-01-01T00:00:00Z"})
	}
	cfg := a.Config
	cfg.SonarrEpisodeTitles = true
	cfg.SonarrURL, cfg.SonarrKey = "https://sonarr.test", "sonarr-fixture"
	cfg.Limits.Reserve = 50 * gib
	f.App = newTestApp(cfg, a.Store, p, c, a.Queue)
	f.Queue.episodeTitles.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.String() != "https://sonarr.test/api/v3/episode?seriesId=1&seasonNumber=1" || r.Header.Get("X-Api-Key") != cfg.SonarrKey {
			t.Error("wrong Sonarr request")
		}
		f.calls++
		b, _ := json.Marshal(f.episodes)
		return responseFor(b, f.status, nil), nil
	})
	return f
}

func TestEpisodeTitleConfig(t *testing.T) {
	for _, key := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY"} {
		t.Setenv(key, strings.Repeat("fixture-", 8))
	}
	const flag = "SONARR_EPISODE_TITLE_MATCHING_ENABLED"
	t.Setenv(flag, "")
	if cfg, err := LoadConfig(); err != nil || cfg.SonarrEpisodeTitles {
		t.Fatal(err)
	}
	t.Setenv(flag, "true")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "Sonarr") {
		t.Fatal(err)
	}
	t.Setenv("SONARR_URL", "http://sonarr.test")
	t.Setenv("SONARR_API_KEY", "fixture")
	if cfg, err := LoadConfig(); err != nil || !cfg.SonarrEpisodeTitles {
		t.Fatal(err)
	}
	t.Setenv("DOWNLOADS_ENABLED", "true")
	t.Setenv("MAX_FILE_BYTES", "1024")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), flag) {
		t.Fatal(err)
	}
	t.Setenv("DAILY_TRANSFER_LIMIT_GIB", "1")
	if _, err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
}

func TestEpisodeTitleSearch(t *testing.T) {
	f := setupEpisodeTitles(t)
	f.p.rows = nil
	for _, name := range []string{
		"Superstore_720p_S01E01_Strike.mkv",
		resolvedName,
		"Superstore 2160p S01E03 Cheyennes Wedding FiNAL WEB-DL.mkv",
		"Superstore.1080p.S01E02.Strike.mkv",
		"Superstore.1080p.S01E01.Strike.Again.mkv",
		"Superstore.1080p.S01E01E02.Strike.mkv",
		"Superstore.1080p.S01E01-02.Strike.mkv",
		"Superstore.1080p.S01E01.mkv",
		"Superstore.1080p.S01E01.Strike.rar",
		"Superstore.1080p.S01E01.Strike.S01E02.mkv",
		"Superstore1080p.S01E01.Strike.mkv",
		"Superstore.1080p.S02E01.Strike.mkv",
		"Superstore.1080p.S01E04.Strike.mkv",
		"Superstore.1080p.S01E02.Back.to.Work.Extra.WEB-DL.mkv",
		"Superstore.480p.S01E01.Strike.FINAL.mkv",
	} {
		f.p.rows = append(f.p.rows, SearchRow{Filename: name, Size: 123, URL: "https://files.test/" + url.PathEscape(name)})
	}
	rows := seasonResults(t, f.App)
	if len(rows) != 3 || f.calls != 1 || f.p.searches.Load() != 1 {
		t.Fatal(rows, f.calls, f.p.searches.Load())
	}
	for _, r := range rows {
		if r.SeasonPack || r.Episode < 1 || r.Episode > 3 || r.VerifiedEpisode.ID != 10+r.Episode || r.Filename != f.p.rows[r.Episode-1].Filename || r.TVDB != 100 {
			t.Fatal(r)
		}
	}
	if s := source(t, f.App); s.VerifiedEpisode.ID != 12 || s.Filename != resolvedName {
		t.Fatal(s)
	}
}

func TestEpisodeTitleRejections(t *testing.T) {
	for name, change := range map[string]func(*episodeTitleFixture){
		"disabled":         func(f *episodeTitleFixture) { f.Queue.episodeTitles = nil },
		"outage":           func(f *episodeTitleFixture) { f.status = 503 },
		"incomplete":       func(f *episodeTitleFixture) { f.episodes = f.episodes[:2] },
		"duplicate number": func(f *episodeTitleFixture) { f.episodes[2].Episode = 2 },
		"duplicate id":     func(f *episodeTitleFixture) { f.episodes[0].ID = 12 },
		"duplicate title":  func(f *episodeTitleFixture) { f.episodes[0].Title = "Back.to.Work!" },
		"ambiguous tag":    func(f *episodeTitleFixture) { f.episodes[0].Title = "Back to Work Multi" },
		"wrong show":       func(f *episodeTitleFixture) { f.episodes[0].SeriesID = 2 },
		"shifted":          func(f *episodeTitleFixture) { f.episodes[1].Title = "Strike"; f.episodes[0].Title = "Back to Work" },
		"missing title":    func(f *episodeTitleFixture) { f.episodes[1].Title = "" },
		"placeholder": func(f *episodeTitleFixture) {
			f.episodes[1].Title = "Episode 2"
			f.p.rows[0].Filename = "Superstore.1080p.S01E02.Episode.2.mkv"
		},
		"unmonitored":        func(f *episodeTitleFixture) { f.episodes[1].Monitored = false },
		"unmonitored season": func(f *episodeTitleFixture) { f.c.shows[0].Seasons[0].Monitored = false },
		"already imported":   func(f *episodeTitleFixture) { *f.episodes[1].HasFile = true },
		"unknown file state": func(f *episodeTitleFixture) { f.episodes[1].HasFile = nil },
		"future":             func(f *episodeTitleFixture) { f.episodes[1].AirDate = "2099-01-01T00:00:00Z" },
		"ambiguous prefix": func(f *episodeTitleFixture) {
			f.c.shows = append(f.c.shows, Series{ID: 2, TVDB: 101, Title: "Superstore"})
		},
		"full title owned": func(f *episodeTitleFixture) {
			f.c.shows = append(f.c.shows, Series{ID: 2, TVDB: 101, Title: "Superstore 1080p"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setupEpisodeTitles(t)
			change(f)
			if rows := seasonResults(t, f.App); len(rows) != 0 {
				t.Fatal(rows)
			}
		})
	}
}

func TestEpisodeTitleBeforeSpending(t *testing.T) {
	for _, reason := range []string{"success", "title", "import", "reserve", "missing quote", "disabled", "episode id", "owner", "guard", "monitor"} {
		t.Run(reason, func(t *testing.T) {
			f := setupEpisodeTitles(t)
			q := f.Queue
			id := addJob(t, f.App)
			reopenStore(t, f.App)
			q.provider = seasonProvider{f.p, func(s Source) (FileQuote, error) {
				if s.Filename != resolvedName {
					t.Fatal("rewrote provider name")
				}
				switch reason {
				case "title":
					f.episodes[1].Title = "Strike"
				case "import":
					*f.episodes[1].HasFile = true
				case "missing quote":
					return FileQuote{Hash: "fixture"}, nil
				case "episode id":
					f.episodes[1].ID = 99
				case "owner":
					f.c.shows = append(f.c.shows, Series{ID: 2, TVDB: 101, Title: "Superstore 1080p"})
				case "monitor":
					f.episodes[1].Monitored = false
				}
				return FileQuote{Hash: "fixture", Charge: &s.Size}, nil
			}}
			switch reason {
			case "reserve":
				q.limits.Reserve = 100 * gib
			case "guard":
				q.limits = TransferLimits{}
			case "disabled":
				q.episodeTitles = nil
			}
			q.Process(t.Context(), id)
			j := job(t, f.App, id)
			if reason == "success" {
				if j.Status != "Completed" || f.p.resolves.Load() != 1 {
					t.Fatal(j)
				}
			} else if f.p.resolves.Load() != 0 || j.Status == "Completed" {
				t.Fatal(j)
			}
		})
	}
}

func TestEpisodeTitleRevalidatesCachedSearchAndTicket(t *testing.T) {
	f := setupEpisodeTitles(t)
	s := seasonResults(t, f.App)[0]
	f.episodes[1].Title = "Different"
	if rows := seasonResults(t, f.App); len(rows) != 0 || f.p.searches.Load() != 1 {
		t.Fatal(rows)
	}
	if _, err := f.Queue.Add(t.Context(), s.ID, false, "tv"); err == nil {
		t.Fatal("stale signed result accepted")
	}
}

func TestEpisodeTitleHTTPDownload(t *testing.T) {
	f := setupEpisodeTitles(t)
	checkHTTPDownload(t, f.App, f.p, resolvedName)
	if f.p.resolves.Load() != 1 {
		t.Fatal("expected one purchase")
	}
}

func TestEpisodeTitleScope(t *testing.T) {
	f := setupEpisodeTitles(t)
	ctx := t.Context()
	show := f.c.shows[0]
	if rows, err := f.searchEpisodes(ctx, indexTV(f.c.shows, nil), nil, show, episodeQuery{season: 1, episode: 2}); err != nil || len(rows) != 0 || f.calls != 0 {
		t.Fatal("RSS", rows, err)
	}
	targets := upgradeTargets{{1, 2}: {FileID: 4, QualityID: 1, ProfileID: 1, EpisodeID: 12}, {1, 1}: {}}
	if rows, err := f.searchEpisodes(ctx, indexTV(f.c.shows, nil), f.c.shows, show, episodeQuery{season: 1, wholeSeason: true, targets: targets}); err != nil || len(rows) != 0 {
		t.Fatal("upgrade", rows, err)
	}
}

func TestEpisodeTitleOutageKeepsNativeResults(t *testing.T) {
	f := setupEpisodeTitles(t)
	f.status = http.StatusServiceUnavailable
	f.p.rows = append(f.p.rows, SearchRow{Filename: "Superstore.S01E02.WEB-DL.mkv", Size: 123, URL: "https://other.test/normal"})
	s := source(t, f.App)
	if s.VerifiedEpisode.ID != 0 || s.URL != "https://other.test/normal" {
		t.Fatal("normal result lost during outage", s)
	}
}

func TestEpisodeTitleGenericTickets(t *testing.T) {
	for _, name := range []string{resolvedName, "Superstore.1080p.S01E02.Strike.mkv"} {
		f := setupEpisodeTitles(t)
		f.p.rows[0].Filename = name
		rows, err := f.Search(t.Context(), url.Values{"t": {"search"}, "q": {"Superstore"}})
		if err != nil || len(rows) != 1 {
			t.Fatal(err, rows)
		}
		if _, err = f.Queue.Add(t.Context(), rows[0].ID, false, "tv"); err == nil {
			t.Fatal("generic ticket bypassed title validation")
		}
	}
}

func TestEpisodeTitleEarlierGenericMirror(t *testing.T) {
	f := setupEpisodeTitles(t)
	ctx := t.Context()
	early := Source{Filename: "Superstore.720p.S01E02.Back.to.Work.mkv", Size: 234, URL: "https://early.test/file"}
	s, err := f.Store.SaveSource(early)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Store.Add(s, true, "tv"); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, f.App)
	if _, err = f.Queue.Add(ctx, source(t, f.App).ID, false, "tv"); err != errGrabConflict {
		t.Fatal(err)
	}
}

func TestEpisodeTitleExistingPack(t *testing.T) {
	f := setupEpisodeTitles(t)
	ctx := t.Context()
	pack := Source{Filename: "Superstore.S01.COMPLETE", TVDB: 100, SeriesID: 1, Season: 1, SeasonPack: true, Parts: []SearchRow{{Filename: "Superstore.S01E01.mkv"}}}
	s, err := f.Store.SaveSource(pack)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Store.Add(s, true, "tv"); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Queue.Add(ctx, source(t, f.App).ID, false, "tv"); err != errSeasonOverlap {
		t.Fatal(err)
	}
}

func TestEpisodeTitleDoesNotReinterpretTicket(t *testing.T) {
	f := setupEpisodeTitles(t)
	s := source(t, f.App)
	f.episodes[1].Title = "Back to Work Multi"
	if _, err := f.Queue.Add(t.Context(), s.ID, false, "tv"); err == nil {
		t.Fatal("same episode ID acquired a different title")
	}
}

func TestEpisodeTitleAuthenticResolutionName(t *testing.T) {
	f := setupEpisodeTitles(t)
	f.c.shows[0].Title = "Superstore 1080p"
	f.p.rows[0].Filename = "Superstore.1080p.S01E02.mkv"
	if s := source(t, f.App); s.VerifiedEpisode.ID != 0 {
		t.Fatal("native title reinterpreted", s)
	}
}

func TestEpisodeTitleCompletedClaimAfterDisabling(t *testing.T) {
	f := setupEpisodeTitles(t)
	ctx := t.Context()
	id := addJob(t, f.App)
	f.Queue.Process(ctx, id)
	if job(t, f.App, id).Status != "Completed" {
		t.Fatal("missing completed job")
	}
	reopenStore(t, f.App)
	f.Queue.episodeTitles = nil
	generic, err := f.Store.SaveSource(Source{Filename: "Superstore.720p.S01E02.Back.to.Work.mkv", Size: 234, URL: "https://other.test/file"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Queue.Add(ctx, generic.ID, false, "tv"); err != errGrabConflict {
		t.Fatal("generic mirror bypassed pending import", err)
	}
}

func TestEpisodeTitleDisabledKeepsGenericGrabs(t *testing.T) {
	f := setupEpisodeTitles(t)
	f.Queue.episodeTitles = nil
	s, err := f.Store.SaveSource(Source{Filename: resolvedName, Size: 234, URL: "https://other.test/file"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Queue.Add(t.Context(), s.ID, false, "tv"); err != nil {
		t.Fatal(err)
	}
}

func TestEpisodeTitleAliasCollisionBeforePurchase(t *testing.T) {
	f := setupEpisodeTitles(t)
	ctx := t.Context()
	id := addJob(t, f.App)
	f.Queue.provider = seasonProvider{f.p, func(s Source) (FileQuote, error) {
		if _, err := f.Store.recordMazeTitles(ctx, 200, 1, []mazeTitle{{Name: "Superstore"}}); err != nil {
			t.Fatal(err)
		}
		return FileQuote{Hash: "fixture", Charge: &s.Size}, nil
	}}
	f.Queue.Process(ctx, id)
	if f.p.resolves.Load() != 0 || job(t, f.App, id).Status == "Completed" {
		t.Fatal("charged despite alias conflict")
	}
}
