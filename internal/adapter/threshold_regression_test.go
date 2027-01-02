package adapter

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestThresholdPreviewPreservesFreeCopy(t *testing.T) {
	for _, action := range []string{"reject", "delete after approval", "spend approved price"} {
		t.Run(action, func(t *testing.T) {
			a, p, _ := fixture(t)
			q := a.Queue
			q.reviewAbove = 1000
			account := &mirrorAccount{fakeProvider: p, server: true}
			q.provider, q.serverDownloads = account, true
			id := addJob(t, a)
			q.Process(t.Context(), id)
			r := pendingReviews(t, a, 1)[0]
			account.files = []serverFile{finishedMirror(p.rows[0].URL, "42")}
			if decision(a, id, "preview", r.Revision) != 200 {
				t.Fatal("free preview failed")
			}
			r = pendingReviews(t, a, 1)[0]
			if r.Maximum == nil || *r.Maximum != 0 {
				t.Fatal(r)
			}
			price := int64(800)
			q.provider = seasonProvider{p, func(Source) (FileQuote, error) {
				return FileQuote{Charge: &price, Hash: "fixture"}, nil
			}}
			for range 2 {
				if decision(a, id, "preview", r.Revision) != 200 {
					t.Fatal("paid preview failed")
				}
				r = pendingReviews(t, a, 1)[0]
				if r.Maximum == nil || *r.Maximum != price || r.Files[0].Previous == nil || *r.Files[0].Previous != 0 {
					t.Error("lost the free quote", r)
				}
				price++
			}
			if action == "reject" {
				if decision(a, id, "reject", r.Revision) != 200 {
					t.Fatal("reject")
				}
			} else {
				if decision(a, id, "approve", r.Revision) != 200 {
					t.Fatal("approve")
				}
				reopenStore(t, a)
				if action == "spend approved price" {
					price = *r.Maximum
					q.Process(t.Context(), id)
					if job(t, a, id).Status != "Completed" || p.resolves.Load() != 1 {
						t.Fatal("approved purchase did not complete")
					}
					return
				}
				if err := q.Action(id, "delete", false); err != nil {
					t.Fatal(err)
				}
			}
			if err := a.Store.prune(time.Now().Add(48 * time.Hour)); err != nil {
				t.Fatal(err)
			}
			expireResults(a.Config.Accounts)
			reopenStore(t, a)
			next := addJob(t, a)
			q.Process(t.Context(), next)
			if p.resolves.Load() != 0 || account.posts != 0 {
				t.Fatal("paid on re-grab after losing the free-copy ceiling")
			}
			r = pendingReviews(t, a, 1)[0]
			if r.RetryReason != "price_changed" || r.CanApprove || r.Files[0].Previous == nil || *r.Files[0].Previous != 0 {
				t.Fatal(r)
			}
		})
	}
}

func TestThresholdLateMirror(t *testing.T) {
	for _, mode := range []string{"preview", "approve", "offline primary", "disappeared", "pending replaced"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _, src, id := mirrorJob(t)
			q := a.Queue
			q.reviewAbove = 1
			copy := finishedMirror(src.Mirrors[1].URL, "52")
			if mode == "offline primary" {
				p.offline = src.URL
			}
			if mode == "pending replaced" {
				pending := copy
				pending.Status = []byte(`"pending"`)
				p.files = []serverFile{pending}
				copy.ID = "53"
			}
			q.Process(t.Context(), id)
			r := pendingReviews(t, a, 1)[0]
			p.files = []serverFile{copy}
			if mode == "preview" || mode == "disappeared" {
				if decision(a, id, "preview", r.Revision) != 200 {
					t.Fatal("preview")
				}
				r = pendingReviews(t, a, 1)[0]
				if r.Maximum == nil || *r.Maximum != 0 {
					t.Fatal("preview missed a free mirror", r)
				}
				if mode == "disappeared" {
					p.files = nil
				}
			}
			if decision(a, id, "approve", r.Revision) != 200 {
				t.Fatal("approve")
			}
			reopenStore(t, a)
			q.Process(t.Context(), id)
			j := job(t, a, id)
			if p.resolves.Load() != 0 || p.posts != 0 {
				t.Fatal("purchased after a mirror appeared")
			}
			if mode == "disappeared" || mode == "pending replaced" {
				if j.Status != "Failed" {
					t.Fatal("lost copy binding", j.Status)
				}
			} else if j.Status != "Completed" || j.Server == nil || j.Server.ID != "52" {
				t.Fatal(j.Status, j.Error)
			}
		})
	}
}

