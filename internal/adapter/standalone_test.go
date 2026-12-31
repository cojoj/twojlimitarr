package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var standaloneFiles = []struct {
	name      string
	category  int
	directory string
}{
	{"Fixture.Game.NSW.xci", 1000, "console"},
	{"Fixture.Movie.2026.1080p.mkv", 2000, "movies"},
	{"Fixture.Album.flac", 3000, "audio"},
	{"Fixture.App.exe", 4000, "pc"},
	{"Fixture.Series.S01E02.1080p.mp4", 5040, "tv"},
	{"Fixture.XXX.mkv", 6000, "xxx"},
	{"Fixture.Book.epub", 7000, "books"},
	{"Fixture.Archive.zip", 8000, "other"},
}

func standalone(t *testing.T) (*App, *fakeProvider) {
	t.Helper()
	a, p, _ := fixture(t)
	a.Catalog, a.Queue.catalog = nil, nil
	p.rows = nil
	for _, f := range standaloneFiles {
		p.rows = append(p.rows, SearchRow{Filename: f.name, Size: int64(len(testData)), URL: "https://files.example.test/" + f.name})
	}
	return a, p
}

func TestStandaloneCategoriesAndFilters(t *testing.T) {
	a, p := standalone(t)
	ctx := context.Background()
	rows, err := a.Search(ctx, url.Values{"t": {"search"}, "q": {"Fixture"}})
	if err != nil || len(rows) != len(standaloneFiles) {
		t.Fatalf("search: %d %v", len(rows), err)
	}
	for _, f := range standaloneFiles {
		rows, err := a.Search(ctx, url.Values{"t": {"search"}, "q": {"Fixture"}, "cat": {fmt.Sprint(f.category / 1000 * 1000)}})
		if err != nil || len(rows) != 1 || rows[0].Filename != f.name || rows[0].CategoryID() != f.category {
			t.Fatalf("%s: %v %v", f.name, rows, err)
		}
	}
	rows, err = a.Search(ctx, url.Values{"t": {"search"}, "q": {"Fixture"}, "cat": {"2000,7000"}})
	if err != nil || len(rows) != 2 {
		t.Fatalf("multi-category: %v %v", rows, err)
	}
	rows, err = a.Search(ctx, url.Values{"t": {"search"}, "q": {"Fixture"}, "cat": {"5030"}})
	if err != nil || len(rows) != 0 {
		t.Fatal("subcategory must not match unrelated files")
	}
	if p.searches.Load() != 1 || p.resolves.Load() != 0 {
		t.Fatal("metadata cache failed or resolved a file")
	}
	jobs, _ := a.Store.Jobs()
	if len(jobs) != 0 {
		t.Fatal("search created jobs")
	}
	for _, raw := range []string{"../books", "0", "9000", "7000,", "-1"} {
		if _, err := a.Search(ctx, url.Values{"q": {"Fixture"}, "cat": {raw}}); err == nil {
			t.Fatalf("invalid category accepted: %q", raw)
		}
	}
	// An unavailable optional catalog must not affect ordinary Prowlarr searches.
	a.Catalog = &fakeCatalog{err: errors.New("offline")}
	if rows, err := a.Search(ctx, url.Values{"t": {"search"}, "q": {"Fixture"}}); err != nil || len(rows) != 8 {
		t.Fatal(err)
	}
}

func TestCategoryInferenceAndFilenameSafety(t *testing.T) {
	for _, test := range []struct {
		name     string
		category int
	}{
		{"unknown.bin", 8000}, {"archive.rar", 8000}, {"holiday.mp4", 8000}, {"Series.S01.pack.zip", 5000},
		{"App.Windows.zip", 4000}, {"Game.PS5.iso", 1000}, {"Book.pdf", 7000}, {"Book.m4b", 3000},
		{"Series_S01E02_1080p.mkv", 5040}, {"Fixture.Movie.2026.mkv", 2000},
	} {
		if got := classify(test.name); got != test.category {
			t.Errorf("%s: %d", test.name, got)
		}
	}
	for _, name := range []string{"", ".", "..", ".hidden", "../book.epub", "a/b.txt", `a\b.txt`, "stream:secret", "a\n.txt", " trailing.txt", "trailing.txt ", strings.Repeat("a", 241)} {
		if safeName(name) {
			t.Errorf("unsafe filename accepted: %q", name)
		}
	}
	for _, name := range []string{"book.epub", "app.exe", "archive.part01.rar", "notes.txt", "LICENSE"} {
		if !safeName(name) {
			t.Errorf("safe filename rejected: %s", name)
		}
	}
}

