package adapter

import (
	"context"
	"errors"
	"math"
	"testing"
	"testing/synctest"
	"time"
)

type pricedProvider struct {
	*fakeProvider
	price *int64
}

func (p pricedProvider) Check(context.Context, Source) (FileQuote, error) {
	return FileQuote{Hash: "fixture", Charge: p.price}, nil
}

func TestTransferStatsRetryAndRemoval(t *testing.T) {
	a, p, _ := fixture(t)
	q := a.Queue
	q.now = time.Now
	id := addJob(t, a)
	p.err = errors.New("uncertain response")
	q.provider = pricedProvider{p, nil}
	q.Process(t.Context(), id)
	if got := reportFor(t, a, "").Totals; got != (transferTotals{Direct: 1, Unpriced: 1, Failed: 1}) {
		t.Fatal("unpriced reservation", got)
	}
	p.err = nil
	price := int64(42)
	q.provider = pricedProvider{p, &price}
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if err := q.Action(id, "delete", true); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
	r := reportFor(t, a, "")
	want := transferTotals{Direct: 2, Unpriced: 1, Quoted: 42, Completed: 1, CompletedBytes: int64(len(testData)), Failed: 1}
	if r.Totals != want || r.Budget != nil || p.resolves.Load() != 2 {
		t.Fatal("history did not survive deletion and restart", r)
	}
	if err := a.Store.prune(time.Now().AddDate(0, 0, 2)); err != nil {
		t.Fatal(err)
	}
	if r := reportFor(t, a, ""); len(r.Daily) != 0 || r.Totals != (transferTotals{}) {
		t.Fatal("expired counters", r)
	}
}

func TestTransferStatsServer(t *testing.T) {
	for _, existing := range []bool{false, true} {
		f := newServerFixture(t)
		q := f.a.Queue
		q.now = time.Now
		q.limits = TransferLimits{}
		f.list = func() string {
			if !existing && f.starts == 0 {
				return serverList()
			}
			return serverList(serverRow(`"finish"`))
		}
		if j := f.process(t); j.Status != "Completed" {
			t.Fatal(j.Status, j.Error)
		}
		got := reportFor(t, f.a, "").Totals
		want := transferTotals{Completed: 1, CompletedBytes: int64(len(testData))}
		if existing {
			want.Reused = 1
		} else {
			want.Server = 1
			want.Quoted = want.CompletedBytes
		}
		if got != want {
			t.Fatalf("existing %v: got %+v want %+v", existing, got, want)
		}
	}
}