func TestThresholdHardDailyLimit(t *testing.T) {
	for _, kind := range []string{"single", "season", "byte limit", "season byte limit", "changed limit", "new quote"} {
		t.Run(kind, func(t *testing.T) {
			var a *App
			var p *fakeProvider
			var id string
			if strings.HasPrefix(kind, "season") {
				a, p, _ = seasonFixture(t)
				id = seasonJob(t, a)
			} else {
				a, p, _ = fixture(t)
				id = addJob(t, a)
			}
			q := a.Queue
			q.reviewAbove = 1
			size := job(t, a, id).Size
			switch kind {
			case "byte limit", "season byte limit":
				q.dailyBytes = size - 1
			case "new quote", "changed limit":
				q.limits.Daily = size
			default:
				q.limits.Daily = size - 1
			}
			q.Process(t.Context(), id)
			if kind == "changed limit" || kind == "new quote" {
				r := pendingReviews(t, a, 1)[0]
				if !r.CanApprove {
					t.Fatal("exact fit denied")
				}
				if kind == "changed limit" {
					reopenStore(t, a)
					q.limits.Daily--
				} else {
					q.provider = seasonProvider{p, func(s Source) (FileQuote, error) {
						s.Size++
						return FileQuote{Charge: &s.Size, Hash: "fixture"}, nil
					}}
					if decision(a, id, "preview", r.Revision) != 200 {
						t.Fatal("preview")
					}
				}
				r = pendingReviews(t, a, 1)[0]
				if r.CanApprove || !r.CanPreview || !strings.Contains(r.Message, "daily") || decision(a, id, "approve", r.Revision) != 409 {
					t.Fatal("impossible approval", r)
				}
			} else {
				j := job(t, a, id)
				if j.Status != "Failed" || !strings.Contains(j.Error, "daily") {
					t.Fatal(j.Status, j.Error)
				}
				pendingReviews(t, a, 0)
			}
			if p.resolves.Load() != 0 {
				t.Fatal("spent above cap")
			}
		})
	}
}

func TestThresholdArchiveAcrossBudgetDays(t *testing.T) {
	n := len(testData) * 2 / 3
	a, p, id := archiveFixture(t, []string{"Fixture.2026.mkv.001", "Fixture.2026.mkv.002"}, [][]byte{testData[:n], testData[n:]})
	q := a.Queue
	q.limits.Daily, q.reviewAbove = int64(n), int64(n)
	q.Process(t.Context(), id)
	r := pendingReviews(t, a, 1)[0]
	if !r.CanApprove || r.Maximum == nil || *r.Maximum != int64(len(testData)) {
		t.Fatal("each volume fits separately", r)
	}
	q.provider = seasonProvider{p, func(s Source) (FileQuote, error) {
		s.Size++
		return FileQuote{Charge: &s.Size, Hash: "fixture"}, nil
	}}
	if decision(a, id, "preview", r.Revision) != 200 {
		t.Fatal("preview over cap")
	}
	r = pendingReviews(t, a, 1)[0]
	if r.CanApprove || decision(a, id, "approve", r.Revision) != 409 {
		t.Fatal("oversized volume allowed", r)
	}
	q.provider = p
	if decision(a, id, "preview", r.Revision) != 200 {
		t.Fatal("preview restored prices")
	}
	r = pendingReviews(t, a, 1)[0]
	if !r.CanApprove || decision(a, id, "approve", r.Revision) != 200 {
		t.Fatal("archive blocked by total", r)
	}
	q.Process(t.Context(), id)
	j := job(t, a, id)
	if j.Status != "Paused" || j.Volume != 1 || j.RetryAt == 0 || p.resolves.Load() != 1 {
		t.Fatal("expected a budget wait", j)
	}
	reopenStore(t, a)
	q.now = func() time.Time { return time.Unix(j.RetryAt, 0) }
	q.Process(t.Context(), id)
	verifyArchive(t, a, id)
	if p.resolves.Load() != 2 {
		t.Fatal("unexpected repeat purchase")
	}
}

