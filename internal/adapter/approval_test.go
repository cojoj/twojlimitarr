package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func reviewFixture(t *testing.T, kind string) (*App, *fakeProvider, Source) {
	t.Helper()
	switch kind {
	case "maze", "mazePack":
		f := setupMaze(t, true)
		ep := "2"
		if kind == "mazePack" {
			ep = ""
		}
		return f.App, f.p, f.results(t, ep)[0]
	case "variant":
		f := setupVariants(t)
		return f.App, f.p, seasonResults(t, f.App)[0]
	default:
		f := setupCorrections(t)
		return f.App, f.p, source(t, f.App)
	}
}

func addReview(t *testing.T, a *App, s Source) string {
	t.Helper()
	id, err := a.Queue.Add(t.Context(), s.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func reviewRequest(a *App, key, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Api-Key", key)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.ServeHTTP(w, req)
	return w
}

func decision(a *App, id, action string, revision uint64) int {
	return reviewRequest(a, a.Config.APIKey, "POST", approvalsPath+"/"+id+"/"+action, fmt.Sprintf(`{"review_revision":%d}`, revision)).Code
}

func pendingReviews(t *testing.T, a *App, count int) []approval {
	t.Helper()
	w := reviewRequest(a, a.Config.APIKey, "GET", approvalsPath, "")
	var result struct {
		Approvals []approval
		Total     int
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Total != count || len(result.Approvals) != count || bytes.Contains(w.Body.Bytes(), []byte("https://")) {
		t.Fatalf("unexpected approval response %d %s", w.Code, w.Body)
	}
	return result.Approvals
}

func TestApprovalInterruption(t *testing.T) {
	for _, kind := range []string{"maze", "mazePack", "correction", "variant"} {
		for _, cause := range []string{"pause", "lost response", "shutdown"} {
			t.Run(kind+"/"+cause, func(t *testing.T) {
				a, p, s := reviewFixture(t, kind)
				a.Config.DownloadKey = "client-key"
				id := addReview(t, a, s)
				reopenStore(t, a)
				r := pendingReviews(t, a, 1)[0]
				q := a.Queue
				if r.ID != id || r.Revision != 1 || !r.CanApprove || !r.CanReject || r.ChargePossible || len(r.Files) != max(1, len(s.Parts)) || r.Maximum == nil || *r.Maximum != s.Size || q.Process(t.Context(), id) {
					t.Fatal(r)
				}
				if decision(a, id, "approve", 1) != 200 {
					t.Fatal("approval failed")
				}
				pendingReviews(t, a, 0)
				prior := q.client.Transport
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if cause == "lost response" {
					q.provider = uncertainPackProvider{p}
				} else {
					q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
						if cause == "shutdown" {
							cancel()
						} else if err := q.Action(id, "pause", false); err != nil {
							t.Fatal(err)
						}
						return nil, context.Canceled
					})
				}
				q.Process(ctx, id)
				q.client.Transport = prior
				reopenStore(t, a)
				next := pendingReviews(t, a, 1)[0]
				if next.Revision == r.Revision || !next.ChargePossible || next.CanReject || decision(a, id, "reject", next.Revision) != 409 || decision(a, id, "approve", r.Revision) != 409 {
					t.Fatal(next)
				}
				for _, key := range []string{a.Config.DownloadKey, a.Config.APIKey} {
					for _, query := range []string{"mode=queue&name=resume", "mode=retry", "mode=queue&name=approve", "mode=queue&name=approve&review_revision=1"} {
						w := reviewRequest(a, key, "POST", "/api?"+query+"&value="+id, "")
						if bytes.Contains(w.Body.Bytes(), []byte(`"status":true`)) {
							t.Fatal("replay", query)
						}
					}
				}
				if q.Process(t.Context(), id) || p.resolves.Load() != 1 {
					t.Fatal("repeat purchase")
				}
				if decision(a, id, "approve", next.Revision) != 200 {
					t.Fatal("new approval rejected")
				}
				q.Process(t.Context(), id)
				if j := job(t, a, id); j.Status != "Completed" || int(p.resolves.Load()) != 1+len(next.Files) {
					t.Fatal(j, p.resolves.Load())
				}
			})
		}
	}
}

func TestApprovalQuoteRefresh(t *testing.T) {
	for _, kind := range []string{"maze", "mazePack", "correction", "variant"} {
		t.Run(kind, func(t *testing.T) {
			a, p, s := reviewFixture(t, kind)
			id := addReview(t, a, s)
			if decision(a, id, "approve", 1) != 200 {
				t.Fatal("approval failed")
			}
			q := a.Queue
			q.provider = seasonProvider{p, func(file Source) (FileQuote, error) {
				file.Size++
				return FileQuote{Charge: &file.Size, Hash: "fixture"}, nil
			}}
			q.Process(t.Context(), id)
			r := pendingReviews(t, a, 1)[0]
			if r.CanApprove || r.RetryReason != "price_changed" || decision(a, id, "approve", r.Revision) != 409 {
				t.Fatal("higher price requires preview", r)
			}
			w := reviewRequest(a, a.Config.APIKey, "POST", approvalsPath+"/"+id+"/preview", fmt.Sprintf(`{"review_revision":%d}`, r.Revision))
			var refreshed struct{ Approval approval }
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &refreshed) != nil || refreshed.Approval.Maximum == nil || *refreshed.Approval.Maximum != s.Size+int64(len(r.Files)) || refreshed.Approval.Revision != r.Revision+1 || p.resolves.Load() != 0 || *r.Maximum != s.Size {
				t.Fatal(r, w.Body.String())
			}
			reopenStore(t, a)
			updated := pendingReviews(t, a, 1)[0]
			if *updated.Maximum != s.Size+int64(len(r.Files)) || decision(a, id, "approve", r.Revision) != 409 || decision(a, id, "approve", updated.Revision) != 200 {
				t.Fatal(updated)
			}
			q.limits.Reserve = 100 * gib
			q.Process(t.Context(), id)
			if p.resolves.Load() != 0 || !strings.Contains(job(t, a, id).Error, "minimum remaining transfer") {
				t.Fatal(job(t, a, id))
			}
			blocked := pendingReviews(t, a, 1)[0]
			if blocked.Headroom == nil || *blocked.Headroom != 0 {
				t.Fatal(blocked)
			}
			q.limits.Reserve = 50 * gib
			if decision(a, id, "approve", blocked.Revision) != 200 {
				t.Fatal("approval failed")
			}
			q.Process(t.Context(), id)
			if j := job(t, a, id); j.Status != "Completed" || int(p.resolves.Load()) != len(r.Files) {
				t.Fatal(j)
			}
		})
	}
}