func TestOptionalArrSearchCapabilities(t *testing.T) {
	a, p := standalone(t)
	b, err := a.capabilities()
	if err != nil {
		t.Fatal(err)
	}
	var caps struct {
		Server struct {
			Title string `xml:"title,attr"`
		} `xml:"server"`
		TV struct {
			Params string `xml:"supportedParams,attr"`
		} `xml:"searching>tv-search"`
		Movie struct {
			Available string `xml:"available,attr"`
			Params    string `xml:"supportedParams,attr"`
		} `xml:"searching>movie-search"`
		Categories []struct {
			ID int `xml:"id,attr"`
		} `xml:"categories>category"`
	}
	if err = xml.Unmarshal(b, &caps); err != nil || caps.Server.Title != "TwojLimitarr" || len(caps.Categories) != 8 || strings.Contains(caps.TV.Params, "tvdbid") || caps.Movie.Available != "yes" || caps.Movie.Params != "q" {
		t.Fatalf("invalid capabilities: %s %v", b, err)
	}
	for _, key := range []string{"tvdbid", "imdbid", "tmdbid"} {
		if _, err := a.Search(context.Background(), url.Values{key: {"123"}}); err == nil {
			t.Fatalf("unsupported ID %s accepted", key)
		}
	}
	if p.searches.Load() != 0 {
		t.Fatal("unsupported ID search reached provider")
	}
	for _, query := range []url.Values{
		{"t": {"movie"}, "q": {"Fixture Movie"}, "year": {"2026"}},
		{"t": {"search"}, "q": {"Fixture Movie 2026"}, "cat": {"2000"}},
		{"t": {"tvsearch"}, "q": {"Fixture Series"}, "season": {"1"}, "ep": {"2"}},
	} {
		rows, err := a.Search(context.Background(), query)
		if err != nil || len(rows) != 1 {
			t.Fatalf("Arr title search: %v %v", rows, err)
		}
	}
	rows, err := a.Search(context.Background(), url.Values{"t": {"tvsearch"}, "q": {"Fixture Series"}, "season": {"1"}, "ep": {"3"}})
	if err != nil || len(rows) != 0 {
		t.Fatal("wrong episode returned")
	}
}

func apiRequest(t *testing.T, client *http.Client, base, key, path string, body io.Reader, contentType string) []byte {
	t.Helper()
	method := "GET"
	if body != nil {
		method = "POST"
	}
	req, err := http.NewRequest(method, base+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", key)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("API response %d %v", resp.StatusCode, err)
	}
	return b
}