func TestThresholdUnpricedCompletedPart(t *testing.T) {
	n := len(testData) * 2 / 3
	a, p, id := archiveFixture(t, []string{"Fixture.2026.mkv.001", "Fixture.2026.mkv.002"}, [][]byte{testData[:n], testData[n:]})
	q := a.Queue
	q.dailyBytes = int64(n)
	q.provider = seasonProvider{p, func(s Source) (FileQuote, error) {
		if s.Filename == p.rows[0].Filename {
			return FileQuote{Hash: "fixture"}, nil
		}
		return FileQuote{Charge: &s.Size, Hash: "fixture"}, nil
	}}
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Volume != 1 || j.Status != "Failed" {
		t.Fatal(j.Status, j.Error, j.Volume)
	}
	reopenStore(t, a)
	q.reviewAbove = 1
	q.dailyBytes = 0
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	r := pendingReviews(t, a, 1)[0]
	for _, preview := range []bool{false, true} {
		if preview {
			if decision(a, id, "preview", r.Revision) != 200 {
				t.Fatal("preview")
			}
			r = pendingReviews(t, a, 1)[0]
		}
		if r.Maximum == nil || *r.Maximum != int64(len(testData)-n) || !r.CanApprove || r.Files[0].Maximum != nil || r.Files[0].NeedsTransfer {
			t.Fatal("incorrect remaining quote", r)
		}
	}
	if decision(a, id, "approve", r.Revision) != 200 {
		t.Fatal("approve")
	}
	q.Process(t.Context(), id)
	verifyArchive(t, a, id)
	if p.resolves.Load() != 2 {
		t.Fatal("repurchased first volume")
	}
}

func TestThresholdPreviewCopyConflict(t *testing.T) {
	a, p, _ := fixture(t)
	q := a.Queue
	q.reviewAbove = 1
	account := &mirrorAccount{fakeProvider: p, server: true}
	q.provider, q.serverDownloads = account, true
	id := addJob(t, a)
	q.Process(t.Context(), id)
	r := pendingReviews(t, a, 1)[0]
	account.files = []serverFile{finishedMirror(p.rows[0].URL, "42"), finishedMirror(p.rows[0].URL, "43")}
	if decision(a, id, "preview", r.Revision) != 409 || decision(a, id, "approve", r.Revision) != 409 {
		t.Fatal("stale approval allowed")
	}
	reopenStore(t, a)
	r = pendingReviews(t, a, 1)[0]
	slot := q.sabSlot(job(t, a, id))
	if r.Reason != reviewRetry || r.RetryReason != "copy_conflict" || r.CanApprove || slot["retry_reason"] != "copy_conflict" || slot["retry_part"] != 1 || !strings.Contains(slot["error"].(string), "preview") {
		t.Fatal("inconsistent hold", r, slot)
	}
	account.files = account.files[:1]
	if decision(a, id, "preview", r.Revision) != 200 {
		t.Fatal("unique match")
	}
	r = pendingReviews(t, a, 1)[0]
	if !r.CanApprove || r.Maximum == nil || *r.Maximum != 0 || decision(a, id, "approve", r.Revision) != 200 {
		t.Fatal(r)
	}
	q.Process(t.Context(), id)
	if job(t, a, id).Status != "Completed" || p.resolves.Load() != 0 || account.posts != 0 {
		t.Fatal("failed to reuse copy")
	}
}

func TestThresholdMirrorConflict(t *testing.T) {
	for _, phase := range []string{"preview", "after approval"} {
		t.Run(phase, func(t *testing.T) {
			a, p, _, src, id := mirrorJob(t)
			q := a.Queue
			q.reviewAbove = 1
			q.Process(t.Context(), id)
			r := pendingReviews(t, a, 1)[0]
			alternate := src.Mirrors[0].URL
			p.files = []serverFile{finishedMirror(alternate, "41"), finishedMirror(alternate, "42")}
			if phase == "after approval" {
				if decision(a, id, "approve", r.Revision) != 200 {
					t.Fatal("approve")
				}
				q.Process(t.Context(), id)
			} else if decision(a, id, "preview", r.Revision) != 409 {
				t.Fatal("ambiguous mirror")
			}
			reopenStore(t, a)
			r = pendingReviews(t, a, 1)[0]
			if r.Reason != reviewRetry || r.RetryReason != "copy_conflict" || r.CanApprove {
				t.Fatal("missing mirror conflict", r)
			}
			p.files = nil
			if decision(a, id, "preview", r.Revision) == 200 {
				t.Fatal("empty listing cleared conflict")
			}
			p.files = []serverFile{finishedMirror(alternate, "41")}
			if decision(a, id, "preview", r.Revision) != 200 {
				t.Fatal("unique match")
			}
			r = pendingReviews(t, a, 1)[0]
			if r.Message != "" || r.Maximum == nil || *r.Maximum != 0 || decision(a, id, "approve", r.Revision) != 200 {
				t.Fatal("free mirror not available", r)
			}
			q.Process(t.Context(), id)
			if job(t, a, id).Status != "Completed" || p.resolves.Load() != 0 || p.posts != 0 {
				t.Fatal("expected free mirror")
			}
		})
	}
}

