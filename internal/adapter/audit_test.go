package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func historyFor(t *testing.T, a *App, query string, count int) attemptPage {
	t.Helper()
	w := transferRequest(a, "GET", attemptsPath+query, a.Config.APIKey)
	var page attemptPage
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || page.Attempts == nil || len(page.Attempts) != count || page.Unavailable {
		t.Fatalf("history %d %s", w.Code, w.Body)
	}
	for _, value := range []string{"https://", "temporary-signed-link", "fixture-password", "private-query", "file:", a.Config.APIKey} {
		if strings.Contains(w.Body.String(), value) {
			t.Fatal("private details in history")
		}
	}
	return page
}

func TestAuditApprovalAndPagination(t *testing.T) {
	a, p, _ := fixture(t)
	q := a.Queue
	q.limits.Reserve = 50 * gib
	id := addJob(t, a)
	p.err = context.DeadlineExceeded
	for i := range 4 {
		if i > 0 {
			approveRetry(t, a, id)
		}
		q.Process(t.Context(), id)
	}
	reopenStore(t, a)
	r := pendingReviews(t, a, 1)[0]
	h := r.Files[0].History
	if h == nil || len(h.Attempts) != 3 || h.Next != h.Attempts[2].ID || h.Next == 0 {
		t.Fatal(h)
	}
	for _, item := range h.Attempts {
		if item.Outcome != "uncertain" || item.JobID != id || item.Part != 1 || item.Filename != testName || item.Host != "files.example.test" || item.Mode != "direct" || item.Quoted == nil || *item.Quoted != int64(len(testData)) || item.Reserved != *item.Quoted || !item.Recorded.Equal(q.now()) {
			t.Fatal(item)
		}
	}
	a.Config.DownloadKey = "sab-only"
	w := transferRequest(a, "GET", "/api?mode=queue&output=json", a.Config.DownloadKey)
	if w.Code != 200 || strings.Contains(w.Body.String(), "history") || strings.Contains(w.Body.String(), "files.example.test") {
		t.Fatal("SAB history exposure", w.Body)
	}
	w = reviewRequest(a, a.Config.APIKey, "POST", approvalsPath+"/"+id+"/preview", fmt.Sprintf(`{"review_revision":%d}`, r.Revision))
	var response struct{ Approval approval }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || len(response.Approval.Files) != 1 || response.Approval.Files[0].History == nil || response.Approval.Files[0].History.Next != h.Next {
		t.Fatal(w.Body)
	}
	if p.resolves.Load() != 4 || q.Process(t.Context(), id) || decision(a, id, "approve", r.Revision) != 409 {
		t.Fatal("history or preview authorized spending")
	}
	p.err = nil
	approveRetry(t, a, id)
	q.Process(t.Context(), id)
	if job(t, a, id).Status != "Completed" || p.resolves.Load() != 5 {
		t.Fatal("approved attempt failed")
	}
	page := historyFor(t, a, fmt.Sprintf("?file_job_id=%s&part=1&before=%d", id, h.Next), 1)
	if page.Next != 0 || page.Attempts[0].ID >= h.Next {
		t.Fatal(page)
	}
	latest := historyFor(t, a, "?job_id="+id+"&limit=1", 1)
	if latest.Attempts[0].Outcome != "accepted" || latest.Next != latest.Attempts[0].ID {
		t.Fatal(latest)
	}
	historyFor(t, a, fmt.Sprintf("?job_id=%s&before=%d", id, latest.Next), 4)
	report := reportFor(t, a, "")
	if report.Estimated == nil || *report.Estimated != 100*gib-5*int64(len(testData)) {
		t.Fatal(report.Estimated)
	}
}

func TestAuditServerAndReuse(t *testing.T) {
	for _, existing := range []bool{false, true} {
		f := newServerFixture(t)
		f.a.Queue.limits = TransferLimits{}
		f.list = func() string {
			if !existing && f.starts == 0 {
				return serverList()
			}
			return serverList(serverRow(`"finish"`))
		}
		if j := f.process(t); j.Status != "Completed" {
			t.Fatal(j.Error)
		}
		item := historyFor(t, f.a, "", 1).Attempts[0]
		if item.Quoted == nil || *item.Quoted != int64(len(testData)) || item.Reserved != 0 {
			t.Fatal(item)
		}
		if existing {
			if item.Mode != "reuse" || item.Outcome != "reused" || f.starts != 0 {
				t.Fatal(item)
			}
		} else if item.Mode != "server" || item.Outcome != "accepted" || f.starts != 1 {
			t.Fatal(item)
		}
	}
}