func TestApprovalSafeReject(t *testing.T) {
	a, p, s := reviewFixture(t, "variant")
	id := addReview(t, a, s)
	if decision(a, id, "reject", 1) != 200 || !job(t, a, id).Archived || decision(a, id, "approve", 1) != 409 || p.resolves.Load() != 0 {
		t.Fatal("reject")
	}
	pendingReviews(t, a, 0)
	next := addReview(t, a, s)
	if next == id || decision(a, next, "approve", 1) != 200 {
		t.Fatal("regrab")
	}
	q := a.Queue
	validate := q.validate
	q.validate = func(context.Context, string, string) error { return fail("probe unavailable") }
	q.Process(t.Context(), next)
	q.validate = validate
	r := pendingReviews(t, a, 1)[0]
	if *r.Maximum != 2*int64(len(testData)) || decision(a, next, "reject", r.Revision) != 409 || decision(a, next, "preview", r.Revision) != 200 {
		t.Fatal(r)
	}
	path := "/api?mode=queue&name=delete&value=" + next
	for _, request := range []*httptest.ResponseRecorder{
		reviewRequest(a, a.Config.APIKey, "POST", path, ""),
		reviewRequest(a, a.Config.DownloadKey, "POST", path+"&review_revision=3", ""),
		reviewRequest(a, a.Config.APIKey, "GET", path+"&review_revision=3", ""),
	} {
		if bytes.Contains(request.Body.Bytes(), []byte(`"status":true`)) || job(t, a, next).Archived {
			t.Fatal("discarded staged files")
		}
	}
	folder, err := q.Folder(next)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(seasonStage(folder), r.Files[0].Filename)); err != nil {
		t.Fatal(err)
	}
	if decision(a, next, "approve", r.Revision+1) != 200 {
		t.Fatal("approve partial")
	}
	q.Process(t.Context(), next)
	if j := job(t, a, next); j.Status != "Completed" || p.resolves.Load() != 3 {
		t.Fatal(j)
	}
}