func TestThresholdRepeatedIncompletePreview(t *testing.T) {
	a, p, _ := seasonFixture(t)
	q := a.Queue
	id := seasonJob(t, a)
	q.reviewAbove = 3*int64(len(testData)) - 1
	q.Process(t.Context(), id)
	r := pendingReviews(t, a, 1)[0]
	if r.Reason != reviewThreshold {
		t.Fatal(r)
	}
	// Both previews fail on E2, but the second discovers a free E1.
	cheaper := seasonProvider{p, func(s Source) (FileQuote, error) {
		s.Size--
		return FileQuote{Charge: &s.Size, Hash: "fixture"}, nil
	}}
	q.provider = seasonProvider{p, func(s Source) (FileQuote, error) {
		if s.URL == p.rows[2].URL {
			return FileQuote{}, context.DeadlineExceeded
		}
		return cheaper.Check(t.Context(), s)
	}}
	if decision(a, id, "preview", r.Revision) != 409 {
		t.Fatal("first incomplete preview")
	}
	r = pendingReviews(t, a, 1)[0]
	if r.CanApprove || r.Files[0].Previous == nil || *r.Files[0].Previous != p.rows[1].Size-1 {
		t.Fatal(r)
	}
	reopenStore(t, a)
	row := p.rows[1]
	f := finishedMirror(row.URL, "41")
	f.Name = row.Filename
	account := &mirrorAccount{fakeProvider: p, server: true, files: []serverFile{f}, offline: p.rows[2].URL}
	q.serverDownloads = true
	q.provider = account
	if code := decision(a, id, "preview", r.Revision); code != 409 {
		t.Errorf("second incomplete preview returned %d", code)
	}
	next := pendingReviews(t, a, 1)[0]
	if next.CanApprove || next.Revision <= r.Revision || next.Files[0].Previous == nil || *next.Files[0].Previous != 0 {
		t.Error("lost free E1 on incomplete refresh", next)
	}
	if decision(a, id, "reject", next.Revision) != 200 {
		t.Fatal("reject")
	}
	reopenStore(t, a)
	q.provider = cheaper
	id = seasonJob(t, a)
	q.Process(t.Context(), id)
	if p.resolves.Load() != 0 || account.posts != 0 {
		t.Fatal("purchased after a free copy disappeared")
	}
	r = pendingReviews(t, a, 1)[0]
	if r.RetryReason != "price_changed" || r.RetryPart != 1 || r.CanApprove {
		t.Fatal(r)
	}
}

