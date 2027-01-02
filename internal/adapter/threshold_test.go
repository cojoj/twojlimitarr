package adapter

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
)

func TestTransferApprovalThreshold(t *testing.T) {
	const threshold = 10 * gib
	for _, tc := range []struct {
		name         string
		limit, price int64
		status       string
	}{
		{"disabled", 0, threshold + 1, "Completed"},
		{"unpriced without any limits", 0, -1, "Completed"},
		{"free", threshold, 0, "Completed"},
		{"below", threshold, threshold - 1, "Completed"},
		{"exact", threshold, threshold, "Completed"},
		{"above", threshold, threshold + 1, "Paused"},
		{"unpriced", threshold, -1, "Failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p, _ := fixture(t)
			c := a.Config
			c.ApprovalThreshold = tc.limit
			a = newTestApp(c, a.Store, p, a.Catalog, a.Queue)
			a.Queue.provider = seasonProvider{p, func(Source) (FileQuote, error) {
				quote := FileQuote{Hash: "fixture"}
				if tc.price >= 0 {
					quote.Charge = &tc.price
				}
				return quote, nil
			}}
			id := addJob(t, a)
			a.Queue.Process(t.Context(), id)
			j := job(t, a, id)
			if j.Status != tc.status {
				t.Fatal(j.Status, j.Error)
			}
			if j.Status == "Completed" {
				if p.resolves.Load() != 1 {
					t.Fatal("missing transfer")
				}
				pendingReviews(t, a, 0)
				return
			}
			if p.resolves.Load() != 0 || j.AttemptID != 0 {
				t.Fatal("unexpected purchase")
			}
			historyFor(t, a, "", 0)
			if j.Status == "Paused" {
				r := pendingReviews(t, a, 1)[0]
				if r.Reason != "transfer_threshold" || r.RetryReason != "" || r.Maximum == nil || *r.Maximum != tc.price || !r.CanPreview || !r.CanApprove || !r.CanReject || r.ChargePossible {
					t.Fatal(r)
				}
				if decision(a, id, "reject", r.Revision) != 200 || !job(t, a, id).Archived {
					t.Fatal("could not reject untouched job")
				}
				if _, err := a.Queue.root.Lstat(j.relativeFolder()); !os.IsNotExist(err) {
					t.Fatal("empty download folder left after rejection", err)
				}
			}
		})
	}
}

func TestThresholdApprovalLifecycle(t *testing.T) {
	a, p, _ := fixture(t)
	q := a.Queue
	q.reviewAbove = 1
	q.Webhooks = NewWebhooks(Config{WebhookURL: "https://receiver.test"})
	id := addJob(t, a)
	q.Process(t.Context(), id)
	if len(q.Webhooks.events) != 1 || (<-q.Webhooks.events).Event != "approval.required" {
		t.Fatal("expected only an approval webhook")
	}
	if again := addJob(t, a); again != id {
		t.Fatal("duplicate job")
	}
	slot := q.sabSlot(job(t, a, id))
	if slot["status"] != "Paused" || !strings.Contains(slot["error"].(string), "threshold") || slot["retry_reason"] != nil || slot["files"] == nil {
		t.Fatal(slot)
	}
	w := reviewRequest(a, a.Config.APIKey, "GET", approvalsPath, "")
	var list struct {
		Threshold int64 `json:"approval_threshold_bytes"`
	}
	if json.Unmarshal(w.Body.Bytes(), &list) != nil || list.Threshold != 1 {
		t.Fatal("missing configured threshold")
	}
	reopenStore(t, a)
	q.reviewAbove = 0
	r := pendingReviews(t, a, 1)[0]
	if q.Process(t.Context(), id) || q.Action(id, "resume", false) == nil || q.Action(id, "retry", false) == nil || q.Action(id, "delete", true) == nil || p.resolves.Load() != 0 {
		t.Fatal("bypassed pending approval")
	}
	if decision(a, id, "preview", r.Revision) != 200 || decision(a, id, "approve", r.Revision) != 409 {
		t.Fatal("preview did not invalidate revision")
	}
	r = pendingReviews(t, a, 1)[0]
	if decision(a, id, "approve", r.Revision) != 200 || decision(a, id, "approve", r.Revision) != 409 {
		t.Fatal("approval not single use")
	}
	q.reviewAbove = 1
	reopenStore(t, a)
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != 1 {
		t.Fatal(j.Status, j.Error)
	}
	pendingReviews(t, a, 0)
}