func TestApprovalRace(t *testing.T) {
	a, p, s := reviewFixture(t, "correction")
	id := addReview(t, a, s)
	results := make(chan int, 3)
	for _, action := range []string{"approve", "reject", "approve"} {
		go func() { results <- decision(a, id, action, 1) }()
	}
	success := 0
	for range 3 {
		switch code := <-results; code {
		case 200:
			success++
		case 409:
		default:
			t.Fatal(code)
		}
	}
	if success != 1 || p.resolves.Load() != 0 {
		t.Fatal(success)
	}
	pendingReviews(t, a, 0)
}

func TestApprovalPreviewRace(t *testing.T) {
	a, p, s := reviewFixture(t, "correction")
	id := addReview(t, a, s)
	quote := make(chan struct{})
	resume := make(chan struct{})
	a.Queue.provider = seasonProvider{p, func(file Source) (FileQuote, error) {
		close(quote)
		<-resume
		file.Size++
		return FileQuote{Charge: &file.Size, Hash: "fixture"}, nil
	}}
	result := make(chan int, 1)
	go func() { result <- decision(a, id, "preview", 1) }()
	<-quote
	code := decision(a, id, "approve", 1)
	close(resume)
	if code != 200 || <-result != 409 || job(t, a, id).TransferCosts[0] != s.Size {
		t.Fatal("stale preview replaced approval")
	}
}

func TestApprovalAPI(t *testing.T) {
	a, p, s := reviewFixture(t, "correction")
	a.Config.DownloadKey = "client"
	id := addReview(t, a, s)
	path := approvalsPath + "/" + id + "/approve"
	for _, tc := range []struct {
		method, key, path, body string
		status                  int
	}{
		{"GET", "", approvalsPath + "?apikey=" + a.Config.APIKey, "", 401},
		{"GET", "client", approvalsPath, "", 403},
		{"POST", "client", path, `{"review_revision":1}`, 403},
		{"GET", a.Config.APIKey, path, "", 405},
		{"POST", a.Config.APIKey, approvalsPath, "", 405},
		{"POST", a.Config.APIKey, path, `{"review_revision":1,"max_transfer_bytes":123}`, 400},
		{"POST", a.Config.APIKey, path, `{"review_revision":1}{}`, 400},
		{"POST", a.Config.APIKey, path, "{}", 400},
		{"GET", a.Config.APIKey, approvalsPath + "?limit=101", "", 400},
	} {
		if w := reviewRequest(a, tc.key, tc.method, tc.path, tc.body); w.Code != tc.status {
			t.Fatal(tc.method, w.Code, w.Body.String())
		}
	}
	a.Queue.provider = seasonProvider{p, func(Source) (FileQuote, error) { t.Fatal("list contacted provider"); return FileQuote{}, nil }}
	r := pendingReviews(t, a, 1)[0]
	if r.Files[0].Filename != shiftedName || r.Files[0].ImportName != resolvedName || r.Files[0].Episode != 2 || r.Files[0].EpisodeID != 12 {
		t.Fatal(r)
	}
	if _, err := a.Store.db.Exec("DELETE FROM sources WHERE id=?", job(t, a, id).SourceID); err != nil {
		t.Fatal(err)
	}
	if entry := pendingReviews(t, a, 1)[0]; entry.CanApprove || decision(a, id, "approve", 1) != 409 || p.resolves.Load() != 0 {
		t.Fatal(entry)
	}
}