func TestStandaloneProwlarrDownloadLifecycle(t *testing.T) {
	a, _ := standalone(t)
	server := httptest.NewServer(a)
	defer server.Close()
	a.Config.PublicURL = server.URL
	get := func(path string) []byte {
		return apiRequest(t, server.Client(), server.URL, a.Config.APIKey, path, nil, "")
	}
	feed := get("/newznab/api?t=search&q=Fixture")
	var results struct {
		Items []struct {
			Title string      `xml:"title"`
			Link  string      `xml:"link"`
			Attrs []attribute `xml:"attr"`
		} `xml:"channel>item"`
	}
	if err := xml.Unmarshal(feed, &results); err != nil || len(results.Items) != 8 {
		t.Fatalf("feed: %s %v", feed, err)
	}
	for _, item := range results.Items {
		t.Run(item.Title, func(t *testing.T) {
			get := func(path string) []byte {
				return apiRequest(t, server.Client(), server.URL, a.Config.APIKey, path, nil, "")
			}
			u, _ := url.Parse(item.Link)
			ticket := get(u.RequestURI())
			var upload bytes.Buffer
			w := multipart.NewWriter(&upload)
			w.WriteField("cat", "*")
			w.WriteField("priority", "-2")
			part, _ := w.CreateFormFile("name", "fixture.nzb")
			part.Write(ticket)
			w.Close()
			b := apiRequest(t, server.Client(), server.URL, a.Config.APIKey, "/api?mode=addfile", &upload, w.FormDataContentType())
			var added struct {
				Status bool     `json:"status"`
				IDs    []string `json:"nzo_ids"`
			}
			if err := json.Unmarshal(b, &added); err != nil || !added.Status || len(added.IDs) != 1 {
				t.Fatalf("upload: %s %v", b, err)
			}
			id := added.IDs[0]
			if j := job(t, a, id); j.Status != "Paused" || j.DownloadCategory() != categoryDirectory(classify(item.Title)) {
				t.Fatal(j)
			}
			get("/api?mode=queue&name=resume&value=" + id)
			a.Queue.Process(context.Background(), id)
			if j := job(t, a, id); j.Status != "Completed" {
				t.Fatal(j)
			}
			folder, err := a.Queue.Folder(id)
			if err != nil {
				t.Fatal(err)
			}
			b, err = os.ReadFile(filepath.Join(folder, item.Title))
			if err != nil || !bytes.Equal(b, testData) {
				t.Fatal("file bytes changed", err)
			}
			cat := categoryDirectory(classify(item.Title))
			history := get("/api?mode=history&cat=" + cat)
			if !bytes.Contains(history, []byte(id)) || !bytes.Contains(history, []byte(folder)) {
				t.Fatalf("history: %s", history)
			}
			get("/api?mode=history&name=delete&del_files=1&value=" + id)
			if _, err := os.Stat(folder); !os.IsNotExist(err) {
				t.Fatal("job files not removed", err)
			}
		})
	}
}