func TestThresholdCombinedCost(t *testing.T) {
	for _, kind := range []string{"season", "multipart"} {
		t.Run(kind, func(t *testing.T) {
			var a *App
			var p *fakeProvider
			var id string
			parts := 3
			if kind == "season" {
				a, p, _ = seasonFixture(t)
				id = seasonJob(t, a)
			} else {
				parts = 2
				n := len(testData) * 2 / 3
				a, p, id = archiveFixture(t, []string{"Fixture.2026.mkv.001", "Fixture.2026.mkv.002"}, [][]byte{testData[:n], testData[n:]})
			}
			q := a.Queue
			q.reviewAbove = int64(parts)*gib - 1
			q.provider = seasonProvider{p, func(src Source) (FileQuote, error) {
				price := int64(gib)
				return FileQuote{Charge: &price, Hash: "fixture"}, nil
			}}
			q.Process(t.Context(), id)
			r := pendingReviews(t, a, 1)[0]
			folder := job(t, a, id).relativeFolder()
			if kind == "season" {
				folder = seasonStage(folder)
			}
			if _, err := q.root.Lstat(folder); !os.IsNotExist(err) {
				t.Fatal("empty staging folder left during approval", err)
			}
			if r.Reason != reviewThreshold || r.Maximum == nil || *r.Maximum != int64(parts)*gib || !r.CanApprove || len(r.Files) != parts || p.resolves.Load() != 0 {
				t.Fatal(r)
			}
			for i, f := range r.Files {
				if f.Maximum == nil || *f.Maximum != gib || !f.NeedsTransfer || f.Part != i+1 || kind == "season" && f.EpisodeID != 101+i {
					t.Fatal(f)
				}
			}
			historyFor(t, a, "", 0)
			if decision(a, id, "approve", r.Revision) != 200 {
				t.Fatal("approval failed")
			}
			q.Process(t.Context(), id)
			if j := job(t, a, id); j.Status != "Completed" || int(p.resolves.Load()) != parts {
				t.Fatal(j.Status, j.Error, p.resolves.Load())
			}
			if kind == "multipart" {
				verifyArchive(t, a, id)
			}
		})
	}
}

func TestThresholdInvalidMultipartQuote(t *testing.T) {
	for _, price := range []int64{-1, math.MaxInt64} {
		n := len(testData) * 2 / 3
		a, p, id := archiveFixture(t, []string{"Fixture.2026.mkv.001", "Fixture.2026.mkv.002"}, [][]byte{testData[:n], testData[n:]})
		a.Queue.reviewAbove = 1000
		a.Queue.provider = seasonProvider{p, func(s Source) (FileQuote, error) {
			n := int64(1)
			if strings.HasSuffix(s.Filename, "002") {
				n = price
			}
			return FileQuote{Charge: &n, Hash: "fixture"}, nil
		}}
		a.Queue.Process(t.Context(), id)
		if j := job(t, a, id); j.Status != "Failed" || p.resolves.Load() != 0 {
			t.Fatal(j.Status, j.Error)
		}
		historyFor(t, a, "", 0)
	}
}

