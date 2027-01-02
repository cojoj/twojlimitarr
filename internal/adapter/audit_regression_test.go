package adapter

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type delayedAck struct {
	*fakeProvider
	reserved, reply chan struct{}
}

func (p delayedAck) Download(ctx context.Context, hash string, reserve func() error) (string, error) {
	raw, err := p.fakeProvider.Download(ctx, hash, reserve)
	close(p.reserved)
	<-p.reply
	return raw, err
}

func TestAuditLateReplyDuringPause(t *testing.T) {
	for _, outcome := range []string{"accepted", "uncertain"} {
		t.Run(outcome, func(t *testing.T) {
			a, p, _ := fixture(t)
			id := addJob(t, a)
			q := a.Queue
			q.limits.Reserve = 50 * gib
			if outcome == "uncertain" {
				p.err = context.DeadlineExceeded
			}
			held := delayedAck{p, make(chan struct{}), make(chan struct{})}
			q.provider = held
			done := make(chan struct{})
			go func() { defer close(done); q.Process(t.Context(), id) }()
			select {
			case <-held.reserved:
			case <-done:
				t.Fatal("worker exited before submission")
			}
			release := func() { close(held.reply); <-done }
			defer func() {
				if release != nil {
					release()
				}
			}()
			if err := q.Action(id, "pause", false); err != nil {
				t.Fatal(err)
			}
			old := pendingReviews(t, a, 1)[0]
			if old.CanApprove || old.CanReject || old.CanPreview || old.PriorAttempt != "uncertain" || decision(a, id, "approve", old.Revision) != 409 {
				t.Fatal("decision offered during cancellation", old)
			}
			release()
			release = nil
			reopenStore(t, a)
			current := pendingReviews(t, a, 1)[0]
			if !current.CanApprove || current.PriorAttempt != outcome || current.Files[0].History.Attempts[0].Outcome != outcome || q.Process(t.Context(), id) {
				t.Fatal(current)
			}
			if outcome == "accepted" && (current.Revision <= old.Revision || decision(a, id, "approve", old.Revision) != 409) {
				t.Fatal("stale approval after acknowledgement", old, current)
			}
			if p.resolves.Load() != 1 {
				t.Fatal("unexpected repeat submission")
			}
			p.err = nil
			q.provider = p
			approveRetry(t, a, id)
			q.Process(t.Context(), id)
			if job(t, a, id).Status != "Completed" || p.resolves.Load() != 2 {
				t.Fatal("expected exactly one authorized retry")
			}
		})
	}
}

func TestAuditContradictoryReply(t *testing.T) {
	for _, mode := range []string{"server", "qnap"} {
		for _, status := range []string{`"logged":false`, `"message":"denied"`, `"logged":false,"message":"denied"`, "file denial", "file logout"} {
			t.Run(mode+"/"+status, func(t *testing.T) {
				f := newServerFixture(t)
				f.mode = mode
				if mode == "qnap" {
					f.flag = "0"
				}
				switch status {
				case "file denial":
					f.reply = `{"file":{"message":"denied","url":"https://direct.twojlimit.pl/fixture"}}`
				case "file logout":
					f.reply = `{"file":{"logged":false,"message":"success","url":"https://direct.twojlimit.pl/fixture"}}`
				default:
					f.reply = `{` + status + `,"file":{"message":"success","url":"https://direct.twojlimit.pl/fixture"}}`
				}
				f.list = func() string {
					if f.starts == 0 {
						return serverList()
					}
					return serverList(serverRow(`"finish"`))
				}
				j := f.process(t)
				r := historyFor(t, f.a, "", 1).Attempts[0]
				if j.Status != "Failed" || f.starts != 1 || f.gets != 0 || r.Outcome != "uncertain" || r.Reserved != int64(len(testData)) || reportFor(t, f.a, "").Budget.Used != r.Reserved {
					t.Fatal(j.Status, f.starts, f.gets, r)
				}
				if mode == "qnap" {
					if review := pendingReviews(t, f.a, 1)[0]; review.PriorAttempt != "uncertain" || !review.ChargePossible {
						t.Fatal(review)
					}
				} else {
					if err := f.a.Queue.Action(j.ID, "retry", false); err != nil {
						t.Fatal(err)
					}
					if j = f.process(t); j.Status != "Completed" || f.starts != 1 || f.gets != 1 {
						t.Fatal("failed to reconcile server copy", j.Status, j.Error)
					}
					if historyFor(t, f.a, "", 1).Attempts[0].Outcome != "uncertain" {
						t.Fatal("polling invented an acknowledgement")
					}
				}
			})
		}
	}
}

