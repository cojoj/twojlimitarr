package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

type retryServerQuote struct {
	*mirrorAccount
	check func(Source) FileQuote
}

func (p retryServerQuote) Check(_ context.Context, s Source) (FileQuote, error) {
	return p.check(s), nil
}

func TestRetryEarlyQuote(t *testing.T) {
	for _, mode := range []string{"pause free", "pause cheaper", "shutdown", "listing timeout"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _ := fixture(t)
			q := a.Queue
			q.limits.Reserve = 50 * gib
			id := addJob(t, a)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			price := int64(0)
			if mode == "pause cheaper" {
				price = 1
			}
			account := &mirrorAccount{fakeProvider: p, server: true, listErr: context.DeadlineExceeded}
			q.serverDownloads = true
			q.provider = retryServerQuote{account, func(s Source) FileQuote {
				switch mode {
				case "shutdown":
					cancel()
				case "listing timeout":
					return FileQuote{Charge: &price, Hash: "fixture", Server: true}
				default:
					if err := q.Action(id, "pause", false); err != nil {
						t.Fatal(err)
					}
				}
				return FileQuote{Charge: &price, Hash: "fixture"}
			}}
			q.Process(ctx, id)
			if p.resolves.Load() != 0 || account.posts != 0 {
				t.Fatal("interrupted check submitted")
			}
			reopenStore(t, a)
			q.provider = p
			if mode == "listing timeout" {
				if account.lists != 1 {
					t.Fatal("missing listing")
				}
				account.listErr = nil
				q.provider = account
			}
			switch job(t, a, id).Status {
			case "Paused", "Failed":
				if err := q.Action(id, "resume", false); err != nil {
					t.Fatal(err)
				}
			case "Queued":
			default:
				t.Fatal("unexpected state")
			}
			q.Process(t.Context(), id)
			if p.resolves.Load() != 0 || account.posts != 0 {
				t.Fatal("paid after interrupted quote")
			}
			r := pendingReviews(t, a, 1)[0]
			if r.CanApprove || r.RetryReason != "price_changed" || r.Files[0].Previous == nil || *r.Files[0].Previous != price {
				t.Fatal(r)
			}
		})
	}
}

func TestRetryDeleteDuringLookup(t *testing.T) {
	for _, mode := range []string{"missing", "returns", "conflict"} {
		t.Run(mode, func(t *testing.T) {
			returns := mode == "returns"
			a, p, _ := fixture(t)
			q := a.Queue
			q.limits.Reserve = 50 * gib
			id := addJob(t, a)
			src := job(t, a, id).SourceID
			q.serverDownloads = true
			a.Config.DownloadKey = "client-key"
			account := &mirrorAccount{fakeProvider: p, server: true, files: []serverFile{finishedMirror(p.rows[0].URL, "41")}}
			if mode == "conflict" {
				account.files = append(account.files, finishedMirror(p.rows[0].URL, "42"))
			}
			q.provider = pauseAfterListing{account, func() {
				reviewRequest(a, a.Config.DownloadKey, "POST", "/api?mode=queue&name=delete&value="+id, "")
				if !job(t, a, id).Archived {
					t.Fatal("delete did not take effect")
				}
				if _, err := q.Add(t.Context(), src, false, ""); err == nil {
					t.Error("released claim while lookup still active")
				}
			}}
			q.Process(t.Context(), id)
			if !job(t, a, id).Archived || account.posts != 0 {
				t.Fatal("deleted job ran")
			}
			reopenStore(t, a)
			if !returns {
				account.files = nil
			}
			q.provider = account
			next := addJob(t, a)
			q.Process(t.Context(), next)
			j := job(t, a, next)
			if account.posts != 0 || p.resolves.Load() != 0 || j.needsApproval() == returns || (j.Status == "Completed") != returns {
				t.Fatal("lost copy evidence", j.Status, account.posts)
			}
		})
	}
}