func TestThresholdMirrorAfterWait(t *testing.T) {
	for _, kind := range []string{"quote outage", "budget wait", "enabled later", "no preview", "pinned host offline", "approved budget wait"} {
		t.Run(kind, func(t *testing.T) {
			a, p, _, s, id := mirrorJob(t)
			q := a.Queue
			q.reviewAbove = 1
			switch kind {
			case "quote outage", "pinned host offline":
				p.checkErr = context.DeadlineExceeded
				q.Process(t.Context(), id)
				p.checkErr = nil
				if err := q.Action(id, "retry", false); err != nil {
					t.Fatal(err)
				}
			case "budget wait", "approved budget wait":
				exhaustMirrorBudget(t, a, s.Size)
				if kind == "budget wait" {
					q.reviewAbove = 0
				}
				q.Process(t.Context(), id)
				if kind == "approved budget wait" {
					r := pendingReviews(t, a, 1)[0]
					if decision(a, id, "approve", r.Revision) != 200 {
						t.Fatal("approve")
					}
					q.Process(t.Context(), id)
				}
				reopenStore(t, a)
				q.reviewAbove = 1
				advanceMirrorBudget(t, a, id)
			case "enabled later", "no preview":
				q.serverDownloads = false
			}
			if kind != "approved budget wait" {
				q.Process(t.Context(), id)
			}
			reopenStore(t, a)
			q.serverDownloads = true
			if kind == "pinned host offline" {
				p.offline = s.URL
			} else {
				p.files = []serverFile{finishedMirror(s.Mirrors[1].URL, "52")}
			}
			if kind != "approved budget wait" {
				r := pendingReviews(t, a, 1)[0]
				if r.Reason != reviewThreshold {
					t.Fatal(r.Reason)
				}
				if kind == "pinned host offline" {
					before := p.checks
					if code := decision(a, id, "preview", r.Revision); code != 503 || p.checks != before+1 {
						t.Fatalf("offline preview returned %d after %d checks", code, p.checks-before)
					}
				} else if kind != "no preview" {
					if decision(a, id, "preview", r.Revision) != 200 {
						t.Fatal("preview")
					}
					r = pendingReviews(t, a, 1)[0]
					if r.Maximum == nil || *r.Maximum != 0 {
						t.Error("paid quote despite available mirror")
					}
				}
				if decision(a, id, "approve", r.Revision) != 200 {
					t.Fatal("approve")
				}
			}
			q.Process(t.Context(), id)
			j := job(t, a, id)
			if p.resolves.Load() != 0 || p.posts != 0 {
				t.Fatal("unnecessary purchase", j.Status)
			}
			if kind == "pinned host offline" {
				if j.Status != "Failed" {
					t.Fatal("switched paid host on retry", j.Status)
				}
				p.offline = ""
				if err := q.Action(id, "retry", false); err != nil {
					t.Fatal(err)
				}
				q.Process(t.Context(), id)
				j = job(t, a, id)
				if j.Status != "Completed" || j.SourceID != s.ID || p.resolves.Load() != 1 {
					t.Fatal("could not resume the approved host", j.Status, j.Error)
				}
			} else if j.Status != "Completed" || j.Server == nil || j.Server.ID != "52" {
				t.Fatal(j.Status, j.Error)
			}
		})
	}
}

func TestThresholdAutomaticMirrorRetry(t *testing.T) {
	for _, wait := range []string{"quote outage", "daily budget"} {
		t.Run(wait, func(t *testing.T) {
			a, p, _, s, id := mirrorJob(t)
			q := a.Queue
			q.reviewAbove = s.Size + 1
			if wait == "quote outage" {
				p.checkErr = context.DeadlineExceeded
				q.Process(t.Context(), id)
				p.checkErr = nil
				if err := q.Action(id, "retry", false); err != nil {
					t.Fatal(err)
				}
			} else {
				exhaustMirrorBudget(t, a, s.Size)
				q.Process(t.Context(), id)
				advanceMirrorBudget(t, a, id)
			}
			reopenStore(t, a)
			p.files = []serverFile{finishedMirror(s.Mirrors[1].URL, "52")}
			q.Process(t.Context(), id)
			j := job(t, a, id)
			if j.Status != "Completed" || j.Server == nil || j.Server.ID != "52" || p.resolves.Load() != 0 || p.posts != 0 {
				t.Fatal("automatic retry missed a free mirror", j.Status, j.Error, p.resolves.Load())
			}
		})
	}
}

func exhaustMirrorBudget(t *testing.T, a *App, size int64) {
	t.Helper()
	q := a.Queue
	q.now = func() time.Time { return time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC) }
	q.limits.Daily = size
	if _, err := reserveTransfer(a.Store.db, "earlier", 1, size, q.now()); err != nil {
		t.Fatal(err)
	}
}

func advanceMirrorBudget(t *testing.T, a *App, id string) {
	t.Helper()
	j := job(t, a, id)
	if j.Status != "Paused" || j.RetryAt == 0 {
		t.Fatal("expected a budget wait", j.Status, j.Error)
	}
	a.Queue.now = func() time.Time { return time.Unix(j.RetryAt, 0) }
}