func TestApprovalUpgrade(t *testing.T) {
	for _, kind := range []string{"maze", "mazePack", "correction", "variant"} {
		for _, approved := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/approved=%t", kind, approved), func(t *testing.T) {
				a, p, s := reviewFixture(t, kind)
				id := addReview(t, a, s)
				if approved && decision(a, id, "approve", 1) != 200 {
					t.Fatal("approve")
				}
				folder, _ := a.Queue.Folder(id)
				// Schema 9 persisted revisions and approved ceilings only for variants.
				_, err := a.Store.db.Exec(`UPDATE jobs SET data=json_remove(
     CASE WHEN json_extract(CAST(data AS TEXT),'$.ReviewKind')='season_variant' THEN
      json_set(CAST(data AS TEXT),'$.PackRevision',json_extract(CAST(data AS TEXT),'$.ReviewRevision'))
     ELSE json_remove(CAST(data AS TEXT),'$.SeasonCosts') END,'$.ReviewRevision','$.ReviewKind','$.ReviewEpisodes');
     PRAGMA user_version=9`)
				if err != nil {
					t.Fatal(err)
				}
				reopenStore(t, a)
				if actual, _ := a.Queue.Folder(id); actual != folder {
					t.Fatal("moved folder", actual)
				}
				if kind == "variant" && approved {
					pendingReviews(t, a, 0)
				} else {
					r := pendingReviews(t, a, 1)[0]
					if a.Queue.Process(t.Context(), id) || p.resolves.Load() != 0 {
						t.Fatal("released legacy job")
					}
					if kind != "variant" {
						if kind == "mazePack" && r.Files[0].EpisodeID != 0 {
							t.Fatal("legacy mapping should be unknown until preview")
						}
						if r.Maximum != nil || r.CanApprove || decision(a, id, "approve", r.Revision) != 409 || decision(a, id, "preview", r.Revision) != 200 {
							t.Fatal(r)
						}
						r = pendingReviews(t, a, 1)[0]
						if kind == "mazePack" && r.Files[0].EpisodeID != 101 {
							t.Fatal("preview did not bind the legacy mapping", r)
						}
					}
					if *r.Maximum != s.Size || decision(a, id, "approve", r.Revision) != 200 {
						t.Fatal(r)
					}
				}
				reopenStore(t, a)
				a.Queue.Process(t.Context(), id)
				if j := job(t, a, id); j.Status != "Completed" || int(p.resolves.Load()) != max(1, len(s.Parts)) {
					t.Fatal(j)
				}
			})
		}
	}
}

func TestApprovalCopyDisappears(t *testing.T) {
	for _, mirrorCopy := range []bool{false, true} {
		t.Run(fmt.Sprintf("mirror=%t", mirrorCopy), func(t *testing.T) {
			a, p, s := reviewFixture(t, "correction")
			q := a.Queue
			original := s.URL
			if mirrorCopy {
				original = "https://second.test/other"
				s.Mirrors = []mirror{{URL: original, Host: "second"}}
				var err error
				if s, err = a.Store.SaveSource(s); err != nil {
					t.Fatal(err)
				}
			}
			copy := finishedMirror(original, "22")
			copy.Name = s.Filename
			account := &mirrorAccount{fakeProvider: p, server: !mirrorCopy, files: []serverFile{copy}}
			q.provider, q.serverDownloads, q.hostFallback = account, true, true
			id := addReview(t, a, s)
			r := pendingReviews(t, a, 1)[0]
			if r.Maximum == nil || *r.Maximum != 0 || decision(a, id, "approve", r.Revision) != 200 {
				t.Fatal(r)
			}
			account.files = nil
			q.Process(t.Context(), id)
			if j := job(t, a, id); j.Status != "Failed" || account.posts != 0 || p.resolves.Load() != 0 {
				t.Fatal(j)
			}
			if *pendingReviews(t, a, 1)[0].Maximum != 0 {
				t.Fatal("changed ceiling without preview")
			}
		})
	}
}

func TestApprovalSingleSyncedFile(t *testing.T) {
	a, p, s := reviewFixture(t, "correction")
	id := addReview(t, a, s)
	if decision(a, id, "approve", 1) != 200 {
		t.Fatal("approve")
	}
	q := a.Queue
	prior := q.validate
	q.validate = func(context.Context, string, string) error { return fail("probe unavailable") }
	q.Process(t.Context(), id)
	q.validate = prior
	reopenStore(t, a)
	r := pendingReviews(t, a, 1)[0]
	if *r.Maximum != 0 || r.CanReject || decision(a, id, "approve", r.Revision) != 200 {
		t.Fatal(r)
	}
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != 1 {
		t.Fatal(j)
	}
}

