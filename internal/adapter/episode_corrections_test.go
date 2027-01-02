package adapter

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const shiftedName = "Superstore.1080p.S01E03.Back.to.Work.MULTi.NF.WEB-DL.DDP5.1.H.264-GROUP.mkv"

type correctionFixture struct {
	*episodeTitleFixture
	parseFault string
	parses     int
}

func setupCorrections(t *testing.T) *correctionFixture {
	t.Helper()
	f := &correctionFixture{episodeTitleFixture: setupEpisodeTitles(t)}
	cfg := f.Config
	cfg.DownloadKey = "fixture-client"
	cfg.SonarrEpisodeCorrections = true
	cfg.FailureRecoveryEnabled = true
	f.p.rows[0].Filename = shiftedName
	guide := f.Queue.episodeTitles.client.Transport
	f.App = newTestApp(cfg, f.Store, f.p, f.c, f.Queue)
	f.Queue.episodeTitles.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/v3/parse" {
			return guide.RoundTrip(r)
		}
		if r.Method != "GET" || r.Header.Get("X-Api-Key") != cfg.SonarrKey {
			t.Fatal("unexpected parsing request")
		}
		f.parses++
		name := r.URL.Query().Get("title")
		show := f.c.shows[0]
		episodes := []episode{f.episodes[1]}
		quality, revision := 3, 1
		switch name {
		case shiftedName:
			episodes[0] = f.episodes[2]
			if f.parseFault == "source" {
				episodes[0] = f.episodes[1]
			}
		case resolvedName:
			switch f.parseFault {
			case "outage":
				return responseFor(nil, 503, nil), nil
			case "series":
				show.ID++
			case "tvdb":
				show.TVDB++
			case "unmonitored":
				show.Monitored = false
			case "multiple":
				episodes = append(episodes, f.episodes[2])
			case "id":
				episodes[0].ID++
			case "number":
				episodes[0].Episode++
			case "season":
				episodes[0].Season++
			case "title":
				episodes[0].Title = "Changed"
			case "imported":
				episodes[0].HasFile = new(true)
			case "quality":
				quality++
			case "revision":
				revision++
			}
		case strings.TrimSuffix(resolvedName, ".mkv"):
			if f.parseFault == "job name" {
				episodes = nil
			}
		default:
			t.Fatalf("unexpected parse %q", name)
		}
		b, _ := json.Marshal(map[string]any{"series": show, "episodes": episodes, "parsedEpisodeInfo": map[string]any{
			"quality": map[string]any{"quality": map[string]int{"id": quality}, "revision": map[string]int{"version": revision}},
		}})
		return responseFor(b, 200, nil), nil
	})
	return f
}

func TestCorrectionConfig(t *testing.T) {
	for _, key := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY"} {
		t.Setenv(key, strings.Repeat("fixture-", 8))
	}
	t.Setenv("SONARR_API_KEY", "fixture-sonarr")
	t.Setenv("SONARR_URL", "http://sonarr.test")
	const flag = "SONARR_EPISODE_NUMBER_CORRECTION_ENABLED"
	t.Setenv(flag, "")
	if cfg, err := LoadConfig(); err != nil || cfg.SonarrEpisodeCorrections {
		t.Fatal(err)
	}
	t.Setenv(flag, "true")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "SONARR_EPISODE_TITLE_MATCHING_ENABLED") {
		t.Fatal(err)
	}
	t.Setenv("SONARR_EPISODE_TITLE_MATCHING_ENABLED", "true")
	if cfg, err := LoadConfig(); err != nil || !cfg.SonarrEpisodeCorrections {
		t.Fatal(err)
	}
	t.Setenv("DOWNLOADS_ENABLED", "true")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "MIN_TRANSFER_REMAINING_GIB") {
		t.Fatal(err)
	}
	t.Setenv("MIN_TRANSFER_REMAINING_GIB", "50")
	if _, err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
}