func TestThresholdPendingMirrorAcrossWait(t *testing.T) {
	for _, mode := range []string{"missing", "replaced", "finished", "fallback finished", "fallback moved"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _, s, id := mirrorJob(t)
			q := a.Queue
			q.reviewAbove = 1
			exhaustMirrorBudget(t, a, s.Size)
			raw := s.Mirrors[1].URL
			if strings.HasPrefix(mode, "fallback") {
				p.offline, raw = s.URL, s.URL
			}
			p.files = []serverFile{pendingMirror(raw, "52")}
			q.Process(t.Context(), id)
			r := pendingReviews(t, a, 1)[0]
			if decision(a, id, "approve", r.Revision) != 200 {
				t.Fatal("approve")
			}
			q.Process(t.Context(), id)
			advanceMirrorBudget(t, a, id)
			reopenStore(t, a)
			p.files = []serverFile{finishedMirror(raw, "52")}
			switch mode {
			case "missing":
				p.files = nil
			case "replaced":
				p.files = []serverFile{finishedMirror(raw, "53")}
			case "fallback moved":
				p.files = []serverFile{finishedMirror(s.Mirrors[0].URL, "52")}
			}
			q.Process(t.Context(), id)
			j := job(t, a, id)
			if p.resolves.Load() != 0 || p.posts != 0 {
				t.Fatal("lost pending copy triggered a purchase")
			}
			if strings.HasSuffix(mode, "finished") {
				if j.Status != "Completed" || j.Server == nil || j.Server.ID != "52" {
					t.Fatal("original pending copy not reused", j.Status, j.Error)
				}
			} else if j.Status != "Failed" || j.Server != nil {
				t.Fatal("accepted a different copy after waiting", j.Status, j.Server)
			}
		})
	}
}

type thresholdPurchase struct {
	*mirrorAccount
	paid string
}

func (p *thresholdPurchase) Download(ctx context.Context, hash string, reserve func() error) (string, error) {
	raw, err := p.fakeProvider.Download(ctx, hash, reserve)
	if err == nil {
		p.paid = hash
	}
	return raw, err
}

func TestThresholdPaidFallback(t *testing.T) {
	for _, mode := range []string{"direct", "preview", "approve", "offline"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _, s, id := mirrorJob(t)
			q := a.Queue
			spy := &thresholdPurchase{mirrorAccount: p}
			q.provider, q.reviewAbove, q.serverDownloads = spy, 1, mode != "direct"
			p.offline = s.URL
			q.Process(t.Context(), id)
			r := pendingReviews(t, a, 1)[0]
			p.offline = ""
			if mode == "preview" {
				if decision(a, id, "preview", r.Revision) != 200 {
					t.Fatal("preview")
				}
				r = pendingReviews(t, a, 1)[0]
			}
			if decision(a, id, "approve", r.Revision) != 200 {
				t.Fatal("approve")
			}
			reopenStore(t, a)
			want := s.Mirrors[0].URL
			if mode == "offline" {
				p.offline = want
			}
			q.Process(t.Context(), id)
			j := job(t, a, id)
			if mode == "offline" {
				if j.Status != "Failed" || p.resolves.Load() != 0 || p.posts != 0 {
					t.Fatal("paid on a different host when the fallback went offline")
				}
			} else if j.Status != "Completed" || p.resolves.Load() != 1 || spy.paid != want {
				t.Fatal("did not purchase from the quoted fallback", j.Status, spy.paid)
			}
		})
	}
}

func TestThresholdPendingMirrorAtCapacity(t *testing.T) {
	for _, mode := range []string{"finished", "moved", "late", "late below threshold", "late missing", "late replaced"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _, s, id := mirrorJob(t)
			q := a.Queue
			busy := addProgressJob(t, a, SearchRow{Filename: "Other.mkv", URL: "https://other.test/file"}, s.Size, "tv", false)
			if err := a.Store.Mutate(busy, func(j *Job) error { j.Server = &ServerTransfer{ID: "10"}; return nil }); err != nil {
				t.Fatal(err)
			}
			q.reviewAbove = 1
			raw := s.Mirrors[1].URL
			p.server = true
			if mode == "finished" || mode == "moved" {
				p.files = []serverFile{pendingMirror(raw, "52")}
			}
			if mode == "late below threshold" {
				q.reviewAbove = s.Size + 1
			} else {
				q.Process(t.Context(), id)
				r := pendingReviews(t, a, 1)[0]
				if decision(a, id, "approve", r.Revision) != 200 {
					t.Fatal("approve")
				}
			}
			q.Process(t.Context(), id)
			if q.blocked[id] == nil {
				t.Fatal("expected capacity wait")
			}
			if mode == "moved" {
				raw = s.URL
			}
			p.files = []serverFile{finishedMirror(raw, "52")}
			if mode == "late replaced" {
				p.files = []serverFile{pendingMirror(raw, "52")}
			}
			q.noticeFinished(p.files)
			if mode == "late missing" || mode == "late replaced" {
				if err := q.Action(busy, "pause", false); err != nil {
					t.Fatal(err)
				}
				jobs, err := a.Store.queueJobs()
				if err != nil {
					t.Fatal(err)
				}
				q.prioritizeServerJobs(jobs)
				reopenStore(t, a)
				p.files = nil
				if mode == "late replaced" {
					p.files = []serverFile{finishedMirror(raw, "53")}
				}
			}
			q.Process(t.Context(), id)
			j := job(t, a, id)
			if p.posts != 0 || p.resolves.Load() != 0 {
				t.Fatal("unexpected purchase")
			}
			if mode == "moved" || mode == "late missing" || mode == "late replaced" {
				if j.Status != "Failed" || j.Server != nil {
					t.Fatal("lost copy binding after capacity wait", j.Status)
				}
			} else if j.Status != "Completed" || j.Server == nil || j.Server.ID != "52" {
				t.Fatal("missed finished copy at capacity", j.Status, j.Error)
			}
		})
	}
}

