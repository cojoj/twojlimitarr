package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestImportRetryAccess(t *testing.T) {
	f := newImportFixture(t)
	route := importsPath + "/" + f.id + "/retry/"
	f.Config.SearchKey, f.Config.DownloadKey = "search", "download"
	if w := transferRequest(f.App, "POST", route+"102", f.Config.APIKey); w.Code != 404 {
		t.Fatal(w.Code)
	}
	f.Config.ImportRetryEnabled = true
	for _, tc := range []struct {
		method, tail, key string
		status            int
	}{
		{"POST", "102", "", 401}, {"POST", "102", "search", 403}, {"POST", "102", "download", 403},
		{"GET", "102", f.Config.APIKey, 405}, {"POST", "0", f.Config.APIKey, 400}, {"POST", "102/103", f.Config.APIKey, 400},
		{"POST", "102?path=/private", f.Config.APIKey, 400}, {"POST", "102?apikey=" + f.Config.APIKey, "", 401},
	} {
		if w := transferRequest(f.App, tc.method, route+tc.tail, tc.key); w.Code != tc.status {
			t.Fatal(tc.tail, w.Code)
		}
	}
	if f.calls.Load() != 0 {
		t.Fatal("invalid request reached Arr")
	}
}

func TestImportRetry(t *testing.T) {
	for _, mode := range []string{
		"accepted", "response lost", "unrelated receipt", "different parse",
		"rejected", "tracking lost", "new queue row", "late import", "ignored",
		"cleanup", "file replaced", "history offline", "already imported", "probe failure",
	} {
		t.Run(mode, func(t *testing.T) {
			a, provider, _ := seasonFixture(t)
			id := seasonJob(t, a)
			commands := serveRetrySeason(t, a, id, mode)
			route := importsPath + "/" + id + "/retry/102"
			a.Config.ImportRetryEnabled = true
			a.Queue.Process(t.Context(), id)
			if mode == "probe failure" {
				a.Queue.validate = func(context.Context, string, string) error { return errors.New("private") }
			}
			retry := func() int {
				w := transferRequest(a, "POST", route, a.Config.APIKey)
				if strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), a.Queue.directory) {
					t.Error("upstream data in response")
				}
				return w.Code
			}
			status := retry()
			if mode == "accepted" || mode == "response lost" || mode == "unrelated receipt" {
				want := http.StatusBadGateway
				if mode == "accepted" {
					want = http.StatusAccepted
				}
				if status != want {
					t.Fatal(status)
				}
				reopenStore(t, a)
				if retry() != 409 || commands.Load() != 1 {
					t.Fatal("duplicate command after restart")
				}
				if r := refreshImport(t, a, id); r.Status != "partial" || !slices.Equal(r.RetryTargets, []int{102}) {
					t.Fatal(r)
				}
			} else if status != 409 || commands.Load() != 0 || len(job(t, a, id).Import.RetryTargets) != 0 {
				t.Fatal(status, commands.Load())
			}
			if provider.resolves.Load() != 3 {
				t.Error("new purchase")
			}
		})
	}
}

