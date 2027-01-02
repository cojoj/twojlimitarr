package adapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestImportConfiguration(t *testing.T) {
	for _, key := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY"} {
		t.Setenv(key, strings.Repeat("test-", 8))
	}
	for _, app := range []string{"SONARR", "RADARR"} {
		t.Run(app, func(t *testing.T) {
			name := app + "_IMPORT_CLIENT_NAME"
			t.Setenv(name, "")
			c, err := LoadConfig()
			if err != nil || len(importVerifiers(c)) != 0 {
				t.Fatal(err)
			}
			t.Setenv(name, "My client")
			if _, err := LoadConfig(); err == nil {
				t.Fatal("enabled without library")
			}
			t.Setenv(app+"_URL", "http://arr.test")
			t.Setenv(app+"_API_KEY", "fixture")
			c, err = LoadConfig()
			if err != nil || len(importVerifiers(c)) != 1 {
				t.Fatal(err)
			}
			t.Setenv(name, " ")
			if _, err := LoadConfig(); err == nil {
				t.Fatal("empty client accepted")
			}
		})
	}
}

func importPage(w http.ResponseWriter, page, size, total int, rows any) {
	json.NewEncoder(w).Encode(map[string]any{"page": page, "pageSize": size, "totalRecords": total, "records": rows})
}
func importEvent(id string, episode int) map[string]any {
	return map[string]any{"id": episode, "downloadId": id, "eventType": "downloadFolderImported", "episodeId": episode, "seriesId": 1, "data": map[string]string{"downloadClientName": "Adapter", "fileId": strconv.Itoa(episode + 10), "importedPath": "/private/media"}}
}
func refreshImport(t *testing.T, a *App, id string) importReport {
	t.Helper()
	w := transferRequest(a, "POST", importsPath+"/"+id+"/refresh", a.Config.APIKey)
	var r importReport
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil || strings.Contains(w.Body.String(), "private") || r.JobID != id {
		t.Fatal(w.Code, w.Body)
	}
	return r
}

func TestImportPackAfterCleanup(t *testing.T) {
	a, p, _ := seasonFixture(t)
	var stage atomic.Int32
	id := seasonJob(t, a)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("X-Api-Key") != "fixture" || strings.Contains(r.URL.RawQuery, "fixture") {
			t.Error("wrong credentials or method")
		}
		q := r.URL.Query()
		if stage.Load() == 1 {
			http.Error(w, "private error", 503)
			return
		}
		switch r.URL.Path {
		case "/base/api/v3/queue":
			if q.Get("includeUnknownSeriesItems") != "true" {
				t.Error("missing unknown entries")
			}
			importPage(w, 1, 100, 1, []any{map[string]any{"downloadId": id, "downloadClient": "Adapter", "seriesId": 1, "episodeId": 102, "trackedDownloadState": "importBlocked", "statusMessages": []any{map[string]any{"title": "private", "messages": []string{"private", "No audio tracks detected"}}}}})
		case "/base/api/v3/history":
			if q.Get("downloadId") != id {
				t.Error("history not scoped")
			}
			rows := []any{importEvent(id, 103), importEvent("unrelated", 102), importEvent(id, 103), importEvent(id, 101)}
			if stage.Load() == 2 {
				rows = []any{importEvent(id, 102)}
			}
			page, _ := strconv.Atoi(q.Get("page"))
			importPage(w, page, 2, len(rows), rows[(page-1)*2:min(page*2, len(rows))])
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	q := a.Queue
	q.imports = importVerifiers(Config{SonarrURL: server.URL + "/base", SonarrKey: "fixture", SonarrImportClient: "Adapter"})
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Completed" || j.Import == nil {
		t.Fatal(j)
	}
	if err := q.Action(id, "delete", false); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
	if err := a.pollImports(t.Context(), "sonarr", q.imports["sonarr"]); err != nil {
		t.Fatal(err)
	}
	w := transferRequest(a, "GET", importsPath+"?job_id="+id, a.Config.APIKey)
	var list struct{ Imports []importReport }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Imports) != 1 || strings.Contains(w.Body.String(), "private") {
		t.Fatal(w.Code, w.Body)
	}
	partial := list.Imports[0]
	if partial.Status != "partial" || partial.Confirmed != 2 || partial.Expected != 3 || !slices.Equal(partial.Missing, []int{102}) || partial.Issue != "import_blocked" || partial.Diagnostic != "no_audio" || !strings.Contains(partial.Action, "audio") {
		t.Fatal(partial)
	}
	stage.Store(1)
	if r := refreshImport(t, a, id); r.Status != "partial" || r.CheckError != "history_unavailable" || r.Confirmed != 2 {
		t.Fatal(r)
	}
	reopenStore(t, a)
	stage.Store(2)
	if r := refreshImport(t, a, id); r.Status != "imported" || r.Confirmed != 3 || len(r.Missing) != 0 || !r.Next.IsZero() || r.CheckError != "" {
		t.Fatal(r)
	}
	if p.resolves.Load() != 3 || job(t, a, id).Status != "Deleted" {
		t.Fatal("verification repeated purchase or restored job")
	}
	historyFor(t, a, "?job_id="+id, 3)
	if err := a.Store.prune(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if w := transferRequest(a, "GET", importsPath, a.Config.APIKey); !strings.Contains(w.Body.String(), `"imports":[]`) {
		t.Fatal(w.Body)
	}
}