func TestCorrectionSearch(t *testing.T) {
	f := setupCorrections(t)
	p := &titleProvider{fakeProvider: f.p, results: map[string][]string{
		"Superstore S01":    {shiftedName},
		"Superstore S01E03": {shiftedName},
	}}
	f.Config.Accounts = testRegistry(p)
	s := source(t, f.App)
	if s.Filename != shiftedName || s.releaseName() != resolvedName || s.Episode != 2 || s.VerifiedEpisode.ID != 12 || s.SeasonPack || f.parses != 3 {
		t.Fatal(s, f.parses)
	}
	if len(p.queries) != 2 || p.queries[0] != "Superstore S01E02" || p.queries[1] != "Superstore S01" {
		t.Fatal(p.queries)
	}
	if rows := seasonResults(t, f.App); len(rows) != 1 || rows[0].ID != s.ID || len(p.queries) != 2 {
		t.Fatal(rows, p.queries)
	}
	rows, err := f.Search(t.Context(), url.Values{"tvdbid": {"100"}, "season": {"1"}, "ep": {"3"}})
	if err != nil || len(rows) != 0 || len(p.queries) != 3 {
		t.Fatal(rows, err, p.queries)
	}
	f.parseFault = "outage"
	if rows := seasonResults(t, f.App); len(rows) != 0 {
		t.Fatal("stale correction survived parser outage")
	}
	if _, err := f.Queue.Add(t.Context(), s.ID, false, "tv"); err == nil {
		t.Fatal("stale ticket accepted")
	}
}

func TestCorrectionMustParse(t *testing.T) {
	for _, fault := range []string{"outage", "source", "series", "tvdb", "unmonitored", "multiple", "id", "number", "season", "title", "imported", "quality", "revision", "job name"} {
		t.Run(fault, func(t *testing.T) {
			f := setupCorrections(t)
			f.parseFault = fault
			f.p.rows = append(f.p.rows, SearchRow{Filename: resolvedName, Size: 123, URL: "https://other.test/good"})
			if rows := seasonResults(t, f.App); len(rows) != 1 || rows[0].Filename != resolvedName || rows[0].ImportName != "" {
				t.Fatal(rows)
			}
		})
	}
}

func TestCorrectionScope(t *testing.T) {
	f := setupCorrections(t)
	ctx := t.Context()
	rows, err := f.searchEpisodes(ctx, indexTV(f.c.shows, nil), nil, f.c.shows[0], episodeQuery{season: 1, episode: 2})
	if err != nil || len(rows) != 0 || f.parses != 0 {
		t.Fatal("RSS", rows, err)
	}
	rows, err = f.searchEpisodes(ctx, indexTV(f.c.shows, nil), f.c.shows, f.c.shows[0], episodeQuery{season: 1, wholeSeason: true, targets: upgradeTargets{{1, 2}: {FileID: 42}, {1, 3}: {}}})
	if err != nil || len(rows) != 0 || f.parses != 0 {
		t.Fatal("upgrade", rows, err)
	}
	rows, err = f.Search(ctx, url.Values{"t": {"search"}, "q": {"Superstore"}})
	if err != nil || len(rows) != 1 || rows[0].releaseName() != shiftedName || f.parses != 0 {
		t.Fatal("generic", rows, err)
	}
	if _, err = f.Queue.Add(ctx, rows[0].ID, false, "tv"); err == nil {
		t.Fatal("generic grab skipped approval")
	}
	for _, name := range []string{"S01E00", "S01E04", "S01E03E04", "S01E03-04", "S01E03v2", "S01.E03", "1x03", "S02E03"} {
		f.p.rows[0].Filename = strings.Replace(shiftedName, "S01E03", name, 1)
		expireResults(f.Config.Accounts)
		if rows := seasonResults(t, f.App); len(rows) != 0 {
			t.Fatal(name, rows)
		}
	}
}