type repricedMirror struct {
	*mirrorAccount
	price int64
}

func (p *repricedMirror) Check(ctx context.Context, s Source) (FileQuote, error) {
	quote, err := p.mirrorAccount.Check(ctx, s)
	if err == nil {
		quote.Charge = &p.price
	}
	return quote, err
}

func TestThresholdMirrorAfterPriceChange(t *testing.T) {
	for _, mode := range []string{"before preview", "after preview", "missing after preview", "no copy"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _, s, id := mirrorJob(t)
			q := a.Queue
			provider := &repricedMirror{mirrorAccount: p, price: s.Size}
			q.provider, q.reviewAbove = provider, 1
			q.Process(t.Context(), id)
			r := pendingReviews(t, a, 1)[0]
			if decision(a, id, "approve", r.Revision) != 200 {
				t.Fatal("approve")
			}
			provider.price++
			q.Process(t.Context(), id)
			r = pendingReviews(t, a, 1)[0]
			if r.RetryReason != "price_changed" || r.CanApprove || p.resolves.Load() != 0 {
				t.Fatal("missing price hold", r)
			}
			reopenStore(t, a)
			ready := finishedMirror(s.Mirrors[1].URL, "52")
			want := provider.price
			if mode == "before preview" || mode == "missing after preview" {
				p.files, want = []serverFile{ready}, 0
			}
			if decision(a, id, "preview", r.Revision) != 200 {
				t.Fatal("preview")
			}
			r = pendingReviews(t, a, 1)[0]
			if r.Maximum == nil || *r.Maximum != want || !r.CanApprove {
				t.Fatal("incorrect refreshed price", r)
			}
			if decision(a, id, "approve", r.Revision) != 200 {
				t.Fatal("reapprove")
			}
			if mode == "after preview" {
				p.files = []serverFile{ready}
			} else if mode == "missing after preview" {
				p.files = nil
			}
			reopenStore(t, a)
			q.Process(t.Context(), id)
			j := job(t, a, id)
			if mode == "no copy" {
				if j.Status != "Completed" || p.resolves.Load() != 1 || p.posts != 0 || j.SourceID != s.ID {
					t.Fatal("approved host did not complete", j.Status, j.Error)
				}
				return
			}
			if p.resolves.Load() != 0 || p.posts != 0 {
				t.Fatal("paid despite a free mirror")
			}
			if mode == "missing after preview" {
				if j.Status != "Failed" || j.Server != nil {
					t.Fatal("ignored missing copy", j.Status)
				}
			} else if j.Status != "Completed" || j.Server == nil || j.Server.ID != "52" {
				t.Fatal("missed free copy after price change", j.Status, j.Error)
			}
		})
	}
}