func TestAuditMirrorRegrab(t *testing.T) {
	a, p, _, src, id := mirrorJob(t)
	q := a.Queue
	p.offline = src.URL
	p.err = context.DeadlineExceeded
	q.Process(t.Context(), id)
	p.err = nil
	r := pendingReviews(t, a, 1)[0]
	if err := q.action(id, "delete", true, fmt.Sprint(r.Revision)); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
	// A later search offers only the original primary, not the selected fallback.
	src.Mirrors = nil
	src.ID = ""
	single, err := a.Store.SaveSource(src)
	if err != nil {
		t.Fatal(err)
	}
	p.offline = ""
	next, err := q.Add(t.Context(), single.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), next)
	entry := pendingReviews(t, a, 1)[0]
	h := entry.Files[0].History
	if h == nil || len(h.Attempts) != 1 || h.Attempts[0].JobID != id || h.Attempts[0].Host == src.primary().domain() || p.resolves.Load() != 1 {
		t.Fatal(h)
	}
	historyFor(t, a, "?job_id="+next, 0)
	historyFor(t, a, "?file_job_id="+next+"&part=1", 1)
}

func TestAuditConcurrentFiles(t *testing.T) {
	a, p := standalone(t)
	q := a.Queue
	q.workers = 2
	var ids []string
	for _, i := range []int{1, 4} {
		row := p.rows[i]
		row.URL += "?token=private-query"
		ids = append(ids, addProgressJob(t, a, row, row.Size, standaloneFiles[i].directory, false))
	}
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() { q.Process(t.Context(), id) })
	}
	wg.Wait()
	historyFor(t, a, "", 2)
	for _, id := range ids {
		item := historyFor(t, a, "?file_job_id="+id+"&part=1", 1).Attempts[0]
		if item.JobID != id || item.Outcome != "accepted" || item.Size != int64(len(testData)) {
			t.Fatal(item)
		}
	}
}

func TestAuditFailureIsConservative(t *testing.T) {
	for _, stage := range []string{"INSERT", "UPDATE"} {
		t.Run(stage, func(t *testing.T) {
			a, p, _ := fixture(t)
			q := a.Queue
			q.limits = TransferLimits{Reserve: 50 * gib, Daily: gib}
			id := addJob(t, a)
			if _, err := a.Store.db.Exec("CREATE TRIGGER broken_audit BEFORE " + stage + " ON transfer_audit BEGIN SELECT RAISE(ABORT,'write failure'); END"); err != nil {
				t.Fatal(err)
			}
			q.Process(t.Context(), id)
			reopenStore(t, a)
			r := reportFor(t, a, "")
			if stage == "INSERT" {
				historyFor(t, a, "", 0)
				if p.resolves.Load() != 0 || r.Budget.Used != 0 || r.Totals.Direct != 0 || *r.Estimated != 100*gib {
					t.Fatal(r)
				}
			} else {
				item := historyFor(t, a, "", 1).Attempts[0]
				review := pendingReviews(t, a, 1)[0]
				if item.Outcome != "uncertain" || review.PriorAttempt != "uncertain" || p.resolves.Load() != 1 || r.Budget.Used != int64(len(testData)) || *r.Estimated != 100*gib-r.Budget.Used || q.Process(t.Context(), id) {
					t.Fatal(item, r, review)
				}
			}
		})
	}
}

func TestAuditSchema11Upgrade(t *testing.T) {
	a, p, _ := fixture(t)
	id := addJob(t, a)
	p.err = context.DeadlineExceeded
	a.Queue.Process(t.Context(), id)
	if _, err := a.Store.db.Exec("DROP TABLE audit_files; DROP TABLE transfer_audit; ALTER TABLE retry_files DROP COLUMN audit_id; PRAGMA user_version=11"); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
	entry := pendingReviews(t, a, 1)[0]
	if entry.Files[0].History == nil || len(entry.Files[0].History.Attempts) != 0 || !entry.ChargePossible || entry.PriorAttempt != "uncertain" || a.Queue.Process(t.Context(), id) {
		t.Fatal(entry)
	}
	p.err = nil
	approveRetry(t, a, id)
	a.Queue.Process(t.Context(), id)
	historyFor(t, a, "", 1)
}