func TestApprovalExcludedPauses(t *testing.T) {
	a, _, _ := fixture(t)
	id, err := a.Queue.Add(t.Context(), source(t, a).ID, true, "tv")
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"Paused", "Failed"} {
		if err := a.Store.Mutate(id, func(j *Job) error { j.Status = status; return nil }); err != nil {
			t.Fatal(err)
		}
		pendingReviews(t, a, 0)
		for _, action := range []string{"approve", "reject", "preview"} {
			if decision(a, id, action, 1) != 409 {
				t.Fatal(status, action)
			}
		}
	}
}

func TestApprovalSharedReserve(t *testing.T) {
	f := setupMaze(t, true)
	a, q := f.App, f.Queue
	q.workers = 2
	q.limits.Reserve = 100*gib - reserveMargin - int64(len(testData))
	ids := []string{addReview(t, a, f.results(t, "1")[0]), addReview(t, a, f.results(t, "2")[0])}
	pendingReviews(t, a, 2)
	page := reviewRequest(a, a.Config.APIKey, "GET", approvalsPath+"?limit=1&offset=1", "")
	if page.Code != 200 || !strings.Contains(page.Body.String(), ids[1]) || strings.Contains(page.Body.String(), ids[0]) {
		t.Fatal(page.Body.String())
	}
	for _, id := range ids {
		if decision(a, id, "approve", 1) != 200 {
			t.Fatal("approve")
		}
	}
	done := make(chan bool, 2)
	for _, id := range ids {
		go func() { done <- q.Process(t.Context(), id) }()
	}
	first, second := <-done, <-done
	if !first || !second || f.p.resolves.Load() != 1 {
		t.Fatal(first, second, f.p.resolves.Load())
	}
	pendingReviews(t, a, 1)
}

func TestApprovalWebhook(t *testing.T) {
	a, p, s := reviewFixture(t, "correction")
	h := NewWebhooks(Config{WebhookURL: "https://hooks.test/events"})
	a.Queue.Webhooks = h
	id := addReview(t, a, s)
	if addReview(t, a, s) != id {
		t.Fatal("duplicate job")
	}
	reopenStore(t, a)
	pendingReviews(t, a, 1)
	check := func() {
		t.Helper()
		if len(h.events) == 0 {
			t.Fatal("missing event")
		}
		event := <-h.events
		if event.Event != "approval.required" || event.JobID != id || strings.Contains(event.Message, "Superstore") {
			t.Fatal(event)
		}
	}
	check()
	if len(h.events) != 0 || decision(a, id, "approve", 1) != 200 {
		t.Fatal("duplicate event or failed approval")
	}
	a.Queue.provider = uncertainPackProvider{p}
	a.Queue.Process(t.Context(), id)
	check()
	if len(h.events) != 1 || (<-h.events).Event != "download.failed" {
		t.Fatal("missing failure alert")
	}
}

func TestApprovalMirrorPrice(t *testing.T) {
	a, p, s := reviewFixture(t, "correction")
	q := a.Queue
	q.hostFallback = true
	s.Mirrors = []mirror{{URL: "https://second.test/other", Host: "second"}}
	s, err := a.Store.SaveSource(s)
	if err != nil {
		t.Fatal(err)
	}
	id := addReview(t, a, s)
	if decision(a, id, "approve", 1) != 200 {
		t.Fatal("approve")
	}
	q.provider = seasonProvider{p, func(file Source) (FileQuote, error) {
		if file.URL == s.URL {
			return FileQuote{}, errFileUnavailable
		}
		file.Size++
		return FileQuote{Charge: &file.Size, Hash: "fixture"}, nil
	}}
	q.Process(t.Context(), id)
	if p.resolves.Load() != 0 || job(t, a, id).Status != "Failed" {
		t.Fatal("purchased more expensive mirror")
	}
	r := pendingReviews(t, a, 1)[0]
	if *r.Maximum != s.Size || decision(a, id, "preview", r.Revision) != 200 {
		t.Fatal(r)
	}
	if *pendingReviews(t, a, 1)[0].Maximum != s.Size+1 {
		t.Fatal("incorrect mirror price")
	}
}