func TestThresholdPreservesSpendingGuards(t *testing.T) {
	for _, cause := range []string{"price increase", "lost response", "reserve", "daily cap"} {
		t.Run(cause, func(t *testing.T) {
			a, p, _ := fixture(t)
			q := a.Queue
			q.reviewAbove = 1
			id := addJob(t, a)
			q.Process(t.Context(), id)
			r := pendingReviews(t, a, 1)[0]
			if decision(a, id, "approve", r.Revision) != 200 {
				t.Fatal("approval failed")
			}
			switch cause {
			case "price increase":
				q.provider = seasonProvider{p, func(s Source) (FileQuote, error) { s.Size++; return FileQuote{Charge: &s.Size, Hash: "fixture"}, nil }}
			case "lost response":
				p.err = context.DeadlineExceeded
			case "reserve":
				q.limits.Reserve = 100 * gib
			case "daily cap":
				q.limits.Daily = 1
			}
			q.Process(t.Context(), id)
			if cause == "reserve" || cause == "daily cap" {
				if j := job(t, a, id); j.Status != "Failed" || p.resolves.Load() != 0 {
					t.Fatal("approval overrode budget", j)
				}
				return
			}
			next := pendingReviews(t, a, 1)[0]
			if next.Reason != reviewRetry || next.Revision <= r.Revision || decision(a, id, "approve", r.Revision) != 409 {
				t.Fatal(next)
			}
			if cause == "price increase" && (next.CanApprove || next.RetryReason != "price_changed" || p.resolves.Load() != 0) {
				t.Fatal(next)
			}
			if cause == "lost response" && (!next.ChargePossible || next.CanReject || next.RetryReason != "possible_repeat" || p.resolves.Load() != 1) {
				t.Fatal(next)
			}
			p.err = nil
			approveRetry(t, a, id)
			q.Process(t.Context(), id)
			if j := job(t, a, id); j.Status != "Completed" {
				t.Fatal(j.Status, j.Error)
			}
		})
	}
}

func TestThresholdServerAndReuse(t *testing.T) {
	f := newServerFixture(t)
	f.a.Queue.reviewAbove = 1
	f.list = func() string {
		if f.starts == 0 {
			return serverList()
		}
		return serverList(serverRow(`"finish"`))
	}
	if j := f.process(t); j.Status != "Paused" || f.starts != 0 || f.gets != 0 {
		t.Fatal(j.Status, j.Error)
	}
	if decision(f.a, f.id, "approve", 1) != 200 {
		t.Fatal("approval failed")
	}
	if j := f.process(t); j.Status != "Completed" || f.starts != 1 || f.gets != 1 {
		t.Fatal(j.Status, j.Error)
	}
	a, p, _, s, id := mirrorJob(t)
	a.Queue.reviewAbove = 1
	p.files = []serverFile{finishedMirror(s.Mirrors[0].URL, "52")}
	a.Queue.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Completed" || p.posts != 0 || p.resolves.Load() != 0 {
		t.Fatal(j.Status, j.Error)
	}
	pendingReviews(t, a, 0)
}

func TestThresholdSharesExistingApproval(t *testing.T) {
	for _, kind := range []string{"maze", "variant", "correction"} {
		t.Run(kind, func(t *testing.T) {
			a, p, s := reviewFixture(t, kind)
			a.Queue.reviewAbove = 1
			id := addReview(t, a, s)
			r := pendingReviews(t, a, 1)[0]
			if r.Reason != s.reviewKind() || decision(a, id, "approve", r.Revision) != 200 {
				t.Fatal(r)
			}
			a.Queue.Process(t.Context(), id)
			if j := job(t, a, id); j.Status != "Completed" || int(p.resolves.Load()) != len(r.Files) {
				t.Fatal(j.Status, j.Error)
			}
		})
	}
}