func TestRetryCancelledPreview(t *testing.T) {
	for _, cost := range []int64{0, 1, 2 * int64(len(testData))} {
		t.Run(fmt.Sprint(cost), func(t *testing.T) {
			a, p, _ := fixture(t)
			q := a.Queue
			id := addJob(t, a)
			p.err = context.DeadlineExceeded
			q.Process(t.Context(), id)
			p.err = nil
			r := pendingReviews(t, a, 1)[0]
			if !r.CanApprove {
				t.Fatal("expected prior quote")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			account := &mirrorAccount{fakeProvider: p, server: true, files: []serverFile{finishedMirror(p.rows[0].URL, "41")}}
			q.serverDownloads = true
			if cost == 0 {
				q.provider = pauseAfterListing{account, cancel}
			} else {
				q.provider = seasonProvider{p, func(s Source) (FileQuote, error) {
					cancel()
					return FileQuote{Hash: "fixture", Charge: &cost}, nil
				}}
			}
			if _, err := q.preview(ctx, id, fmt.Sprint(r.Revision)); err == nil || ctx.Err() == nil {
				t.Fatal("preview was not cancelled")
			}
			reopenStore(t, a)
			next := pendingReviews(t, a, 1)[0]
			if cost > *r.Maximum {
				if next.Maximum == nil || *next.Maximum != *r.Maximum {
					t.Fatal("cancelled preview raised ceiling", next)
				}
				return
			}
			if next.Revision == r.Revision || next.CanApprove || decision(a, id, "approve", r.Revision) != 409 || next.Files[0].Previous == nil || *next.Files[0].Previous != cost {
				t.Fatal("old quote survived", next)
			}
			q.provider = p
			if decision(a, id, "preview", next.Revision) != 200 || p.resolves.Load() != 1 || account.posts != 0 {
				t.Fatal("could not safely refresh")
			}
		})
	}
}

func TestRetryRejectedConflict(t *testing.T) {
	for _, returns := range []bool{false, true} {
		t.Run(fmt.Sprintf("returns=%t", returns), func(t *testing.T) {
			a, p, _ := fixture(t)
			q := a.Queue
			id := addJob(t, a)
			q.serverDownloads = true
			account := &mirrorAccount{fakeProvider: p, server: true, files: []serverFile{finishedMirror(p.rows[0].URL, "41"), finishedMirror(p.rows[0].URL, "42")}}
			q.provider = account
			q.Process(t.Context(), id)
			r := pendingReviews(t, a, 1)[0]
			if !r.CanReject || decision(a, id, "reject", r.Revision) != 200 {
				t.Fatal(r)
			}
			if err := a.Store.prune(time.Now().Add(48 * time.Hour)); err != nil {
				t.Fatal(err)
			}
			reopenStore(t, a)
			expireResults(a.Config.Accounts)
			if returns {
				account.files = account.files[:1]
			} else {
				account.files = nil
			}
			next := addJob(t, a)
			q.Process(t.Context(), next)
			if account.posts != 0 || p.resolves.Load() != 0 {
				t.Fatal("paid after rejection")
			}
			if returns {
				if job(t, a, next).Status != "Completed" {
					t.Fatal("did not reuse returning copy")
				}
				return
			}
			r = pendingReviews(t, a, 1)[0]
			if r.CanApprove || r.ChargePossible {
				t.Fatal("conflict is not a debit", r)
			}
			approveRetry(t, a, next)
			q.Process(t.Context(), next)
			if account.posts != 1 {
				t.Fatal("expected one explicitly approved submission")
			}
		})
	}
}

func TestRetryRegrabPrices(t *testing.T) {
	for _, title := range []bool{false, true} {
		for _, cost := range []int64{1, 2, 3} {
			t.Run(fmt.Sprintf("title=%t/cost=%d", title, cost), func(t *testing.T) {
				var a *App
				var p *fakeProvider
				var id string
				if title {
					var src Source
					a, p, src = reviewFixture(t, "maze")
					id = addReview(t, a, src)
					if decision(a, id, "approve", 1) != 200 {
						t.Fatal("approve title")
					}
				} else {
					a, p, _ = fixture(t)
					id = addJob(t, a)
				}
				q := a.Queue
				price := int64(2)
				q.provider = seasonProvider{p, func(s Source) (FileQuote, error) { return FileQuote{Charge: &price, Hash: "fixture"}, nil }}
				p.err = context.DeadlineExceeded
				q.Process(t.Context(), id)
				p.err = nil
				j := job(t, a, id)
				if p.resolves.Load() != 1 || !j.needsApproval() {
					t.Fatal("expected uncertain attempt")
				}
				if err := q.action(id, "delete", true, fmt.Sprint(j.ReviewRevision)); err != nil {
					t.Fatal(err)
				}
				reopenStore(t, a)
				price = cost
				next, err := q.Add(t.Context(), j.SourceID, false, j.Category)
				if err != nil {
					t.Fatal(err)
				}
				q.Process(t.Context(), next)
				r := pendingReviews(t, a, 1)[0]
				if !r.ChargePossible || !r.Files[0].PriorCharge || r.Files[0].Previous == nil || *r.Files[0].Previous != 2 || r.CanApprove != (cost <= 2) {
					t.Fatal(r)
				}
				if cost > 2 {
					if r.Maximum == nil || *r.Maximum != 2 || r.RetryReason != "price_changed" || decision(a, next, "approve", r.Revision) != 409 || decision(a, next, "preview", r.Revision) != 200 {
						t.Fatal("increase skipped preview", r)
					}
					r = pendingReviews(t, a, 1)[0]
				}
				if r.Maximum == nil || *r.Maximum != cost || p.resolves.Load() != 1 || decision(a, next, "approve", r.Revision) != 200 {
					t.Fatal(r)
				}
				q.Process(t.Context(), next)
				if job(t, a, next).Status != "Completed" || p.resolves.Load() != 2 {
					t.Fatal("explicit approval failed")
				}
			})
		}
	}
}

func TestRetryUpgradeTitleHistory(t *testing.T) {
	for _, approved := range []bool{false, true} {
		t.Run(fmt.Sprintf("approved=%t", approved), func(t *testing.T) {
			a, p, src := reviewFixture(t, "maze")
			q := a.Queue
			id := addReview(t, a, src)
			if decision(a, id, "approve", 1) != 200 {
				t.Fatal("approve")
			}
			p.err = context.DeadlineExceeded
			q.Process(t.Context(), id)
			p.err = nil
			j := job(t, a, id)
			if err := q.action(id, "delete", true, fmt.Sprint(j.ReviewRevision)); err != nil {
				t.Fatal(err)
			}
			next := addReview(t, a, src)
			if approved && decision(a, next, "approve", 1) != 200 {
				t.Fatal("approve second grab")
			}
			// Schema 10 knew the old job's attempt, but did not link it to a new title grab.
			if err := a.Store.Mutate(next, func(j *Job) error { j.PriorCosts = nil; return nil }); err != nil {
				t.Fatal(err)
			}
			migrateRetryFixture(t, a)
			reopenStore(t, a)
			if q.Process(t.Context(), next) || p.resolves.Load() != 1 {
				t.Fatal("ran previously approved re-grab")
			}
			r := pendingReviews(t, a, 1)[0]
			if !r.ChargePossible || !r.Files[0].PriorCharge || r.CanReject || r.CanApprove || r.Revision <= 1 || decision(a, next, "approve", 1) != 409 {
				t.Fatal("missing migrated warning", r)
			}
			if decision(a, next, "preview", r.Revision) != 200 {
				t.Fatal("preview")
			}
			r = pendingReviews(t, a, 1)[0]
			if decision(a, next, "approve", r.Revision) != 200 {
				t.Fatal("approve after upgrade")
			}
			q.Process(t.Context(), next)
			if job(t, a, next).Status != "Completed" || p.resolves.Load() != 2 {
				t.Fatal("review did not release job")
			}
		})
	}
}

func TestRetryUpgradeMixedArchive(t *testing.T) {
	for _, submitted := range []bool{false, true} {
		t.Run(fmt.Sprintf("submitted=%t", submitted), func(t *testing.T) {
			b := zipFixture(t, "file.mkv")
			n := len(b) * 2 / 3
			a, p, id := archiveFixture(t, []string{"Fixture.2026.zip.001", "Fixture.2026.zip.002"}, [][]byte{b[:n], b[n:]})
			q := a.Queue
			q.limits.Daily = int64(len(b) - n)
			q.serverDownloads = true
			f := finishedMirror(p.rows[0].URL, "41")
			f.Name, f.Size = p.rows[0].Filename, json.Number(fmt.Sprint(n))
			q.provider = retryServerQuote{&mirrorAccount{fakeProvider: p, files: []serverFile{f}}, func(s Source) FileQuote {
				return FileQuote{Hash: "fixture", Charge: &s.Size, Server: s.URL == p.rows[0].URL}
			}}
			if !submitted {
				if _, err := a.Store.db.Exec("INSERT INTO transfer_attempts(job_id,day,bytes) VALUES(?,?,?)", "other", q.now().In(warsaw).Format(time.DateOnly), q.limits.Daily); err != nil {
					t.Fatal(err)
				}
			}
			q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if p.resolves.Load() == 0 {
					return responseFor(b[:n], 200, nil), nil
				}
				if submitted && p.resolves.Load() == 1 {
					return responseFor(nil, 403, nil), nil
				}
				return responseFor(b[n:], 200, nil), nil
			})
			q.Process(t.Context(), id)
			j := job(t, a, id)
			if j.Volume != 1 || submitted != j.needsApproval() {
				t.Fatal("setup", j.Status, j.Error)
			}
			// A v0.22 retry cleared the attempt ID before it hit the daily limit.
			until := nextMidnight(q.now().In(warsaw)).Unix()
			if err := a.Store.Mutate(id, func(j *Job) error {
				j.Status, j.Error, j.RetryAt = "Paused", dailyLimitMessage, until
				j.TransferCosts, j.PriorCosts, j.AttemptID = nil, nil, 0
				j.ReviewKind, j.RetryReason, j.ReviewRevision, j.TitleReview = "", "", 0, false
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			migrateRetryFixture(t, a)
			q.now = func() time.Time { return time.Unix(until+1, 0) }
			q.Process(t.Context(), id)
			if submitted {
				if p.resolves.Load() != 1 {
					t.Fatal("paid twice for the second volume")
				}
				approveRetry(t, a, id)
				q.Process(t.Context(), id)
			}
			want := 1
			if submitted {
				want++
			}
			if job(t, a, id).Status != "Completed" || int(p.resolves.Load()) != want {
				t.Fatal("failed to finish the second part", job(t, a, id).Error, p.resolves.Load())
			}
		})
	}
}

func TestRetryMirrorQuoteBeforeListingFailure(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("fallback=%t", fallback), func(t *testing.T) {
			a, p, _, src, id := mirrorJob(t)
			q := a.Queue
			if fallback {
				p.offline = src.URL
				p.refreshErr = context.DeadlineExceeded
			} else {
				p.listErr = context.DeadlineExceeded
			}
			q.provider = retryFreeMirror{p}
			q.Process(t.Context(), id)
			if job(t, a, id).Status != "Failed" || p.resolves.Load() != 0 {
				t.Fatal("lookup setup")
			}
			reopenStore(t, a)
			p.listErr, p.refreshErr = nil, nil
			q.provider = p
			if err := q.Action(id, "retry", false); err != nil {
				t.Fatal(err)
			}
			q.Process(t.Context(), id)
			if p.resolves.Load() != 0 || p.posts != 0 || !job(t, a, id).needsApproval() {
				t.Fatal("lost grouped zero price")
			}
		})
	}
}

type retryFreeMirror struct{ *mirrorAccount }

func (p retryFreeMirror) Check(ctx context.Context, s Source) (FileQuote, error) {
	quote, err := p.mirrorAccount.Check(ctx, s)
	quote.Charge = new(int64)
	return quote, err
}

func TestRetryPreviewQuoteBeforeListingFailure(t *testing.T) {
	a, p, _ := fixture(t)
	id := addJob(t, a)
	q := a.Queue
	p.err = context.DeadlineExceeded
	q.Process(t.Context(), id)
	p.err = nil
	r := pendingReviews(t, a, 1)[0]
	account := &mirrorAccount{fakeProvider: p, listErr: context.DeadlineExceeded}
	q.serverDownloads = true
	q.provider = retryServerQuote{account, func(s Source) FileQuote { return FileQuote{Server: true, Charge: new(int64), Hash: "fixture"} }}
	if decision(a, id, "preview", r.Revision) == 200 {
		t.Fatal("incomplete preview")
	}
	reopenStore(t, a)
	if decision(a, id, "approve", r.Revision) != 409 {
		t.Fatal("stale paid preview accepted")
	}
}