func TestImportRadarr(t *testing.T) {
	a, p := standalone(t)
	a, _ = withRadarr(t, a)
	id, err := a.Queue.Add(t.Context(), movieSource(t, a).ID, false, "movies")
	if err != nil {
		t.Fatal(err)
	}
	var mode atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("X-Api-Key") != "radarr" {
			t.Error("unexpected request")
		}
		if r.URL.Path == "/api/v3/queue" {
			if r.URL.Query().Get("includeUnknownMovieItems") != "true" {
				t.Error("missing queue flag")
			}
			importPage(w, 1, 100, 0, []any{})
			return
		}
		if r.URL.Path != "/api/v3/history" || r.URL.Query().Get("downloadId") != id {
			t.Error("wrong history")
		}
		event := map[string]any{"eventType": "downloadFolderImported", "movieId": 42, "downloadId": id, "data": map[string]any{"fileId": 77, "downloadClientName": "Adapter"}}
		switch mode.Load() {
		case 0:
			event["downloadId"] = strings.ToLower(id)
		case 1:
			event["movieId"] = 99
		case 2:
			event["data"] = map[string]any{"fileId": "77", "downloadClientName": "Other"}
		case 3:
			event["data"] = map[string]any{"downloadClientName": "Adapter"}
		case 5:
			importPage(w, 1, 100, 0, []any{})
			return
		}
		importPage(w, 1, 100, 1, []any{event})
	}))
	defer server.Close()
	a.Queue.imports = importVerifiers(Config{RadarrURL: server.URL, RadarrImportClient: "Adapter", RadarrKey: "radarr"})
	a.Queue.Process(t.Context(), id)
	for i, status := range []string{"pending", "unverified", "unverified", "unverified", "imported", "imported"} {
		mode.Store(int32(i))
		r := refreshImport(t, a, id)
		if r.Status != status || r.MovieID != 42 || r.Library != "radarr" || r.Expected != 1 || (i >= 4 && (r.Confirmed != 1 || r.Matches[0].File != 77)) {
			t.Fatal(i, r)
		}
	}
	if p.resolves.Load() != 1 || job(t, a, id).Status != "Completed" {
		t.Fatal("SAB completion changed")
	}
}