func TestStandaloneDedupCategoryPersistenceAndLegacyState(t *testing.T) {
	a, _ := standalone(t)
	rows, err := a.Search(context.Background(), url.Values{"q": {"Fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, src := range rows {
		id, err := a.Queue.Add(context.Background(), src.ID, true, "")
		if err != nil {
			t.Fatal(err)
		}
		ids[id] = true
		duplicate, err := a.Queue.Add(context.Background(), src.ID, false, "other")
		if err != nil || duplicate != id {
			t.Fatal("duplicate file queued", err)
		}
	}
	if len(ids) != 8 {
		t.Fatal("unrelated files collided")
	}
	// Reopen the actual fixture database, retaining category and pause state.
	var dbPath string
	if err := a.Store.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&dbPath); err != nil {
		t.Fatal(err)
	}
	a.Store.Close()
	s, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	jobs, err := s.Jobs()
	if err != nil || len(jobs) != 8 {
		t.Fatal(err)
	}
	for _, j := range jobs {
		if !validDownloadCategory(j.DownloadCategory()) || j.Status != "Paused" {
			t.Fatal(j)
		}
	}
	// Version-one JSON had neither Source.Category nor Job.Category.
	legacy := Source{Filename: testName, Size: int64(len(testData)), URL: "https://files.example.test/legacy", SeriesID: 7, Season: 1, Episode: 2}
	legacy, err = s.SaveSource(legacy)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.Add(legacy, true, "")
	if err != nil {
		t.Fatal(err)
	}
	s.Mutate(id, func(j *Job) error { j.Category = ""; return nil })
	if _, err = s.db.Exec("ALTER TABLE sources DROP COLUMN seen; ALTER TABLE jobs DROP COLUMN updated; ALTER TABLE releases DROP COLUMN last_seen; PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	j, err := s.Job(id)
	if err != nil || j.DownloadCategory() != "tv" || j.EpisodeKey != "7:1:2" {
		t.Fatal(j, err)
	}
	var version int
	s.db.QueryRow("PRAGMA user_version").Scan(&version)
	if version != 11 {
		t.Fatal("schema version not upgraded")
	}
}

func TestStandaloneLocalAddURLAndCategoryOverride(t *testing.T) {
	a, _ := standalone(t)
	rows, _ := a.Search(context.Background(), url.Values{"q": {"Fixture"}, "cat": {"7000"}})
	u := a.resultLink(rows[0].ID)
	server := httptest.NewServer(a)
	defer server.Close()
	p := url.Values{"mode": {"addurl"}, "name": {u}, "cat": {"other"}, "priority": {"-2"}}
	b := apiRequest(t, server.Client(), server.URL, a.Config.APIKey, "/api", strings.NewReader(p.Encode()), "application/x-www-form-urlencoded")
	var response struct {
		Status bool
		IDs    []string `json:"nzo_ids"`
	}
	json.Unmarshal(b, &response)
	if !response.Status || len(response.IDs) != 1 || job(t, a, response.IDs[0]).DownloadCategory() != "other" {
		t.Fatalf("addurl: %s", b)
	}
	for _, raw := range []string{"https://evil.test/x", "http://127.0.0.1/private", strings.Replace(u, "/newznab/api", "/other", 1), strings.Replace(u, "sig=", "sig=wrong", 1)} {
		if _, err := a.referenceURL(raw); err == nil {
			t.Fatal("unsafe URL accepted")
		}
	}
	for _, cat := range []string{"../other", "/tmp", "tv/../../outside", "arbitrary"} {
		if _, err := a.Queue.Add(context.Background(), rows[0].ID, false, cat); err == nil {
			t.Fatal("unsafe category accepted")
		}
	}
}

func TestSABEmptyPostUsesQueryParameters(t *testing.T) {
	a, _ := standalone(t)
	rows, err := a.Search(context.Background(), url.Values{"q": {"Fixture"}, "cat": {"7000"}})
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	ref := a.resultLink(rows[0].ID)
	params := url.Values{"mode": {"addurl"}, "name": {ref}, "cat": {"books"}, "priority": {"-2"}, "apikey": {a.Config.APIKey}}
	request := func(body io.Reader) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api?"+params.Encode(), body)
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		return w
	}
	// Prowlarr's redirected grabs POST parameters in the URL with no Content-Type or body.
	w := request(nil)
	var result struct {
		Status bool
		IDs    []string `json:"nzo_ids"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || !result.Status || len(result.IDs) != 1 {
		t.Fatalf("empty POST: %s %v", w.Body, err)
	}
	if j := job(t, a, result.IDs[0]); j.Status != "Paused" || j.DownloadCategory() != "books" {
		t.Fatal(j)
	}
	if w := request(strings.NewReader("untyped payload")); !strings.Contains(w.Body.String(), "unsupported request body") {
		t.Fatal("untyped non-empty body accepted")
	}
	params.Set("mode", "addfile")
	if w := request(nil); !strings.Contains(w.Body.String(), "not a valid TwojLimitarr reference") {
		t.Fatal("empty reference upload accepted")
	}
	params.Del("apikey")
	if w := request(nil); w.Code != http.StatusUnauthorized {
		t.Fatal("empty POST bypassed authentication")
	}
}

func TestStandaloneConfigurationWithoutArr(t *testing.T) {
	for _, key := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY"} {
		t.Setenv(key, strings.Repeat("fixture-", 8))
		t.Setenv(key+"_FILE", "")
	}
	for _, key := range []string{"TMDB_ACCESS_TOKEN", "TMDB_ACCESS_TOKEN_FILE", "SONARR_URL", "SONARR_API_KEY", "SONARR_API_KEY_FILE", "RADARR_URL", "RADARR_API_KEY", "RADARR_API_KEY_FILE", "RSS_ENABLED", "RSS_SINCE", "DOWNLOADS_ENABLED", "PUBLIC_URL", "LISTEN_ADDR"} {
		t.Setenv(key, "")
	}
	if c, err := LoadConfig(); err != nil || c.SonarrURL != "" || c.SonarrKey != "" {
		t.Fatal("standalone requires Sonarr", err)
	}
	t.Setenv("TMDB_ACCESS_TOKEN", "fixture-token")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("TMDB token accepted without Sonarr")
	}
	t.Setenv("TMDB_ACCESS_TOKEN", "")
	t.Setenv("RSS_ENABLED", "true")
	t.Setenv("RSS_SINCE", "2025-01-01T00:00:00Z")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("RSS without catalog accepted")
	}
	t.Setenv("RSS_ENABLED", "")
	t.Setenv("SONARR_URL", "http://sonarr.test:8989")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("partial Sonarr configuration accepted")
	}
	t.Setenv("SONARR_API_KEY", "fixture-key")
	if _, err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMDB_ACCESS_TOKEN", "fixture-key")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("Sonarr key reused for TMDB")
	}
	path := filepath.Join(t.TempDir(), "tmdb-token")
	if err := os.WriteFile(path, []byte("fixture-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMDB_ACCESS_TOKEN_FILE", path)
	t.Setenv("TMDB_ACCESS_TOKEN", "")
	if c, err := LoadConfig(); err != nil || c.TMDBToken != "fixture-token" {
		t.Fatal("TMDB token file ignored", err)
	}
}

func TestStandaloneTransferValidation(t *testing.T) {
	for _, tc := range []struct {
		name, contentType string
		data              []byte
		size              int64
		ok                bool
	}{
		{"notes.txt", "text/plain", []byte("fixture notes"), 13, true},
		{"data.json", "application/json", []byte(`{"fixture":true}`), 16, true},
		{"archive.zip", "text/html", []byte("<html>error"), 11, false},
		{"archive.zip", "application/json", []byte(`{"error":true}`), 14, false},
		{"archive.zip", "application/octet-stream", []byte("short"), 100, false},
		{"archive.zip", "application/octet-stream", []byte("too long"), 3, false},
	} {
		t.Run(tc.name+tc.contentType+fmt.Sprint(tc.size), func(t *testing.T) {
			a, p := standalone(t)
			p.rows = []SearchRow{{Filename: tc.name, Size: tc.size, URL: "https://files.example.test/fixture"}}
			a.Queue.validate = func(context.Context, string, string) error {
				t.Error("non-media passed to ffprobe")
				return errors.New("unexpected probe")
			}
			a.Queue.client = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
				return responseFor(tc.data, 200, map[string]string{"Content-Type": tc.contentType}), nil
			})}
			rows, err := a.Search(context.Background(), url.Values{"q": {"fixture"}})
			if err != nil || len(rows) != 1 {
				t.Fatal(rows, err)
			}
			id, err := a.Queue.Add(context.Background(), rows[0].ID, false, "")
			if err != nil {
				t.Fatal(err)
			}
			a.Queue.Process(context.Background(), id)
			if (job(t, a, id).Status == "Completed") != tc.ok {
				t.Fatal(job(t, a, id))
			}
		})
	}
}

func TestMediaValidationIsOptional(t *testing.T) {
	a, p, _ := fixture(t)
	q, err := NewQueue(a.Store, p, nil, t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	q.freeSpace = a.Queue.freeSpace
	// The body is not media; without ffprobe only the transfer checks apply.
	q.client = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { return responseFor(testData, 200, nil), nil })}
	rows, err := a.Search(context.Background(), url.Values{"q": {"fixture"}})
	if err != nil || len(rows) != 1 || !videoFile(rows[0].Filename) {
		t.Fatal(rows, err)
	}
	id, err := q.Add(context.Background(), rows[0].ID, false, "")
	if err != nil {
		t.Fatal(err)
	}
	q.Process(context.Background(), id)
	if j := job(t, a, id); j.Status != "Completed" {
		t.Fatal(j)
	}
	t.Setenv("FFPROBE_PATH", "")
	for _, key := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY"} {
		t.Setenv(key, strings.Repeat("fixture-", 8))
		t.Setenv(key+"_FILE", "")
	}
	for _, key := range []string{"TMDB_ACCESS_TOKEN", "TMDB_ACCESS_TOKEN_FILE", "SONARR_URL", "SONARR_API_KEY", "SONARR_API_KEY_FILE", "RADARR_URL", "RADARR_API_KEY", "RADARR_API_KEY_FILE", "RSS_ENABLED", "DOWNLOADS_ENABLED", "PUBLIC_URL", "LISTEN_ADDR"} {
		t.Setenv(key, "")
	}
	if c, err := LoadConfig(); err != nil || c.FFprobe != "" {
		t.Fatal("media validation must be opt-in", c.FFprobe, err)
	}
}

func TestAudioProbeRequiresAudioAndPositiveDuration(t *testing.T) {
	for _, tc := range []struct {
		kind, duration string
		ok             bool
	}{{"audio", "12.5", true}, {"video", "12.5", false}, {"audio", "0", false}} {
		bin := filepath.Join(t.TempDir(), "probe")
		body := fmt.Sprintf("#!/bin/sh\nprintf '%%s' '{\"streams\":[{\"codec_type\":\"%s\"}],\"format\":{\"duration\":\"%s\"}}'\n", tc.kind, tc.duration)
		if err := os.WriteFile(bin, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		if err := validateMedia(exec.CommandContext(context.Background(), bin), "fixture.flac"); (err == nil) != tc.ok {
			t.Fatal(tc, err)
		}
	}
}

func TestStandaloneFeedPaginationAndConnectionTests(t *testing.T) {
	a, _ := standalone(t)
	server := httptest.NewServer(a)
	defer server.Close()
	get := func(path string) []byte {
		return apiRequest(t, server.Client(), server.URL, a.Config.APIKey, path, nil, "")
	}
	var feed struct {
		Items []struct {
			GUID  string      `xml:"guid"`
			Attrs []attribute `xml:"attr"`
		} `xml:"channel>item"`
	}
	var page struct {
		Response struct {
			Offset int `xml:"offset,attr"`
			Total  int `xml:"total,attr"`
		} `xml:"channel>response"`
		Items []struct{} `xml:"channel>item"`
	}
	if err := xml.Unmarshal(get("/newznab/api?t=search&q=Fixture&offset=2&limit=3"), &page); err != nil || len(page.Items) != 3 || page.Response.Offset != 2 || page.Response.Total != 8 {
		t.Fatal(page, err)
	}
	for _, cat := range []string{"2000", "5000", "7000"} {
		feed.Items = nil
		if err := xml.Unmarshal(get("/newznab/api?t=search&cat="+cat), &feed); err != nil || len(feed.Items) != 1 {
			t.Fatal(err)
		}
		if feed.Items[0].GUID != "test-not-downloadable" || feed.Items[0].Attrs[0].Value != cat {
			t.Fatal(feed.Items)
		}
	}
	var cats struct {
		Categories []string `json:"categories"`
	}
	if err := json.Unmarshal(get("/api?mode=get_cats"), &cats); err != nil || len(cats.Categories) != 9 || cats.Categories[0] != "*" {
		t.Fatal(cats, err)
	}
}

func TestManagedAndStandaloneDuplicateFile(t *testing.T) {
	a, _, _ := fixture(t)
	managed := source(t, a)
	rows, err := a.Search(context.Background(), url.Values{"t": {"search"}, "q": {"Fixture"}})
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	first, err := a.Queue.Add(context.Background(), managed.ID, true, "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.Queue.Add(context.Background(), rows[0].ID, true, "")
	if err != nil || first != second {
		t.Fatal("same file queued through both search paths", err)
	}
	a.Queue.catalog = nil
	a.Store.Mutate(first, func(j *Job) error { j.Status = "Queued"; return nil })
	a.Queue.Process(context.Background(), first)
	if job(t, a, first).Status != "Failed" {
		t.Fatal("managed job lost Sonarr protection")
	}
}