func TestTransferStatsMultipart(t *testing.T) {
	b := zipFixture(t, "movie.mkv")
	n := len(b) * 2 / 3
	a, _, id := archiveFixture(t, []string{"Fixture.2026.zip.001", "Fixture.2026.zip.002"}, [][]byte{b[:n], b[n:]})
	a.Queue.now = time.Now
	a.Queue.Process(t.Context(), id)
	verifyArchive(t, a, id)
	got := reportFor(t, a, "").Totals
	want := transferTotals{Direct: 2, Quoted: int64(len(b)), Completed: 1, CompletedBytes: int64(len(b))}
	if got != want {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

func TestTransferStatsCalendarAndBudget(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		a, p, _ := fixture(t)
		q := a.Queue
		now := time.Date(2026, 3, 28, 23, 55, 0, 0, warsaw)
		q.now = func() time.Time { return now }
		q.provider = &balanceProvider{p, 20 * gib, 2 * gib}
		q.limits = TransferLimits{Daily: 3 * gib, Reserve: 5 * gib}
		if legacy {
			q.dailyBytes, q.limits.Daily = 3*gib, 0
		}
		id := addJob(t, a)
		src := source(t, a)
		if err := a.Store.Mutate(id, func(j *Job) error { j.Status = "Downloading"; return nil }); err != nil {
			t.Fatal(err)
		}
		reserve := func() {
			if _, err := q.resolve(t.Context(), id, &src, false); err != nil {
				t.Fatal(err)
			}
		}
		reserve()
		r := reportFor(t, a, "")
		if r.From != "2026-03-22" || r.Through != "2026-03-28" || len(r.Daily) != 1 || r.Daily[0].Quoted != 2*gib || r.Estimated == nil || *r.Estimated != 18*gib {
			t.Fatal("first report", r)
		}
		check := func(r transferReport, used int64, reset string) {
			t.Helper()
			b := r.Budget
			if b == nil || b.Limit != 3*gib || b.Used != used || b.Remaining != 3*gib-used || b.Reset.Format(time.RFC3339) != reset {
				t.Fatal("wrong budget", b)
			}
		}
		now = now.Add(10 * time.Minute)
		r = reportFor(t, a, "?days=1")
		if len(r.Daily) != 0 || r.Totals.Quoted != 0 || r.Budget == nil {
			t.Fatal("yesterday leaked into today", r)
		}
		if legacy {
			if r.Budget.Basis != "file_bytes" {
				t.Fatal(r.Budget)
			}
			check(r, src.Size, "2026-03-29T00:00:00Z")
		} else {
			if r.Budget.Basis != "quoted_bytes" {
				t.Fatal(r.Budget)
			}
			check(r, 0, "2026-03-30T00:00:00+02:00")
		}
		reserve()
		r = reportFor(t, a, "?days=2")
		if len(r.Daily) != 2 || r.Daily[0].Date != "2026-03-28" || r.Daily[1].Date != "2026-03-29" || r.Totals.Quoted != 4*gib {
			t.Fatal("two day report", r)
		}
		if legacy {
			check(r, 2*src.Size, "2026-03-29T00:00:00Z")
		} else {
			check(r, 2*gib, "2026-03-30T00:00:00+02:00")
			if _, err := q.resolve(t.Context(), id, &src, false); err == nil {
				t.Fatal("expected daily limit")
			}
			if next := reportFor(t, a, "?days=2"); next.Totals != r.Totals {
				t.Fatal("rejected reservation counted", next)
			}
		}
	}
}

func TestTransferStatsUpgrade(t *testing.T) {
	a, _, _ := fixture(t)
	// A schema 7 database records budget usage but cannot describe unlimited downloads.
	if _, err := a.Store.db.Exec("DROP TABLE transfer_stats"); err != nil {
		t.Fatal(err)
	}
	a.Queue.limits.Daily = gib
	if _, err := reserveTransfer(a.Store.db, "old", gib, gib, a.Queue.now()); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
	r := reportFor(t, a, "")
	if len(r.Daily) != 0 || r.Budget == nil || r.Budget.Used != gib || r.Budget.Remaining != 0 {
		t.Fatal("upgrade", r)
	}
}

func TestTransferStatsReservationRollback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p, _ := fixture(t)
		a.Queue.now = time.Now
		a.Queue.limits.Daily = gib
		id := addJob(t, a)
		if _, err := a.Store.db.Exec(`CREATE TRIGGER reject_reservation BEFORE INSERT ON transfer_stats
			WHEN NEW.direct>0 BEGIN SELECT RAISE(ABORT,'failure'); END`); err != nil {
			t.Fatal(err)
		}
		a.Queue.Process(t.Context(), id)
		r := reportFor(t, a, "")
		if r.Totals != (transferTotals{Failed: 1}) || r.Budget == nil || r.Budget.Used != 0 || p.resolves.Load() != 0 || job(t, a, id).Status != "Failed" {
			t.Fatal("partial reservation", r)
		}
	})
}