func TestThresholdRemainingArchiveAfterRestart(t *testing.T) {
	n := len(testData) * 2 / 3
	for _, hold := range []bool{false, true} {
		a, p, id := archiveFixture(t, []string{"Fixture.2026.mkv.001", "Fixture.2026.mkv.002"}, [][]byte{testData[:n], testData[n:]})
		q := a.Queue
		q.limits.Daily = int64(n)
		q.Process(t.Context(), id)
		if j := job(t, a, id); j.Volume != 1 || j.RetryAt == 0 || p.resolves.Load() != 1 {
			t.Fatal(j.Status, j.Volume, j.Error)
		}
		reopenStore(t, a)
		q.limits.Daily = int64(len(testData))
		remaining := int64(len(testData) - n)
		q.reviewAbove = remaining
		if hold {
			q.reviewAbove--
		}
		if err := q.Action(id, "resume", false); err != nil {
			t.Fatal(err)
		}
		q.Process(t.Context(), id)
		if hold {
			r := pendingReviews(t, a, 1)[0]
			if r.Maximum == nil || *r.Maximum != remaining || r.CompletedParts != 1 || r.CanReject || r.Files[0].NeedsTransfer || !r.Files[1].NeedsTransfer || p.resolves.Load() != 1 {
				t.Fatal(r)
			}
			if decision(a, id, "approve", r.Revision) != 200 {
				t.Fatal("remaining volume approval failed")
			}
			q.Process(t.Context(), id)
		}
		verifyArchive(t, a, id)
		if p.resolves.Load() != 2 {
			t.Fatal("completed volume purchased again")
		}
	}
}

func TestThresholdMixedSeasonCopies(t *testing.T) {
	for _, mode := range []string{"exact", "above", "lost free copy"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _ := seasonFixture(t)
			q := a.Queue
			id := seasonJob(t, a)
			part := p.rows[1]
			f := finishedMirror(part.URL, "42")
			f.Name = part.Filename
			account := &mirrorAccount{fakeProvider: p, files: []serverFile{f}}
			q.provider, q.serverDownloads = secondServerPart{account}, true
			q.reviewAbove = 2 * part.Size
			if mode != "exact" {
				q.reviewAbove--
			}
			q.Process(t.Context(), id)
			if mode != "exact" {
				r := pendingReviews(t, a, 1)[0]
				if r.Maximum == nil || *r.Maximum != 2*part.Size || *r.Files[0].Maximum != 0 || r.Files[0].NeedsTransfer || p.resolves.Load() != 0 || account.posts != 0 {
					t.Fatal(r)
				}
				if decision(a, id, "approve", r.Revision) != 200 {
					t.Fatal("approval failed")
				}
				if mode == "lost free copy" {
					account.files = nil
				}
				q.Process(t.Context(), id)
			}
			if mode == "lost free copy" {
				r := pendingReviews(t, a, 1)[0]
				if r.RetryReason != "price_changed" || r.CanApprove || p.resolves.Load() != 0 || account.posts != 0 {
					t.Fatal(r)
				}
				return
			}
			if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != 2 || account.posts != 0 {
				t.Fatal(j.Status, j.Error)
			}
		})
	}
}

func TestThresholdRechecksLibraryAfterApproval(t *testing.T) {
	for _, app := range []string{"sonarr", "radarr"} {
		t.Run(app, func(t *testing.T) {
			f := setupUpgrade(t, app == "sonarr")
			f.Queue.reviewAbove = 1
			id, err := f.Queue.Add(t.Context(), f.result(t).ID, false, "")
			if err != nil {
				t.Fatal(err)
			}
			f.Queue.Process(t.Context(), id)
			r := pendingReviews(t, f.App, 1)[0]
			if r.Reason != reviewThreshold || f.p.resolves.Load() != 0 {
				t.Fatal(r)
			}
			f.Config.DownloadKey = "client-key"
			w := reviewRequest(f.App, f.Config.DownloadKey, "POST", approvalsPath+"/"+id+"/approve", `{"review_revision":1}`)
			if w.Code != 403 || decision(f.App, id, "approve", r.Revision) != 200 {
				t.Fatal("expected admin-only approval", w.Code)
			}
			f.mode.Store("imported")
			f.Queue.Process(t.Context(), id)
			if j := job(t, f.App, id); j.Status != "Failed" || f.p.resolves.Load() != 0 {
				t.Fatal("spent on a replaced library target", j.Status, j.Error)
			}
			historyFor(t, f.App, "", 0)
		})
	}
}