func TestAuditRegrabPriorPurchase(t *testing.T) {
	for _, tc := range []string{"accepted", "newer timeout", "free copy", "expired"} {
		t.Run(tc, func(t *testing.T) {
			a, p, _ := fixture(t)
			q := a.Queue
			id := addJob(t, a)
			q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return responseFor(nil, 403, nil), nil })
			q.Process(t.Context(), id)
			remove := func(id string) {
				t.Helper()
				r := pendingReviews(t, a, 1)[0]
				if err := q.action(id, "delete", true, fmt.Sprint(r.Revision)); err != nil {
					t.Fatal(err)
				}
			}
			expected := "accepted"
			posts := int32(1)
			if tc == "newer timeout" {
				approveRetry(t, a, id)
				p.err = context.DeadlineExceeded
				q.Process(t.Context(), id)
				p.err = nil
				expected = "uncertain"
				posts++
			}
			remove(id)
			if tc == "free copy" {
				f := &mirrorAccount{fakeProvider: p, server: true, files: []serverFile{finishedMirror(source(t, a).URL, "42")}}
				q.provider = f
				q.serverDownloads = true
				free := addJob(t, a)
				q.Process(t.Context(), free)
				if historyFor(t, a, "", 2).Attempts[0].Outcome != "reused" {
					t.Fatal("missing reuse")
				}
				if err := q.Action(free, "delete", true); err != nil {
					t.Fatal(err)
				}
				q.provider = p
			}
			if tc == "expired" {
				if err := a.Store.prune(time.Now().Add(24 * time.Hour)); err != nil {
					t.Fatal(err)
				}
				expireResults(a.Config.Accounts)
				expected = "uncertain"
			}
			reopenStore(t, a)
			next := addJob(t, a)
			q.Process(t.Context(), next)
			r := pendingReviews(t, a, 1)[0]
			if r.ID != next || r.PriorAttempt != expected || !r.ChargePossible || !r.Files[0].PriorCharge || p.resolves.Load() != posts || q.Process(t.Context(), next) {
				t.Fatal("lost prior purchase", r, p.resolves.Load())
			}
		})
	}
}

func TestAuditMirrorQuote(t *testing.T) {
	for _, which := range []string{"primary", "fallback", "other"} {
		t.Run(which, func(t *testing.T) {
			a, p, _, src, id := mirrorJob(t)
			if which == "fallback" {
				p.offline = src.URL
				p.afterSelection = []serverFile{finishedMirror(src.Mirrors[0].URL, "43")}
			} else {
				raw := src.URL
				if which == "other" {
					raw = src.Mirrors[1].URL
				}
				p.files = []serverFile{finishedMirror(raw, "42")}
			}
			a.Queue.Process(t.Context(), id)
			r := historyFor(t, a, "", 1).Attempts[0]
			if job(t, a, id).Status != "Completed" || r.Outcome != "reused" || r.Reserved != 0 || p.posts != 0 || p.resolves.Load() != 0 || reportFor(t, a, "").Totals.Quoted != 0 {
				t.Fatal(r)
			}
			if which == "other" {
				if r.Quoted != nil {
					t.Fatal("copied the primary quote to another host")
				}
			} else if r.Quoted == nil || *r.Quoted != src.Size {
				t.Fatal("missing quote", r)
			}
		})
	}
}

func TestAuditCutoffRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p, _ := fixture(t)
		q := a.Queue
		id := addJob(t, a)
		q.limits.Daily = gib
		if err := a.Store.Mutate(id, func(j *Job) error { j.Status = "Downloading"; return nil }); err != nil {
			t.Fatal(err)
		}
		src := source(t, a)
		now := time.Date(2026, 12, 21, 23, 59, 59, 0, warsaw).Add(-apiTimeout)
		var calls int
		response := make(chan *httptest.ResponseRecorder, 1)
		q.now = func() time.Time {
			calls++
			if calls == 2 {
				go func() { response <- transferRequest(a, "GET", attemptsPath, a.Config.APIKey) }()
				synctest.Wait()
				return now.Add(2 * time.Second)
			}
			return now
		}
		if _, err := q.resolve(t.Context(), id, &src, false); err == nil || p.resolves.Load() != 0 || calls < 2 {
			t.Fatal("expected cutoff without submission", err)
		}
		w := <-response
		if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"attempts":[]}` {
			t.Fatal("observed rolled-back reservation", w.Code, w.Body)
		}
	})
}

func TestAuditFileLookupErrors(t *testing.T) {
	a, _, _ := fixture(t)
	id := addJob(t, a)
	path := attemptsPath + "?file_job_id=" + id + "&part=1"
	check := func(path string, code int) {
		t.Helper()
		w := transferRequest(a, "GET", path, a.Config.APIKey)
		if w.Code != code || (code == 503 && !strings.Contains(w.Body.String(), "transfer history unavailable")) {
			t.Fatal(w.Code, w.Body)
		}
	}
	check(path, 200)
	check(strings.Replace(path, id, "SABnzbd_nzo_"+strings.Repeat("0", 32), 1), 404)
	check(path+"0", 404)
	if _, err := a.Store.db.Exec("UPDATE sources SET data='invalid' WHERE id=?", job(t, a, id).SourceID); err != nil {
		t.Fatal(err)
	}
	check(path, 503)
	check(attemptsPath+"?job_id="+id, 200)
	if err := a.Store.Close(); err != nil {
		t.Fatal(err)
	}
	check(path, 503)
}

func TestAuditFileLookupCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, _ := fixture(t)
		id := addJob(t, a)
		conn, err := a.Store.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, "GET", attemptsPath+"?file_job_id="+id+"&part=1", nil)
		req.Header.Set("X-Api-Key", a.Config.APIKey)
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() { defer close(done); a.ServeHTTP(w, req) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case <-done:
			if w.Code != 503 {
				t.Fatal(w.Code, w.Body)
			}
		default:
			t.Fatal("cancelled lookup still waiting for the database")
		}
	})
}

func TestAuditIndependentMirrorPurchases(t *testing.T) {
	a, p, _, group := mirrorFixture(t)
	q := a.Queue
	q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return responseFor(nil, http.StatusForbidden, nil), nil })
	for _, file := range []Source{group, group.withMirror(0)} {
		file.Mirrors = nil
		single, err := a.Store.SaveSource(file)
		if err != nil {
			t.Fatal(err)
		}
		id, err := q.Add(t.Context(), single.ID, false, "tv")
		if err != nil {
			t.Fatal(err)
		}
		q.Process(t.Context(), id)
		r := pendingReviews(t, a, 1)[0]
		if r.PriorAttempt != "accepted" {
			t.Fatal(r)
		}
		if err := q.action(id, "delete", true, fmt.Sprint(r.Revision)); err != nil {
			t.Fatal(err)
		}
	}
	id, err := q.Add(t.Context(), group.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	r := pendingReviews(t, a, 1)[0]
	if r.PriorAttempt != "uncertain" || len(r.Files[0].History.Attempts) != 2 || !r.ChargePossible || p.resolves.Load() != 2 {
		t.Fatal("grouped mirrors must not select an arbitrary purchase", r)
	}
}

func TestAuditRetentionInvalidatesLinkedReview(t *testing.T) {
	a, p, _ := fixture(t)
	q := a.Queue
	id := addJob(t, a)
	transport := q.client.Transport
	q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return responseFor(nil, http.StatusForbidden, nil), nil })
	q.Process(t.Context(), id)
	first := pendingReviews(t, a, 1)[0]
	if err := q.action(id, "delete", true, fmt.Sprint(first.Revision)); err != nil {
		t.Fatal(err)
	}
	q.client.Transport = transport
	next := addJob(t, a)
	q.Process(t.Context(), next)
	old := pendingReviews(t, a, 1)[0]
	if old.PriorAttempt != "accepted" || !old.CanApprove {
		t.Fatal(old)
	}
	cutoff := q.now().Add(time.Hour)
	// A failed cleanup must preserve both the revision and the evidence.
	if _, err := a.Store.db.Exec("CREATE TRIGGER stop_prune BEFORE DELETE ON transfer_audit BEGIN SELECT RAISE(ABORT,'test'); END"); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.prune(cutoff); err == nil {
		t.Fatal("expected retention failure")
	}
	if _, err := a.Store.db.Exec("DROP TRIGGER stop_prune"); err != nil {
		t.Fatal(err)
	}
	if r := pendingReviews(t, a, 1)[0]; r.Revision != old.Revision || r.PriorAttempt != "accepted" {
		t.Fatal(r)
	}
	if err := a.Store.prune(cutoff); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
	current := pendingReviews(t, a, 1)[0]
	if current.Revision <= old.Revision || current.PriorAttempt != "uncertain" || len(current.Files[0].History.Attempts) != 0 || !current.ChargePossible {
		t.Fatal(current)
	}
	if decision(a, next, "approve", old.Revision) != 409 || q.Process(t.Context(), next) || p.resolves.Load() != 1 {
		t.Fatal("stale revision allowed another purchase")
	}
	if err := a.Store.prune(cutoff); err != nil {
		t.Fatal(err)
	}
	if decision(a, next, "approve", current.Revision) != 200 {
		t.Fatal("cleanup without further expiry changed the review")
	}
	q.Process(t.Context(), next)
	if job(t, a, next).Status != "Completed" || p.resolves.Load() != 2 {
		t.Fatal("expected one approved retry")
	}
}

func TestAuditAcknowledgementAcrossPriceReview(t *testing.T) {
	a, p, _ := fixture(t)
	q := a.Queue
	q.limits.Reserve = 50 * gib
	id := addJob(t, a)
	q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return responseFor(nil, http.StatusForbidden, nil), nil })
	q.Process(t.Context(), id)
	approveRetry(t, a, id)
	price := int64(len(testData)) + 100
	q.provider = pricedProvider{p, &price}
	q.Process(t.Context(), id)
	reopenStore(t, a)
	r := pendingReviews(t, a, 1)[0]
	if r.PriorAttempt != "accepted" || r.CanApprove || r.RetryReason != "price_changed" || r.Files[0].History.Attempts[0].Outcome != "accepted" {
		t.Fatal(r)
	}
	if decision(a, id, "preview", r.Revision) != 200 {
		t.Fatal("preview failed")
	}
	if r = pendingReviews(t, a, 1)[0]; r.PriorAttempt != "accepted" || !r.CanApprove || *r.Maximum != price {
		t.Fatal(r)
	}
	approveRetry(t, a, id)
	q.limits.Reserve = 100 * gib
	q.Process(t.Context(), id)
	if job(t, a, id).Status != "Failed" || p.resolves.Load() != 1 {
		t.Fatal("reserve failed")
	}
	q.limits.Reserve = 50 * gib
	price++
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if r = pendingReviews(t, a, 1)[0]; r.PriorAttempt != "accepted" || p.resolves.Load() != 1 {
		t.Fatal(r)
	}
	approveRetry(t, a, id)
	p.err = context.DeadlineExceeded
	q.Process(t.Context(), id)
	reopenStore(t, a)
	r = pendingReviews(t, a, 1)[0]
	items := r.Files[0].History.Attempts
	if r.PriorAttempt != "uncertain" || p.resolves.Load() != 2 || len(items) != 2 || items[0].Outcome != "uncertain" || items[1].Outcome != "accepted" {
		t.Fatal(r, items)
	}
}

func TestAuditIncompleteFileIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		pack        bool
	}{
		{"missing URL", "$.url", false},
		{"missing part URL", "$.parts[0].URL", true},
		{"missing part size", "$.parts[0].Size", true},
		{"missing part name", "$.parts[0].Filename", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var a *App
			var p *fakeProvider
			var id string
			if tc.pack {
				a, p, _ = seasonFixture(t)
				id = seasonJob(t, a)
			} else {
				a, p, _ = fixture(t)
				id = addJob(t, a)
			}
			p.err = context.DeadlineExceeded
			a.Queue.Process(t.Context(), id)
			p.err = nil
			if _, err := a.Store.db.Exec("UPDATE sources SET data=json_remove(CAST(data AS TEXT),?) WHERE id=?", tc.field, job(t, a, id).SourceID); err != nil {
				t.Fatal(err)
			}
			historyFor(t, a, "?job_id="+id, 1)
			path := attemptsPath + "?file_job_id=" + id + "&part="
			if w := transferRequest(a, "GET", path+"1", a.Config.APIKey); w.Code != 503 {
				t.Fatal(w.Code, w.Body)
			}
			r := pendingReviews(t, a, 1)[0]
			if !r.ChargePossible || !r.Files[0].History.Unavailable || r.CanApprove || r.CanPreview || decision(a, id, "approve", r.Revision) != 409 || decision(a, id, "preview", r.Revision) != 409 || p.resolves.Load() != 1 {
				t.Fatal(r)
			}
			if tc.pack {
				historyFor(t, a, "?file_job_id="+id+"&part=2", 0)
				if r.Files[1].History.Unavailable {
					t.Fatal("unaffected part history lost")
				}
			}
		})
	}
}

func TestAuditPinnedMirrorQuoteAfterRollover(t *testing.T) {
	for _, quoted := range []bool{false, true} {
		t.Run(fmt.Sprintf("quoted=%t", quoted), func(t *testing.T) {
			a, p, _, src, id := mirrorJob(t)
			q := a.Queue
			q.dailyBytes = gib
			if err := a.Store.Mutate(id, func(j *Job) error {
				j.Status = "Downloading"
				j.MirrorLookup = &mirrorLookup{}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			raw := src.Mirrors[0].URL
			if quoted {
				raw = src.URL
			}
			p.files = []serverFile{finishedMirror(raw, "43")}
			now := time.Date(2026, 12, 21, 23, 59, 59, 0, time.UTC).Add(-apiTimeout)
			q.now = func() time.Time { before := now; now = now.Add(apiTimeout + 2*time.Second); return before }
			if _, err := q.resolve(t.Context(), id, &src, true); err == nil {
				t.Fatal("expected midnight deferral")
			}
			historyFor(t, a, "", 0)
			reopenStore(t, a)
			q.Process(t.Context(), id)
			entry := historyFor(t, a, "", 1).Attempts[0]
			if job(t, a, id).Status != "Completed" || entry.Outcome != "reused" || entry.Reserved != 0 || p.posts != 0 || p.resolves.Load() != 0 || p.checks != 1 {
				t.Fatal(entry, p.checks)
			}
			if (entry.Quoted != nil) != quoted || quoted && *entry.Quoted != src.Size {
				t.Fatal("wrong mirror quote", entry)
			}
		})
	}
}