func TestImportAccess(t *testing.T) {
	a, _, _ := fixture(t)
	if w := transferRequest(a, "GET", importsPath, a.Config.APIKey); w.Code != 404 {
		t.Fatal(w.Code)
	}
	a.Queue.imports = importVerifiers(Config{SonarrURL: "http://example.invalid", SonarrImportClient: "Adapter"})
	a.Config.SearchKey, a.Config.DownloadKey = "search", "download"
	id := "SABnzbd_nzo_" + strings.Repeat("0", 32)
	for _, tc := range []struct{ method, path string }{
		{"GET", importsPath},
		{"POST", importsPath + "/" + id + "/refresh"},
		{"POST", importsPath + "/" + id + "/preview"},
	} {
		for _, key := range []string{"", "search", "download"} {
			w := transferRequest(a, tc.method, tc.path, key)
			if key == "" && w.Code != 401 || key != "" && w.Code != 403 {
				t.Fatal(tc, w.Code)
			}
		}
		if w := transferRequest(a, tc.method, tc.path+"?apikey="+a.Config.APIKey, ""); w.Code != 401 {
			t.Fatal(w.Code)
		}
	}
	for _, bad := range []string{"limit=0", "limit=101", "offset=-1", "job_id=x", "limit=1&limit=2", "x=y", "offset=%zz"} {
		if w := transferRequest(a, "GET", importsPath+"?"+bad, a.Config.APIKey); w.Code != 400 {
			t.Fatal(bad, w.Code)
		}
	}
	if w := transferRequest(a, "POST", importsPath+"/"+id+"/refresh", a.Config.APIKey); w.Code != 404 {
		t.Fatal(w.Code)
	}
}

func TestImportRefreshRacesCleanup(t *testing.T) {
	a, _, _ := seasonFixture(t)
	id := seasonJob(t, a)
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/history") {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			importPage(w, 1, 100, 1, []any{importEvent(id, 101)})
		} else {
			importPage(w, 1, 100, 0, []any{})
		}
	}))
	defer server.Close()
	a.Queue.imports = importVerifiers(Config{SonarrURL: server.URL, SonarrImportClient: "Adapter"})
	a.Queue.Process(t.Context(), id)
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() { done <- a.pollImports(ctx, "sonarr", a.Queue.imports["sonarr"]) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatal("poll ended early", err)
	case <-ctx.Done():
		t.Fatal("no poll")
	}
	if w := transferRequest(a, "POST", importsPath+"/"+id+"/refresh", a.Config.APIKey); w.Code != 429 {
		t.Fatal(w.Code)
	}
	if err := a.Queue.Action(id, "delete", false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.db.Exec("UPDATE jobs SET updated=1 WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if j := job(t, a, id); !j.Archived || j.Status != "Deleted" || len(j.Import.Matches) != 1 {
		t.Fatal(j)
	}
	if err := a.Store.prune(time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.Job(id); err == nil {
		t.Fatalf("poll extended retention for %s", id)
	}
}

func TestImportEvidence(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct{ name, state, status, issue string }{
		{"waiting", "importPending", "delayed", "import_pending"},
		{"importing", "importing", "delayed", "import_pending"},
		{"queue alone", "imported", "delayed", ""},
		{"blocked", "importBlocked", "blocked", "import_blocked"},
		{"failed", "failedPending", "failed", "download_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := importRecord{Library: "sonarr", JobID: "job", SeriesID: 1, EpisodeIDs: []int{101}, Completed: now.Add(-30 * time.Hour)}
			x := arrItem{SeriesID: 1, EpisodeID: 101, DownloadID: "job", DownloadClient: "Adapter", TrackedDownloadState: tc.state}
			r.observe(nil, []arrItem{x}, "Adapter")
			if report := r.report(now); report.Status != tc.status || report.Issue != tc.issue || report.Confirmed != 0 || report.Action == "" {
				t.Fatal(report)
			}
			event := x
			event.EventType = "downloadFolderImported"
			event.Data.DownloadClientName = "Adapter"
			event.Data.FileID = "321"
			r.observe([]arrItem{event}, []arrItem{x}, "Adapter")
			if r.report(now).Status != "imported" {
				t.Fatal("stale queue overrode an import")
			}
			event.Data.FileID = "567"
			r.observe([]arrItem{event}, nil, "Adapter")
			r.observe(nil, nil, "Adapter")
			if report := r.report(now); report.Status != "unverified" || report.Matches[0].File != 321 {
				t.Fatal(report)
			}
		})
	}
}

