package adapter

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestReserveReboundAfterRefill(t *testing.T) {
	for _, outcome := range []string{"accepted", "uncertain"} {
		for _, old := range []int64{70, 60, 55} {
			t.Run(fmt.Sprintf("%s/old=%d", outcome, old), func(t *testing.T) {
				a, p := standalone(t)
				q := a.Queue
				now := q.now()
				q.now = func() time.Time { return now }
				q.limits.Reserve = 50 * gib
				provider := &balanceProvider{p, old * gib, 40 * gib}
				q.provider = provider
				first := addProgressJob(t, a, p.rows[1], int64(len(testData)), "movies", false)
				q.Process(t.Context(), first)
				provider.balance = 100 * gib
				if err := q.Action(first, "retry", false); err != nil {
					t.Fatal(err)
				}
				q.Process(t.Context(), first)
				now = now.Add(31 * time.Second)
				if outcome == "uncertain" {
					p.err = context.DeadlineExceeded
				}
				q.Process(t.Context(), first)
				p.err = nil
				if p.resolves.Load() != 1 || (outcome == "uncertain") != strings.Contains(job(t, a, first).Error, "uncertain") {
					t.Fatal("expected one submission after a confirmed refill")
				}

				// One old pre-refill reading arrives before the 40 GiB debit posts.
				provider.balance, provider.charge = old*gib, 30*gib
				next := addProgressJob(t, a, p.rows[4], int64(len(testData)), "tv", false)
				q.Process(t.Context(), next)
				provider.balance = 100 * gib
				for range 2 {
					reopenStore(t, a)
					now = now.Add(31 * time.Second)
					if job(t, a, next).Status == "Failed" {
						if err := q.Action(next, "retry", false); err != nil {
							t.Fatal(err)
						}
					}
					q.Process(t.Context(), next)
				}
				r := reportFor(t, a, "")
				if p.resolves.Load() != 1 || r.Totals.Quoted != 40*gib || r.Estimated == nil || *r.Estimated > 60*gib ||
					!strings.Contains(job(t, a, next).Error, "--reconcile-balance") {
					t.Fatal("rebound released an unresolved charge", r, job(t, a, next).Error)
				}
			})
		}
	}
}

func TestReserveNewChargeRestartsDebitConfirmation(t *testing.T) {
	a, p := standalone(t)
	q := a.Queue
	now := q.now()
	q.now = func() time.Time { return now }
	q.limits.Reserve = 50 * gib
	provider := &balanceProvider{p, 100 * gib, 20 * gib}
	q.provider = provider
	for i, balance := range []int64{100, 80, 60, 80, 80} {
		// The second charge is still pending. The 60 GiB reading is stale.
		// The first 80 GiB reading predates the charge and cannot confirm it.
		provider.balance = balance * gib
		id := addProgressJob(t, a, p.rows[i], int64(len(testData)), "movies", false)
		q.Process(t.Context(), id)
		if got := p.resolves.Load(); got != min(int32(i+1), 2) {
			t.Fatalf("reading %d GiB allowed %d submissions", balance, got)
		}
		now = now.Add(31 * time.Second)
		reopenStore(t, a)
	}
}

func TestReserveSuccessiveRefills(t *testing.T) {
	for _, gap := range []time.Duration{time.Second, 31 * time.Second} {
		t.Run(gap.String(), func(t *testing.T) {
			a, p := standalone(t)
			q := a.Queue
			now := q.now()
			q.now = func() time.Time { return now }
			q.limits.Reserve = 50 * gib
			provider := &balanceProvider{p, 60 * gib, 20 * gib}
			q.provider = provider
			for i, balance := range []int64{60, 65} {
				provider.balance = balance * gib
				q.Process(t.Context(), addProgressJob(t, a, p.rows[i], int64(len(testData)), "movies", false))
			}
			now = now.Add(gap)
			provider.balance = 90 * gib
			id := addProgressJob(t, a, p.rows[4], int64(len(testData)), "tv", false)
			q.Process(t.Context(), id)
			checks := 1
			if gap < 30*time.Second {
				checks++
			}
			for range checks {
				j := job(t, a, id)
				if j.Status != "Paused" || j.RetryAt <= now.Unix() || p.resolves.Load() != 0 {
					t.Fatal("expected timed refill confirmation without spending", j.Status, j.Error)
				}
				reopenStore(t, a)
				now = time.Unix(j.RetryAt, 0)
				q.Process(t.Context(), id)
			}
			r := reportFor(t, a, "")
			if job(t, a, id).Status != "Completed" || p.resolves.Load() != 1 || r.Estimated == nil || *r.Estimated != 70*gib {
				t.Fatal("waiting job did not use the confirmed remainder", r)
			}
		})
	}
}