func TestAuditFiltersAndRetention(t *testing.T) {
	a, p, _ := fixture(t)
	id := addJob(t, a)
	p.err = context.DeadlineExceeded
	a.Queue.Process(t.Context(), id)
	for _, bad := range []string{"limit=0", "limit=101", "limit=1&limit=1", "job_id=", "job_id=invalid", "part=1", "file_job_id=" + id, "job_id=" + id + "&part=0", "job_id=" + id + "&file_job_id=" + id + "&part=1", "before=-1", "before=9223372036854775808", "unknown=1", "part=%zz"} {
		if w := transferRequest(a, http.MethodGet, attemptsPath+"?"+bad, a.Config.APIKey); w.Code != 400 {
			t.Fatal(bad, w.Code)
		}
	}
	cutoff := time.Now().Add(24 * time.Hour)
	if err := a.Store.prune(cutoff); err != nil {
		t.Fatal(err)
	}
	historyFor(t, a, "", 1)
	if err := a.Queue.action(id, "delete", true, "1"); err != nil {
		t.Fatal(err)
	}
	historyFor(t, a, "", 1)
	if err := a.Store.prune(cutoff); err != nil {
		t.Fatal(err)
	}
	historyFor(t, a, "", 0)
	var n int
	if err := a.Store.db.QueryRow("SELECT count(*) FROM audit_files").Scan(&n); err != nil || n != 0 {
		t.Fatal("orphaned history", n, err)
	}
	p.err = nil
	expireResults(a.Config.Accounts) // The simulated day also expired the search result.
	next := addJob(t, a)
	a.Queue.Process(t.Context(), next)
	if !pendingReviews(t, a, 1)[0].ChargePossible || p.resolves.Load() != 1 {
		t.Fatal("deleting audit records unlocked another purchase")
	}
}

type auditSeasonProvider struct{ *mirrorAccount }

func (p auditSeasonProvider) Check(_ context.Context, s Source) (FileQuote, error) {
	return FileQuote{Server: s.Filename == testName, Charge: &s.Size, Hash: "fixture"}, nil
}

func TestAuditSeasonWithStoredEpisode(t *testing.T) {
	a, p, _ := seasonFixture(t)
	id := seasonJob(t, a)
	q := a.Queue
	q.serverDownloads = true
	q.limits = TransferLimits{Daily: int64(len(testData)) * 2, Reserve: 50 * gib}
	account := &mirrorAccount{fakeProvider: p, files: []serverFile{finishedMirror("https://files.test/2", "52")}}
	q.provider = auditSeasonProvider{account}
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != 2 || account.posts != 0 {
		t.Fatal(j.Status, j.Error)
	}
	items := historyFor(t, a, "?job_id="+id, 3).Attempts
	for i, item := range items {
		n := 3 - i
		if item.Part != n || !strings.Contains(item.Filename, fmt.Sprintf("E%02d", n)) || item.Quoted == nil || *item.Quoted != int64(len(testData)) {
			t.Fatal(item)
		}
		if n == 2 {
			if item.Mode != "reuse" || item.Reserved != 0 || item.Outcome != "reused" {
				t.Fatal(item)
			}
		} else if item.Mode != "direct" || item.Reserved != *item.Quoted || item.Outcome != "accepted" {
			t.Fatal(item)
		}
	}
	if r := reportFor(t, a, ""); r.Budget.Used != int64(len(testData))*2 || r.Totals.Reused != 1 {
		t.Fatal(r)
	}
}

func TestAuditUnpricedAndUnavailable(t *testing.T) {
	a, p, _ := fixture(t)
	id := addJob(t, a)
	a.Queue.provider = pricedProvider{p, nil}
	p.err = context.DeadlineExceeded
	a.Queue.Process(t.Context(), id)
	item := historyFor(t, a, "", 1).Attempts[0]
	if item.Quoted != nil || item.Reserved != 0 || item.Outcome != "uncertain" {
		t.Fatal(item)
	}
	if _, err := a.Store.db.Exec("DROP TABLE transfer_audit"); err != nil {
		t.Fatal(err)
	}
	w := transferRequest(a, "GET", attemptsPath, a.Config.APIKey)
	if w.Code != 503 || strings.Contains(w.Body.String(), "transfer_audit") {
		t.Fatal(w.Code, w.Body)
	}
	r := pendingReviews(t, a, 1)[0]
	if r.Files[0].History == nil || !r.Files[0].History.Unavailable || !r.ChargePossible || p.resolves.Load() != 1 {
		t.Fatal(r)
	}
}