func TestThresholdSharedReviewWait(t *testing.T) {
	for _, kind := range []string{"correction", "maze"} {
		for _, mode := range []string{"late", "missing", "finished on original", "moved"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				a, p, s, primary, alt := approvalMirrors(t, kind)
				q := a.Queue
				q.reviewAbove = 1
				exhaustMirrorBudget(t, a, s.Size)
				if mode != "late" {
					pending := pendingMirror(s.URL, primary.ID.String())
					pending.Name = s.Filename
					p.files = []serverFile{pending}
					p.offline = s.URL
				}
				id := addReview(t, a, s)
				r := pendingReviews(t, a, 1)[0]
				if r.Reason != s.reviewKind() || decision(a, id, "approve", r.Revision) != 200 {
					t.Fatal(r)
				}
				q.Process(t.Context(), id)
				advanceMirrorBudget(t, a, id)
				reopenStore(t, a)
				p.offline = ""
				p.files = []serverFile{alt}
				switch mode {
				case "missing":
					p.files = nil
				case "finished on original":
					p.files[0] = primary
				case "moved":
					p.files[0].ID = primary.ID
				}
				q.Process(t.Context(), id)
				j := job(t, a, id)
				if p.posts != 0 || p.resolves.Load() != 0 {
					t.Fatal("paid despite a free or missing mirror")
				}
				if mode == "missing" || mode == "moved" {
					if j.Status != "Failed" || j.Server != nil {
						t.Fatal("lost the pending host binding", j.Status)
					}
				} else if j.Status != "Completed" || j.Server == nil || j.Server.ID != p.files[0].ID.String() {
					t.Fatal("missed free copy", j.Status, j.Error)
				}
			})
		}
	}
}

func TestThresholdSharedReviewHost(t *testing.T) {
	for _, kind := range []string{"correction", "maze"} {
		for _, mode := range []string{"alternate", "direct", "preview", "primary offline", "late free"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				a, p, s, primary, _ := approvalMirrors(t, kind)
				q := a.Queue
				spy := &thresholdPurchase{mirrorAccount: p}
				q.reviewAbove, q.provider, q.serverDownloads = 1, spy, mode != "direct"
				if mode != "primary offline" {
					p.offline = s.URL
				}
				id := addReview(t, a, s)
				p.offline = ""
				reopenStore(t, a)
				if dup := addReview(t, a, s); dup != id {
					t.Fatal("duplicate grab lost the original review")
				}
				if mode == "preview" && decision(a, id, "preview", 1) != 200 {
					t.Fatal("preview")
				}
				r := pendingReviews(t, a, 1)[0]
				if decision(a, id, "approve", r.Revision) != 200 {
					t.Fatal(r)
				}
				if mode == "primary offline" {
					p.offline = s.URL
				}
				if mode == "late free" {
					p.files = []serverFile{primary}
				}
				q.Process(t.Context(), id)
				j := job(t, a, id)
				switch mode {
				case "primary offline":
					if j.Status != "Failed" || p.resolves.Load() != 0 || p.posts != 0 {
						t.Fatal("switched away from the approved primary", j.Status)
					}
				case "late free":
					if j.Status != "Completed" || j.Server == nil || j.Server.ID != "12" || p.resolves.Load() != 0 || p.posts != 0 {
						t.Fatal("paid instead of reusing primary", j.Status, j.Error)
					}
				default:
					if j.Status != "Completed" || spy.paid != s.Mirrors[0].URL || p.resolves.Load() != 1 {
						t.Fatal("lost the quoted alternate", j.Status, j.Error)
					}
				}
			})
		}
	}
}

func TestThresholdDisabledMirrorSettings(t *testing.T) {
	for _, setting := range []string{"HOST_FALLBACK_ENABLED", "SERVER_DOWNLOADS_ENABLED"} {
		t.Run(setting, func(t *testing.T) {
			a, p, _, s, id := mirrorJob(t)
			q := a.Queue
			q.reviewAbove = 1
			q.Process(t.Context(), id)
			reopenStore(t, a)
			if setting == "HOST_FALLBACK_ENABLED" {
				q.hostFallback = false
			} else {
				q.serverDownloads = false
			}
			r := pendingReviews(t, a, 1)[0]
			if r.CanApprove || r.CanPreview || !r.CanReject || !strings.Contains(r.Message, setting) {
				t.Error("incorrect approval options", r)
			}
			for _, action := range []string{"preview", "approve"} {
				if code := decision(a, id, action, r.Revision); code != 409 {
					t.Errorf("%s returned %d", action, code)
				}
			}
			q.hostFallback, q.serverDownloads = true, true
			p.files = []serverFile{finishedMirror(s.Mirrors[0].URL, "52")}
			if decision(a, id, "approve", r.Revision) != 200 {
				t.Fatal("review did not survive restoring settings")
			}
			q.Process(t.Context(), id)
			if j := job(t, a, id); j.Status != "Completed" || j.Server == nil || j.Server.ID != "52" || p.resolves.Load() != 0 || p.posts != 0 {
				t.Fatal("failed to reuse mirror after restoring settings", j.Status, j.Error)
			}
		})
	}
}