func TestReserveReconciliationDefersCrashRecovery(t *testing.T) {
	a, p, _ := fixture(t)
	q := a.Queue
	q.limits.Reserve = 50 * gib
	provider := &balanceProvider{p, 60 * gib, 5 * gib}
	q.provider = provider
	id := addJob(t, a)
	if err := a.Store.Mutate(id, func(j *Job) error { j.Status = "Downloading"; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := q.checkBalance(t.Context(), provider.charge); err != nil {
		t.Fatal(err)
	}
	if err := q.checkPrices(t.Context(), id, 0, []int64{provider.charge}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.reserveDownload(t.Context(), id, int64(len(testData)), provider.charge, nil, &provider.charge, nil); err != nil {
		t.Fatal(err)
	}
	path := strings.TrimSuffix(a.Store.lockFile.Name(), ".lock")
	if err := a.Store.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	snapshot := func() (string, int64, int64) {
		t.Helper()
		var data string
		var failures, available int64
		if err := db.QueryRow(`SELECT data, (SELECT sum(failed) FROM transfer_stats),
			(SELECT available FROM transfer_balance) FROM jobs WHERE id=?`, id).Scan(&data, &failures, &available); err != nil {
			t.Fatal(err)
		}
		return data, failures, available
	}
	before, _, _ := snapshot()
	for _, tc := range []struct {
		provider Provider
		amount   string
		ok       bool
		want     int64
	}{
		{provider, "77", false, 55 * gib},
		{&accountFixture{fakeProvider: p, err: context.DeadlineExceeded}, "60", false, 55 * gib},
		{provider, "60", true, 60 * gib},
	} {
		if err := ReconcileBalance(t.Context(), path, tc.provider, tc.amount); (err == nil) != tc.ok {
			t.Fatal("unexpected reconciliation result", err)
		}
		data, failures, available := snapshot()
		if data != before || failures != 0 || available != tc.want {
			t.Fatal("reconciliation changed unrelated state", failures, available)
		}
	}
	for range 2 {
		reopenStore(t, a)
		_, failures, _ := snapshot()
		if j := job(t, a, id); j.Status != "Failed" || !strings.Contains(j.Error, "uncertain") || failures != 1 {
			t.Fatal("startup must recover a crashed submission exactly once", j.Status, j.Error, failures)
		}
	}
}

func TestReserveAfterDailyLimit(t *testing.T) {
	for _, scenario := range []string{"accepted", "uncertain", "settled", "legacy", "no charge"} {
		t.Run(scenario, func(t *testing.T) {
			a, p := standalone(t)
			q := a.Queue
			q.limits.Daily = 10 * gib
			provider := &balanceProvider{p, 65 * gib, 9 * gib}
			q.provider = provider
			if scenario == "uncertain" {
				p.err = context.DeadlineExceeded
			}
			if scenario == "no charge" {
				provider.charge = 0
			}
			old := addProgressJob(t, a, p.rows[1], int64(len(testData)), "movies", false)
			q.Process(t.Context(), old)
			if p.resolves.Load() != 1 {
				t.Fatal("missing initial submission")
			}
			p.err = nil
			if scenario == "legacy" {
				// v0.14.0 has a transfer ledger but no reserve guard.
				if _, err := a.Store.db.Exec("DROP TABLE reserve_guard"); err != nil {
					t.Fatal(err)
				}
			}
			reopenStore(t, a)
			q.limits = TransferLimits{Reserve: 50 * gib}
			if scenario == "settled" {
				provider.balance = 56 * gib
			}
			provider.charge = 10 * gib
			id := addProgressJob(t, a, p.rows[4], int64(len(testData)), "tv", false)
			q.Process(t.Context(), id)
			j := job(t, a, id)
			if scenario == "no charge" {
				if j.Status != "Completed" || p.resolves.Load() != 2 {
					t.Fatal("free history blocked paid job", j.Error)
				}
				return
			}
			r := reportFor(t, a, "")
			if !r.ReviewRequired || r.Estimated != nil || j.Status != "Failed" || !strings.Contains(j.Error, "--reconcile-balance") || j.RetryAt != 0 || p.resolves.Load() != 1 {
				t.Fatal("unconfirmed spending did not block submission", r, j.Status, j.Error)
			}
			if scenario == "uncertain" {
				if decision(a, old, "reject", job(t, a, old).ReviewRevision) != 409 {
					t.Fatal("rejected uncertain charge")
				}
				if err := q.action(old, "delete", true, "1"); err != nil {
					t.Fatal(err)
				}
			} else if err := q.Action(old, "delete", true); err != nil {
				t.Fatal(err)
			}
			if err := a.Store.prune(time.Now().Add(48 * time.Hour)); err != nil {
				t.Fatal(err)
			}
			reopenStore(t, a)
			if !reportFor(t, a, "").ReviewRequired {
				t.Fatal("history deletion cleared the hold")
			}
			provider.balance = 56 * gib
			reconcileFixture(t, a, provider, "56")
			if err := q.Action(id, "retry", false); err != nil {
				t.Fatal(err)
			}
			q.Process(t.Context(), id)
			if j := job(t, a, id); !strings.Contains(j.Error, "minimum remaining") || p.resolves.Load() != 1 {
				t.Fatal("confirmed low balance did not protect reserve", j.Error)
			}
			provider.charge = 5 * gib
			if err := q.Action(id, "retry", false); err != nil {
				t.Fatal(err)
			}
			q.Process(t.Context(), id)
			if job(t, a, id).Status != "Completed" || p.resolves.Load() != 2 {
				t.Fatal("settled debit counted twice")
			}
		})
	}
}

func reconcileFixture(t *testing.T, a *App, provider Provider, amount string) {
	t.Helper()
	path := strings.TrimSuffix(a.Store.lockFile.Name(), ".lock")
	if err := a.Store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileBalance(t.Context(), path, provider, amount); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
}

func TestReserveAfterRollback(t *testing.T) {
	a, p := standalone(t)
	a.Queue.limits.Reserve = 50 * gib
	provider := &balanceProvider{p, 65 * gib, 9 * gib}
	a.Queue.provider = provider
	id := addProgressJob(t, a, p.rows[1], int64(len(testData)), "movies", false)
	a.Queue.Process(t.Context(), id)
	reopenStore(t, a)
	if r := reportFor(t, a, ""); r.ReviewRequired || r.Estimated == nil || *r.Estimated != 56*gib {
		t.Fatal("protected charge triggered a second hold", r)
	}
	// Older versions record unpriced submissions in the same day's stats
	// without knowing about the guard or reducing the reserve estimate.
	tx, err := a.Store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := (transferTotals{Server: 1, Unpriced: 1}).record(tx, a.Queue.now()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
	if r := reportFor(t, a, ""); !r.ReviewRequired || r.Estimated != nil {
		t.Fatal("old writer left stale estimate available", r)
	}
}

func TestReserveHiddenTopUp(t *testing.T) {
	a, p := standalone(t)
	q := a.Queue
	now := q.now()
	q.now = func() time.Time { return now }
	q.limits.Reserve = 50 * gib
	provider := &balanceProvider{p, 100 * gib, 49 * gib}
	q.provider = provider
	first := addProgressJob(t, a, p.rows[1], int64(len(testData)), "movies", false)
	q.Process(t.Context(), first)
	// The next reading could mean a settled debit and a 40 GiB refill,
	// or a debit that has not fully posted yet.
	provider.balance, provider.charge = 91*gib, 15*gib
	next := addProgressJob(t, a, p.rows[4], int64(len(testData)), "tv", false)
	for i := range 3 {
		now = now.Add(24 * time.Hour)
		reopenStore(t, a)
		if i > 0 {
			if err := q.Action(next, "retry", false); err != nil {
				t.Fatal(err)
			}
		}
		q.Process(t.Context(), next)
		j := job(t, a, next)
		if !strings.Contains(j.Error, "--reconcile-balance") || j.RetryAt != 0 || p.resolves.Load() != 1 {
			t.Fatal("ambiguous reading unlocked spending or hid the recovery path", j.Error)
		}
	}
	path := strings.TrimSuffix(a.Store.lockFile.Name(), ".lock")
	if err := ReconcileBalance(t.Context(), path, provider, "91"); err == nil {
		t.Fatal("reconciled a running instance")
	}
	if err := a.Store.Close(); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"", "NaN", "91.01", "90"} {
		if err := ReconcileBalance(t.Context(), path, provider, value); err == nil {
			t.Fatal("accepted incorrect confirmation", value)
		}
	}
	if err := ReconcileBalance(t.Context(), path, &accountFixture{fakeProvider: p, err: context.DeadlineExceeded}, "91"); err == nil {
		t.Fatal("accepted failed balance check")
	}
	reopenStore(t, a)
	if r := reportFor(t, a, ""); r.Estimated == nil || *r.Estimated != 51*gib {
		t.Fatal("failed confirmation changed estimate", r)
	}
	if _, err := a.Store.db.Exec(`CREATE TRIGGER reject_review BEFORE UPDATE ON reserve_guard
		BEGIN SELECT RAISE(ABORT, 'fixture failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileBalance(t.Context(), path, provider, "91"); err == nil {
		t.Fatal("ignored failed hold update")
	}
	reopenStore(t, a)
	if r := reportFor(t, a, ""); r.Estimated == nil || *r.Estimated != 51*gib {
		t.Fatal("partial reconciliation committed", r)
	}
	if _, err := a.Store.db.Exec("DROP TRIGGER reject_review"); err != nil {
		t.Fatal(err)
	}
	reconcileFixture(t, a, provider, "91")
	if err := q.Action(next, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), next)
	reopenStore(t, a)
	r := reportFor(t, a, "")
	if job(t, a, next).Status != "Completed" || p.resolves.Load() != 2 || r.Estimated == nil || *r.Estimated != 76*gib || r.ReviewRequired {
		t.Fatal("confirmed refill unavailable or charged twice", r)
	}
}

func TestReserveAccountStatus(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		valid       bool
	}{
		{"valid", `{"logged":"1","message":"success","account":{"error":0,"message":null,"transfer_left_gb":"100"}}`, true},
		{"logged out", `{"logged":false,"account":{"transfer_left_gb":"100"}}`, false},
		{"unknown login", `{"logged":null,"account":{"transfer_left_gb":"100"}}`, false},
		{"warning", `{"message":"rate limit exceeded","account":{"transfer_left_gb":"100"}}`, false},
		{"malformed", `{"message":42,"account":{"transfer_left_gb":"100"}}`, false},
		{"account error", `{"account":{"error":"login expired","transfer_left_gb":"100"}}`, false},
		{"account warning", `{"account":{"message":"private","transfer_left_gb":"100"}}`, false},
		{"account logged out", `{"account":{"logged":0,"transfer_left_gb":"100"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupUpgrade(t, true)
			c := f.Config
			c.FailureRecoveryEnabled = true
			c.Limits = TransferLimits{Reserve: 50 * gib}
			f.App = NewApp(c, f.Store, f.p, f.Catalog, f.Queue)
			src := f.result(t)
			if !src.isUpgrade() {
				t.Fatal("expected an upgrade")
			}
			client := NewTwojLimit("fixture-user", "fixture-password")
			client.token, client.expires = "fixture", time.Now().Add(time.Hour)
			posts := 0
			client.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				var body string
				switch req.URL.Path {
				case "/api/rest/files/check":
					body = fmt.Sprintf(`{"file":{"filename":%q,"hash":"fixture","chargeuser":%d}}`, src.Filename, 30*gib)
				case "/api/rest/account":
					body = tc.reply
				case "/api/rest/files/download":
					posts++
					body = `{"file":{"url":"https://direct.twojlimit.pl/fixture"}}`
				default:
					t.Fatal(req.URL.Path)
				}
				return responseFor([]byte(body), 200, nil), nil
			})
			f.Queue.provider = client
			id, err := f.Queue.Add(t.Context(), src.ID, false, "tv")
			if err != nil {
				t.Fatal(err)
			}
			f.Queue.Process(t.Context(), id)
			j := job(t, f.App, id)
			if tc.valid {
				if posts != 1 || j.Status != "Completed" {
					t.Fatal("valid response blocked", j.Error)
				}
				return
			}
			report := reportFor(t, f.App, "")
			if posts != 0 || report.Estimated != nil || report.Totals.Direct != 0 || j.Status != "Failed" || j.AttemptID != 0 || j.Archived || j.Error != "could not verify TwojLimit transfer balance" {
				t.Fatal("inconclusive balance should prevent spending and recovery", posts, j.Status, j.Error, report)
			}
		})
	}
}

func TestReserveRechecksRemovedDailyWait(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		manual, ready bool
	}{
		{"daily", "daily transfer limit reached; retrying at midnight in Warsaw", false, true},
		{"season", "season exceeds today's remaining transfer limit", false, true},
		{"rollover", "waiting for the next budget day before requesting a download", false, true},
		{"manual", dailyLimitMessage, true, false},
		{"refill", "waiting to confirm an increase in TwojLimit transfer balance", false, false},
		{"unknown", "other wait", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p, _ := fixture(t)
			q := a.Queue
			q.limits.Daily = 10 * gib
			id := addJob(t, a)
			if err := a.Store.Mutate(id, func(j *Job) error {
				j.Status, j.Error = "Paused", tc.message
				if !tc.manual {
					j.RetryAt = nextMidnight(q.now().In(warsaw)).Unix()
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if q.Process(t.Context(), id) {
				t.Fatal("bypassed active wait")
			}
			reopenStore(t, a)
			q.limits = TransferLimits{Reserve: 50 * gib}
			q.provider = &balanceProvider{p, 51 * gib, 2 * gib}
			if q.Process(t.Context(), id) != tc.ready || p.resolves.Load() != 0 {
				t.Fatal("incorrect retry or submission")
			}
			j := job(t, a, id)
			if tc.ready && !strings.Contains(j.Error, "minimum remaining") || !tc.ready && j.Status != "Paused" {
				t.Fatal("wrong pause after switching", j.Status, j.Error)
			}
		})
	}
}
