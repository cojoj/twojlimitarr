package adapter

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func previewImport(t *testing.T, a *App, id string) importPreview {
	t.Helper()
	w := transferRequest(a, "POST", importsPath+"/"+id+"/preview", a.Config.APIKey)
	var p importPreview
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.JobID != id ||
		strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), a.Queue.directory) {
		t.Fatal(w.Code, w.Body)
	}
	return p
}

func TestImportPreviewSeason(t *testing.T) {
	a, provider, _ := seasonFixture(t)
	id := seasonJob(t, a)
	folder, err := a.Queue.Folder(id)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, testName)
	var mode atomic.Value
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("X-Api-Key") != "fixture" {
			t.Error("unexpected request")
		}
		switch r.URL.Path {
		case "/api/v3/queue":
			row := map[string]any{"downloadId": id, "downloadClient": "Adapter", "seriesId": 1, "episodeId": 102, "trackedDownloadState": "importBlocked"}
			switch mode.Load() {
			case "other target":
				row["episodeId"] = 101
			case "other client":
				row["downloadClient"] = "Other"
			case "importing":
				row["trackedDownloadState"] = "importing"
			case "untracked":
				importPage(w, 1, 100, 0, []any{})
				return
			}
			importPage(w, 1, 100, 1, []any{row})
		case "/api/v3/history":
			if mode.Load() == "offline" {
				http.Error(w, "private", 503)
				return
			}
			events := []any{importEvent(id, 101), importEvent(id, 103)}
			if mode.Load() == "failed" {
				event := importEvent(id, 102)
				event["eventType"] = "downloadFailed"
				events = append(events, event)
			}
			importPage(w, 1, 100, len(events), events)
		case "/api/v3/manualimport":
			reads.Add(1)
			if r.URL.RawQuery != "downloadId="+id {
				t.Error("unscoped preview")
			}
			ep := map[string]any{"id": 102, "seriesId": 1, "seasonNumber": 1, "episodeNumber": 2, "hasFile": false, "monitored": true}
			file := map[string]any{"downloadId": id, "path": path, "size": len(testData), "series": map[string]any{"id": 1, "tvdbId": 100, "monitored": true}, "episodes": []any{ep}, "rejections": []any{}}
			files := []any{file}
			switch mode.Load() {
			case "duplicate":
				files = append(files, file)
			case "different job":
				file["downloadId"] = "other"
			case "wrong file":
				file["path"] = path + ".private"
			case "wrong size":
				file["size"] = 1
			case "wrong episode":
				ep["id"] = 101
			case "multi episode":
				file["episodes"] = []any{ep, ep}
			case "file exists":
				ep["hasFile"] = true
			case "rejected":
				file["rejections"] = []any{map[string]string{"reason": "private"}}
			case "incomplete":
				delete(file, "rejections")
			case "unavailable":
				http.Error(w, "private", 503)
				return
			case "cleanup":
				if err := a.Queue.Action(id, "delete", false); err != nil {
					t.Error(err)
				}
			}
			json.NewEncoder(w).Encode(files)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer server.Close()
	a.Queue.imports = importVerifiers(Config{SonarrURL: server.URL, SonarrKey: "fixture", SonarrImportClient: "Adapter"})
	a.Queue.Process(t.Context(), id)
	mode.Store("valid")
	if p := refreshImport(t, a, id); p.Status != "partial" || reads.Load() != 0 {
		t.Fatal(p)
	}
	for _, name := range []string{"offline", "other client", "importing", "untracked"} {
		mode.Store(name)
		if p := previewImport(t, a, id); len(p.Candidates) != 0 || reads.Load() != 0 {
			t.Fatal(name, p)
		}
	}
	mode.Store("valid")
	if p := previewImport(t, a, id); p.Recovery != "manual_review" || !slices.Equal(p.Candidates, []int{102}) || p.Confirmed != 2 {
		t.Fatal(p)
	}
	for _, name := range []string{"other target", "duplicate", "different job", "wrong file", "wrong size", "wrong episode", "multi episode", "file exists", "rejected", "incomplete"} {
		mode.Store(name)
		if p := previewImport(t, a, id); p.Recovery != "no_match" || len(p.Candidates) != 0 {
			t.Fatal(name, p)
		}
	}
	mode.Store("unavailable")
	if p := previewImport(t, a, id); p.Recovery != "preview_unavailable" || p.Confirmed != 2 {
		t.Fatal(p)
	}
	mode.Store("valid")
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	if p := previewImport(t, a, id); p.Recovery != "no_match" {
		t.Fatal(p)
	}
	if err := os.WriteFile(path, []byte(testData), 0600); err != nil {
		t.Fatal(err)
	}
	mode.Store("failed")
	if p := previewImport(t, a, id); len(p.Candidates) != 0 || !slices.Equal(p.Failed, []int{102}) {
		t.Fatal(p)
	}
	mode.Store("cleanup")
	if p := previewImport(t, a, id); p.Recovery != "inactive" || job(t, a, id).Status != "Deleted" || provider.resolves.Load() != 3 {
		t.Fatal(p)
	}
}

func TestImportPreviewMovie(t *testing.T) {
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
	var imported atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error(r.Method)
		}
		switch r.URL.Path {
		case "/api/v3/queue":
			importPage(w, 1, 100, 1, []any{map[string]any{"downloadId": id, "downloadClient": "Adapter", "movieId": 42, "trackedDownloadState": "importBlocked"}})
		case "/api/v3/history":
			if imported.Load() {
				importPage(w, 1, 100, 1, []any{map[string]any{"downloadId": id, "eventType": "downloadFolderImported", "movieId": 42, "data": map[string]any{"fileId": 7, "downloadClientName": "Adapter"}}})
			} else {
				importPage(w, 1, 100, 0, []any{})
			}
		case "/api/v3/manualimport":
			if imported.Load() || r.URL.RawQuery != "downloadId="+id {
				t.Error("unexpected preview")
			}
			json.NewEncoder(w).Encode([]any{map[string]any{"downloadId": id, "path": filepath.Join(folder, src.releaseName()), "size": src.Size, "movie": json.RawMessage(missingMovie), "rejections": []any{}}})
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer server.Close()
	a.Queue.imports = importVerifiers(Config{RadarrURL: server.URL, RadarrImportClient: "Adapter", RadarrKey: "fixture"})
	a.Queue.Process(t.Context(), id)
	if p := previewImport(t, a, id); p.Recovery != "manual_review" || !slices.Equal(p.Candidates, []int{42}) {
		t.Fatal(p)
	}
	imported.Store(true)
	if p := previewImport(t, a, id); p.Recovery != "already_imported" || len(p.Candidates) != 0 || provider.resolves.Load() != 1 {
		t.Fatal(p)
	}
}

func TestImportPreviewRequiresOriginalEpisodeOrder(t *testing.T) {
	f := newImportFixture(t)
	j := job(t, f.App, f.id)
	ids := j.Import.EpisodeIDs
	ids[0], ids[1] = ids[1], ids[0]
	if err := f.Store.saveImport(t.Context(), *j.Import); err != nil {
		t.Fatal(err)
	}
	f.check(t, importReply{queue: f.queued(101, "Adapter", "importBlocked")})
	if p := previewImport(t, f.App, f.id); p.Recovery != "unverified" || len(p.Candidates) != 0 {
		t.Fatal(p)
	}
}