func TestTransferStatsWriteFailure(t *testing.T) {
	for _, scenario := range []string{"completion", "failure", "recovery", "reservation"} {
		t.Run(scenario, func(t *testing.T) {
			a, p, _ := fixture(t)
			q := a.Queue
			q.now = time.Now
			id := addJob(t, a)
			// Leave job and spending writes available while statistics fail.
			if _, err := a.Store.db.Exec(`CREATE TRIGGER reject_outcome BEFORE INSERT ON transfer_stats
				WHEN NEW.completed>0 OR NEW.failed>0 BEGIN SELECT RAISE(ABORT,'stats unavailable'); END`); err != nil {
				t.Fatal(err)
			}
			want, requests := "Failed", int32(1)
			switch scenario {
			case "completion":
				want = "Completed"
			case "failure":
				p.err = errors.New("provider timeout")
			case "recovery":
				if err := a.Store.Mutate(id, func(j *Job) error { j.Status = "Downloading"; return nil }); err != nil {
					t.Fatal(err)
				}
				src := source(t, a)
				if _, err := q.resolve(t.Context(), id, &src, false); err != nil {
					t.Fatal(err)
				}
			case "reservation":
				requests = 0
				if _, err := a.Store.db.Exec("DROP TABLE transfer_stats"); err != nil {
					t.Fatal(err)
				}
			}
			if scenario != "recovery" {
				q.Process(t.Context(), id)
				if j := job(t, a, id); j.Status != want {
					t.Fatalf("worker left %s, want %s", j.Status, want)
				}
			}
			reopenStore(t, a)
			if q.Process(t.Context(), id) || job(t, a, id).Status != want || p.resolves.Load() != requests {
				t.Fatalf("after restart: %s, %d requests", job(t, a, id).Status, p.resolves.Load())
			}
			if scenario == "recovery" && !job(t, a, id).RecoveryPending {
				t.Fatal("lost interruption alert")
			}
		})
	}
}

func TestTransferStatsLargeQuotes(t *testing.T) {
	for _, separateDays := range []bool{false, true} {
		a, p := standalone(t)
		q := a.Queue
		now := time.Now().In(warsaw)
		q.now = func() time.Time { return now }
		price := int64(math.MaxInt64)
		q.provider = pricedProvider{p, &price}
		for i := range 2 {
			id := addProgressJob(t, a, p.rows[i], int64(len(testData)), "other", false)
			q.Process(t.Context(), id)
			if job(t, a, id).Status != "Completed" {
				t.Fatal("transfer blocked by statistics")
			}
			if separateDays && i == 0 {
				now = now.AddDate(0, 0, 1)
			}
			price = 1
		}
		reopenStore(t, a)
		r := reportFor(t, a, "")
		if r.Totals.Quoted != math.MaxInt64 || r.Totals.Completed != 2 || r.Totals.CompletedBytes != 2*int64(len(testData)) || r.Totals.Direct != 2 {
			t.Fatalf("bad aggregate: %+v", r)
		}
		if !r.Totals.BytesAtLimit || len(r.Daily) == 0 || !r.Daily[0].BytesAtLimit || r.Daily[0].Quoted != math.MaxInt64 {
			t.Fatalf("missing byte ceiling indicator: %+v", r)
		}
		if separateDays && (len(r.Daily) != 2 || r.Daily[1].Quoted != 1 || r.Daily[1].BytesAtLimit) {
			t.Fatalf("bad daily data: %+v", r.Daily)
		}
	}
}

func TestTransferStatsExistingOverflow(t *testing.T) {
	a, _, _ := fixture(t)
	// Older writes could leave a floating-point sum in an INTEGER column.
	day := a.Queue.now().In(warsaw).Format(time.DateOnly)
	if _, err := a.Store.db.Exec(`INSERT INTO transfer_stats
		(day,direct,server,reused,unpriced,quoted,completed,completed_bytes,failed)
		VALUES(?,2,0,0,0,9223372036854775807+1,1,77,0)`, day); err != nil {
		t.Fatal(err)
	}
	r := reportFor(t, a, "?days=1")
	if !r.Totals.BytesAtLimit || r.Totals.Quoted != math.MaxInt64 || r.Totals.CompletedBytes != 77 {
		t.Fatalf("overflow hid other statistics: %+v", r)
	}
}