func TestImportIdentityConflict(t *testing.T) {
	for _, wrong := range []arrItem{
		{DownloadID: "job", SeriesID: 2, EpisodeID: 101, DownloadClient: "Adapter"},
		{DownloadID: "job", SeriesID: 1, EpisodeID: 102, DownloadClient: "Adapter"},
		{DownloadID: "job", SeriesID: 1, EpisodeID: 101, DownloadClient: "Other"},
	} {
		r := importRecord{Library: "sonarr", JobID: "job", SeriesID: 1, EpisodeIDs: []int{101}}
		imported := arrItem{DownloadID: "job", SeriesID: 1, EpisodeID: 101, EventType: "downloadFolderImported"}
		imported.Data.DownloadClientName = "Adapter"
		imported.Data.FileID = "12"
		r.observe([]arrItem{imported}, []arrItem{wrong}, "Adapter")
		if r.Issue != "identity_conflict" || len(r.Matches) != 0 {
			t.Fatal(r)
		}
	}
}

func TestImportTargets(t *testing.T) {
	q := Queue{imports: importVerifiers(Config{SonarrURL: "http://example.test", SonarrImportClient: "Adapter"})}
	parts := make([]SearchRow, 3)
	for _, src := range []Source{{}, {MovieID: 1}, {SeriesID: 1}, {SeriesID: 1, SeasonPack: true, Parts: parts}} {
		if r := q.importTarget(Job{}, src); r != nil {
			t.Fatal("accepted incomplete or disabled target", r)
		}
	}
	for _, src := range []Source{
		{SeriesID: 1, SonarrEpisodeID: 101, Parts: parts},
		{SeriesID: 1, VerifiedEpisode: episodeMatch{ID: 101}},
		{SeriesID: 1, Upgrade: upgradeTarget{EpisodeID: 101}},
	} {
		if r := q.importTarget(Job{}, src); r == nil || !slices.Equal(r.targets(), []int{101}) {
			t.Fatal(r)
		}
	}
	ids := []int{103, 101, 102}
	variant := Source{SeriesID: 1, SeasonPack: true, Parts: parts, Variant: &seasonMatch{Episodes: ids}}
	if r := q.importTarget(Job{}, variant); r == nil || !slices.Equal(r.targets(), ids) {
		t.Fatal(r)
	}
}

func TestImportIncompletePage(t *testing.T) {
	var mode atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/queue" {
			http.Error(w, "private", 500)
			return
		}
		switch mode.Load() {
		case 0:
			importPage(w, 1, 1, 2, []any{importEvent("job", 101)})
		case 1:
			importPage(w, 1, 100, 0, []any{})
		case 2:
			importPage(w, 1, 100, 1, []any{importEvent("job", 101)})
		}
	}))
	defer server.Close()
	v := importVerifiers(Config{SonarrURL: server.URL, SonarrImportClient: "Adapter"})["sonarr"]
	r := importRecord{JobID: "job", Library: "sonarr", SeriesID: 1, EpisodeIDs: []int{101}, Completed: time.Now().Add(-30 * time.Hour)}
	r.observe(nil, []arrItem{{DownloadID: "job", SeriesID: 1, EpisodeID: 101, DownloadClient: "Adapter", TrackedDownloadState: "importBlocked"}}, "Adapter")
	for i, want := range []string{"history_unavailable", "queue_unavailable", ""} {
		mode.Store(int32(i))
		queue, err := v.queue(t.Context(), "sonarr")
		v.check(t.Context(), &r, queue, err)
		if r.CheckError != want {
			t.Fatal(r)
		}
		if i < 2 && (r.complete() || r.Issue != "import_blocked" || r.Next.Sub(r.Checked) != time.Hour) {
			t.Fatal(r)
		}
	}
	if !r.complete() || !r.Next.IsZero() {
		t.Fatal(r)
	}
}