func TestCorrectionApprovalAndDownload(t *testing.T) {
	f := setupCorrections(t)
	call := func(method, key, path string, code int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("X-Api-Key", key)
		w := httptest.NewRecorder()
		f.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatal(w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	admin, client := f.Config.APIKey, f.Config.DownloadKey
	var feed rss
	b := call("GET", admin, "/newznab/api?t=tvsearch&tvdbid=100&season=1&ep=2", 200)
	if err := xml.Unmarshal(b, &feed); err != nil || len(feed.Channel.Items) != 1 || feed.Channel.Items[0].Title != resolvedName {
		t.Fatal(string(b), err)
	}
	grab := "/api?mode=addurl&cat=tv&name=" + url.QueryEscape(feed.Channel.Items[0].Link)
	var result struct {
		IDs []string `json:"nzo_ids"`
	}
	b = call("POST", client, grab, 200)
	if err := json.Unmarshal(b, &result); err != nil || len(result.IDs) != 1 {
		t.Fatal(string(b), err)
	}
	id := result.IDs[0]
	reopenStore(t, f.App)
	b = call("GET", client, "/api?mode=queue", 200)
	if !bytes.Contains(b, []byte(shiftedName)) || !bytes.Contains(b, []byte(strings.TrimSuffix(resolvedName, ".mkv"))) || !bytes.Contains(b, []byte("Paused")) {
		t.Fatal(string(b))
	}
	approve := "/api?mode=queue&name=approve&review_revision=1&value=" + id
	call("GET", admin, approve, 403)
	call("POST", client, approve, 403)
	call("POST", admin, approve+","+id, 403)
	call("POST", client, "/api?mode=queue&name=resume&value="+id, 403)
	for _, path := range []string{"/api?mode=retry&value=" + id, "/api?mode=queue&name=resume&value=" + id} {
		if b := call("POST", admin, path, 200); !bytes.Contains(b, []byte(`"status":false`)) {
			t.Fatal(string(b))
		}
	}
	if j := job(t, f.App, id); !j.TitleReview || j.RecoverySourceID != "" || f.Queue.Process(t.Context(), id) || f.p.resolves.Load() != 0 {
		t.Fatal(j)
	}
	if b := call("POST", admin, approve, 200); !bytes.Contains(b, []byte(`"status":true`)) {
		t.Fatal(string(b))
	}
	reopenStore(t, f.App)
	f.Queue.Process(t.Context(), id)
	j := job(t, f.App, id)
	if j.Status != "Completed" || j.TitleReview || j.Name != strings.TrimSuffix(resolvedName, ".mkv") || f.p.resolves.Load() != 1 {
		t.Fatal(j)
	}
	folder, err := f.Queue.Folder(id)
	if err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(folder)
	if err != nil || len(files) != 1 || files[0].Name() != resolvedName {
		t.Fatal(files, err)
	}
	if b, err := os.ReadFile(filepath.Join(folder, resolvedName)); err != nil || !bytes.Equal(b, testData) {
		t.Fatal(err)
	}
	if b := call("GET", client, "/api?mode=history", 200); !bytes.Contains(b, []byte(j.Name)) || bytes.Contains(b, []byte(shiftedName)) {
		t.Fatal(string(b))
	}
}

func TestCorrectionRecheckBeforePayment(t *testing.T) {
	for _, reason := range []string{"disabled", "no limits", "reserve", "missing quote", "imported", "unmonitored", "duplicate title", "renumbered", "outage", "quality", "success"} {
		t.Run(reason, func(t *testing.T) {
			f := setupCorrections(t)
			id := addJob(t, f.App)
			q := f.Queue
			if err := q.action(id, "approve", false, "1"); err != nil {
				t.Fatal(err)
			}
			switch reason {
			case "disabled":
				q.correctNumbers = false
			case "no limits":
				q.limits = TransferLimits{}
			case "reserve":
				q.limits.Reserve = 100 * gib
			}
			q.provider = seasonProvider{f.p, func(s Source) (FileQuote, error) {
				if s.Filename != shiftedName {
					t.Fatal("wrong provider name", s.Filename)
				}
				switch reason {
				case "missing quote":
					return FileQuote{Hash: "fixture"}, nil
				case "imported":
					*f.episodes[1].HasFile = true
				case "unmonitored":
					f.episodes[1].Monitored = false
				case "duplicate title":
					f.episodes[2].Title = "Back.to.Work"
				case "renumbered":
					f.episodes[1].ID++
				case "outage", "quality":
					f.parseFault = reason
				}
				return FileQuote{Hash: "fixture", Charge: &s.Size}, nil
			}}
			q.Process(t.Context(), id)
			j := job(t, f.App, id)
			if reason == "success" {
				if f.p.resolves.Load() != 1 || j.Status != "Completed" {
					t.Fatal(j)
				}
			} else if f.p.resolves.Load() != 0 || j.Status == "Completed" {
				t.Fatal(j)
			}
		})
	}
}

func TestCorrectionDuplicateProtection(t *testing.T) {
	for _, name := range []string{"Superstore.S01E02.mkv", "Superstore.720p.S01E03.Back.to.Work.mkv"} {
		f := setupCorrections(t)
		s := source(t, f.App)
		earlier, err := f.Store.SaveSource(Source{Filename: name, Size: 345, URL: "https://another.test/file"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Store.Add(earlier, true, "tv"); err != nil {
			t.Fatal(err)
		}
		if _, err = f.Queue.Add(t.Context(), s.ID, false, "tv"); !errors.Is(err, errGrabConflict) {
			t.Fatal(name, err)
		}
	}
}

func TestCorrectionSeasonQueryBudget(t *testing.T) {
	f := setupCorrections(t)
	f.c.shows[0].AlternateTitles = []seriesTitle{{Title: "One"}, {Title: "Two"}, {Title: "Three"}, {Title: "Four"}}
	p := &titleProvider{fakeProvider: f.p, results: map[string][]string{
		"Superstore S01": {shiftedName, resolvedName, "Superstore.S01E02.720p.mkv"},
	}}
	f.Config.Accounts = testRegistry(p)
	if s := source(t, f.App); s.Filename != shiftedName || len(p.queries) != 4 || p.queries[3] != "Superstore S01" {
		t.Fatal(s, p.queries)
	}
	for _, params := range []url.Values{
		{"tvdbid": {"100"}, "season": {"1"}, "ep": {"0"}},
		{"tvdbid": {"100"}, "season": {"1"}, "ep": {""}},
		{"tvdbid": {"100"}, "season": {"1"}, "q": {"Superstore S01E00"}},
		{"tvdbid": {"100"}, "season": {"1"}, "q": {"Superstore 1x01x02"}},
	} {
		rows, err := f.Search(t.Context(), params)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range rows {
			if s.ImportName != "" {
				t.Fatal("ambiguous request", params, s)
			}
		}
	}
}

func TestCorrectionCannotInheritApproval(t *testing.T) {
	f := setupCorrections(t)
	ctx := t.Context()
	s := source(t, f.App)
	id, err := f.Queue.Add(ctx, s.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Queue.action(id, "approve", false, "1"); err != nil {
		t.Fatal(err)
	}
	if dup, err := f.Queue.Add(ctx, s.ID, false, "tv"); err != nil || dup != id {
		t.Fatal(dup, err)
	}
	f.p.rows[0].URL = "https://another.test/other"
	expireResults(f.Config.Accounts)
	if _, err = f.Queue.Add(ctx, source(t, f.App).ID, false, "tv"); !errors.Is(err, errGrabConflict) {
		t.Fatal("different release inherited approval", err)
	}
	if err = f.Store.Mutate(id, func(j *Job) error { j.CorrectionFrom = ""; return nil }); err != nil {
		t.Fatal(err)
	}
	f.Queue.Process(ctx, id)
	if f.p.resolves.Load() != 0 || job(t, f.App, id).Status == "Completed" {
		t.Fatal("spent after loss of approval metadata")
	}
}

func TestCorrectionHostFallback(t *testing.T) {
	f := setupCorrections(t)
	f.Config.HostFallbackEnabled = true
	f.Config.PreferredHosts = []string{"files.test"}
	f.Queue.hostFallback = true
	alt := f.p.rows[0]
	alt.Host = "second"
	alt.URL = "https://second.test/other"
	f.p.rows = append(f.p.rows, alt)
	s := source(t, f.App)
	if len(s.Mirrors) != 1 || f.parses != 3 {
		t.Fatal(s, f.parses)
	}
	id, err := f.Queue.Add(t.Context(), s.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Queue.action(id, "approve", false, "1"); err != nil {
		t.Fatal(err)
	}
	f.Queue.provider = seasonProvider{f.p, func(file Source) (FileQuote, error) {
		if file.URL != alt.URL {
			return FileQuote{}, errFileUnavailable
		}
		if file.Filename != shiftedName {
			t.Fatal(file)
		}
		return FileQuote{Hash: "fixture", Charge: &file.Size}, nil
	}}
	f.Queue.Process(t.Context(), id)
	j := job(t, f.App, id)
	pinned, err := f.Store.Source(j.SourceID)
	if err != nil || pinned.URL != alt.URL || pinned.releaseName() != resolvedName || j.Status != "Completed" || f.p.resolves.Load() != 1 {
		t.Fatal(j, pinned, err)
	}
}