func serveRetrySeason(t *testing.T, a *App, id, mode string) *atomic.Int32 {
	t.Helper()
	folder, err := a.Queue.Folder(id)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, testName)
	var checked atomic.Bool
	var commands atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "fixture" || (r.Method == "POST") != (r.URL.Path == "/api/v3/command") {
			t.Error("wrong credentials or method")
		}
		switch r.URL.Path {
		case "/api/v3/queue":
			row := map[string]any{"id": 44, "downloadId": id, "seriesId": 1, "episodeId": 102, "downloadClient": "Adapter", "status": "completed", "trackedDownloadState": "importBlocked", "outputPath": folder}
			if checked.Load() {
				if mode == "tracking lost" {
					importPage(w, 1, 100, 0, []any{})
					return
				}
				if mode == "new queue row" {
					row["id"] = 45
				}
			}
			importPage(w, 1, 100, 1, []any{row})
		case "/api/v3/history":
			events := []any{importEvent(id, 101), importEvent(id, 103)}
			if mode == "already imported" || checked.Load() && mode == "late import" {
				events = append(events, importEvent(id, 102))
			}
			if checked.Load() && mode == "history offline" {
				http.Error(w, "private", 503)
				return
			}
			if mode == "ignored" {
				event := importEvent(id, 102)
				event["eventType"] = "downloadIgnored"
				events = append(events, event)
			}
			importPage(w, 1, 100, len(events), events)
		case "/api/v3/manualimport":
			ep := map[string]any{"id": 102, "seriesId": 1, "seasonNumber": 1, "episodeNumber": 2, "hasFile": false, "monitored": true}
			file := map[string]any{"path": path, "size": len(testData), "series": map[string]any{"id": 1, "tvdbId": 100, "monitored": true}, "episodes": []any{ep}, "rejections": []any{}}
			if r.URL.RawQuery == "downloadId="+id {
				file["downloadId"] = id
			} else {
				if q := r.URL.Query(); len(q) != 1 || q.Get("folder") != path {
					t.Error("expected one file")
				}
				checked.Store(true)
				switch mode {
				case "different parse":
					ep["id"] = 101
				case "rejected":
					file["rejections"] = []any{map[string]string{"reason": "private"}}
				case "cleanup":
					if err := a.Queue.Action(id, "delete", false); err != nil {
						t.Error(err)
					}
				case "file replaced":
					if err := os.Rename(path, path+".old"); err != nil {
						t.Error(err)
					}
					if err := os.WriteFile(path, []byte(testData), 0600); err != nil {
						t.Error(err)
					}
				}
			}
			json.NewEncoder(w).Encode([]any{file})
		case "/api/v3/command":
			commands.Add(1)
			var body map[string]string
			if !checked.Load() || json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 4 ||
				body["name"] != "DownloadedEpisodesScan" || body["downloadClientId"] != id ||
				body["path"] != path || body["importMode"] != "copy" {
				t.Error("invalid scan")
			}
			stored, err := a.Store.Job(id)
			if err != nil || stored.Import == nil || !slices.Equal(stored.Import.RetryTargets, []int{102}) {
				t.Error("command sent before recording retry")
			}
			if mode == "response lost" {
				http.Error(w, "private", 502)
				return
			}
			if mode == "unrelated receipt" {
				body["path"] = "/private/other.mkv"
			}
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]any{"name": "DownloadedEpisodesScan", "id": 9, "body": body})
		default:
			t.Error(r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	a.Queue.imports = importVerifiers(Config{SonarrURL: server.URL, SonarrKey: "fixture", SonarrImportClient: "Adapter"})
	return &commands
}

func TestImportRetryMovie(t *testing.T) {
	a, provider := standalone(t)
	a, _ = withRadarr(t, a)
	src := movieSource(t, a)
	id, err := a.Queue.Add(t.Context(), src.ID, false, "movies")
	if err != nil {
		t.Fatal(err)
	}
	folder, err := a.Queue.Folder(id)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, src.releaseName())
	var submitted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/queue":
			importPage(w, 1, 100, 1, []any{map[string]any{"id": 11, "movieId": 42, "downloadClient": "Adapter", "downloadId": id, "trackedDownloadState": "importBlocked", "status": "completed", "outputPath": folder}})
		case "/api/v3/history":
			importPage(w, 1, 100, 0, []any{})
		case "/api/v3/manualimport":
			file := map[string]any{"path": path, "size": src.Size, "movie": json.RawMessage(missingMovie), "rejections": []any{}}
			if r.URL.Query().Get("folder") != path {
				file["downloadId"] = id
			}
			json.NewEncoder(w).Encode([]any{file})
		case "/api/v3/command":
			var body map[string]string
			if submitted.Swap(true) || r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil ||
				body["name"] != "DownloadedMoviesScan" || body["downloadClientId"] != id || body["path"] != path || body["importMode"] != "copy" {
				t.Error("wrong movie scan")
			}
			json.NewEncoder(w).Encode(map[string]any{"name": body["name"], "id": 9, "body": body})
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer server.Close()
	a.Queue.imports = importVerifiers(Config{RadarrURL: server.URL, RadarrImportClient: "Adapter", RadarrKey: "fixture"})
	a.Config.ImportRetryEnabled = true
	a.Queue.Process(t.Context(), id)
	w := transferRequest(a, "POST", importsPath+"/"+id+"/retry/42", a.Config.APIKey)
	if w.Code != 202 || !submitted.Load() || !strings.Contains(w.Body.String(), `"command_id":9`) || provider.resolves.Load() != 1 {
		t.Fatal(w.Code, w.Body)
	}
}

func TestImportRetryConfiguration(t *testing.T) {
	var c Config
	t.Setenv("ARR_IMPORT_RETRY_ENABLED", "true")
	if c.loadFeatures() == nil {
		t.Fatal("enabled retries without import verification")
	}
	c.SonarrImportClient, c.SonarrURL = "Adapter", "http://sonarr.test"
	if err := c.loadFeatures(); err != nil || !c.ImportRetryEnabled {
		t.Fatal(err)
	}
}
