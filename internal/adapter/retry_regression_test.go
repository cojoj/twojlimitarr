package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"
)

func TestRetryCopySeenDuringPause(t *testing.T) {
	for _, mode := range []string{"pause", "resume", "shutdown", "changed", "available"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _ := fixture(t)
			q := a.Queue
			id := addJob(t, a)
			account := &mirrorAccount{fakeProvider: p, server: true, files: []serverFile{finishedMirror(p.rows[0].URL, "41")}}
			q.serverDownloads = true
			q.limits.Reserve = 50 * gib
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			q.provider = pauseAfterListing{account, func() {
				if mode == "shutdown" {
					cancel()
					return
				}
				if err := q.Action(id, "pause", false); err != nil {
					t.Fatal(err)
				}
				if mode == "resume" {
					if err := q.Action(id, "resume", false); err != nil {
						t.Fatal(err)
					}
				}
			}}
			q.Process(ctx, id)
			if account.posts != 0 || job(t, a, id).Server != nil {
				t.Fatal("cancelled worker continued")
			}
			reopenStore(t, a)
			q.provider = account
			if mode == "changed" {
				account.files = []serverFile{finishedMirror(p.rows[0].URL, "42")}
			} else if mode != "available" {
				account.files = nil
			}
			if job(t, a, id).Status == "Paused" {
				if err := q.Action(id, "resume", false); err != nil {
					t.Fatal(err)
				}
			}
			q.Process(t.Context(), id)
			j := job(t, a, id)
			if account.posts != 0 || p.resolves.Load() != 0 || (j.Status == "Completed") != (mode == "available") {
				t.Fatal("lost copy binding", j.Status, account.posts)
			}
			if mode == "available" {
				item := historyFor(t, a, "", 1).Attempts[0]
				if item.Outcome != "reused" || item.Reserved != 0 || item.Quoted == nil || *item.Quoted != p.rows[0].Size || account.checks != 1 {
					t.Fatal("lost the original quote or repeated the check", item, account.checks)
				}
			}
		})
	}
}

type interruptedPartCheck struct{ *mirrorAccount }

func (p interruptedPartCheck) Check(ctx context.Context, s Source) (FileQuote, error) {
	if s.URL == p.rows[1].URL {
		return FileQuote{}, context.DeadlineExceeded
	}
	return p.mirrorAccount.Check(ctx, s)
}

func TestRetryIncompletePreflight(t *testing.T) {
	for _, kind := range []string{"archive", "season", "second episode", "preview"} {
		t.Run(kind, func(t *testing.T) {
			var a *App
			var p *fakeProvider
			var id string
			var previous int64
			part := 0
			if kind == "season" || kind == "second episode" {
				if kind == "second episode" {
					part = 1
				}
				previous = 1
				a, p, _ = seasonFixture(t)
				id = seasonJob(t, a)
				season, err := a.Store.Source(job(t, a, id).SourceID)
				if err != nil {
					t.Fatal(err)
				}
				a.Queue.provider = seasonProvider{p, func(s Source) (FileQuote, error) {
					switch s.URL {
					case season.Parts[part].URL:
						cost := int64(1)
						return FileQuote{Charge: &cost, Hash: "fixture"}, nil
					case season.Parts[part+1].URL:
						return FileQuote{}, context.DeadlineExceeded
					default:
						return p.Check(t.Context(), s)
					}
				}}
			} else {
				b := zipFixture(t, "file.mkv")
				n := len(b) * 2 / 3
				a, p, id = archiveFixture(t, []string{"Fixture.2026.zip.001", "Fixture.2026.zip.002"}, [][]byte{b[:n], b[n:]})
				row := p.rows[0]
				copy := finishedMirror(row.URL, "41")
				copy.Name, copy.Size = row.Filename, json.Number(fmt.Sprint(row.Size))
				a.Queue.serverDownloads = true
				if kind == "preview" {
					p.err = context.DeadlineExceeded
					a.Queue.Process(t.Context(), id)
					p.err = nil
				}
				a.Queue.provider = interruptedPartCheck{&mirrorAccount{fakeProvider: p, server: true, files: []serverFile{copy}}}
			}
			q := a.Queue
			if kind == "preview" {
				r := pendingReviews(t, a, 1)[0]
				if !r.CanApprove || decision(a, id, "preview", r.Revision) == 200 {
					t.Fatal("incomplete preview")
				}
				reopenStore(t, a)
				next := pendingReviews(t, a, 1)[0]
				if next.CanApprove || next.Revision == r.Revision || decision(a, id, "approve", r.Revision) != 409 || p.resolves.Load() != 1 {
					t.Fatal("old paid quote still authorized", next)
				}
				src := job(t, a, id).SourceID
				if err := q.action(id, "delete", true, fmt.Sprint(next.Revision)); err != nil {
					t.Fatal(err)
				}
				q.provider = p
				newID, err := q.Add(t.Context(), src, false, "")
				if err != nil {
					t.Fatal(err)
				}
				q.Process(t.Context(), newID)
				again := pendingReviews(t, a, 1)[0]
				if again.CanApprove || !again.ChargePossible || again.Files[0].Previous == nil || *again.Files[0].Previous != 0 || p.resolves.Load() != 1 {
					t.Fatal("lost free price or prior debit after deleting failed preview", again)
				}
				return
			}
			q.Process(t.Context(), id)
			if job(t, a, id).Status != "Failed" || p.resolves.Load() != 0 {
				t.Fatal("incomplete preflight")
			}
			reopenStore(t, a)
			q.provider = p
			if err := q.Action(id, "retry", false); err != nil {
				t.Fatal(err)
			}
			q.Process(t.Context(), id)
			if p.resolves.Load() != 0 {
				t.Fatal("spent after price increase", p.resolves.Load())
			}
			r := pendingReviews(t, a, 1)[0]
			if r.CanApprove || r.RetryReason != "price_changed" || r.RetryPart != part+1 || r.Files[part].Previous == nil || *r.Files[part].Previous != previous {
				t.Fatal(r)
			}
			approveRetry(t, a, id)
			q.Process(t.Context(), id)
			if j := job(t, a, id); j.Status != "Completed" || int(p.resolves.Load()) != len(r.Files) {
				t.Fatal(j.Status, j.Error)
			}
		})
	}
}

func TestRetryEquivalentURL(t *testing.T) {
	for _, raw := range []string{"https://FILES.example.test/fixture", "https://files.example.test:443/fixture", "https://files.example.test/Fixture", "https://files.example.test/fixture?other=1"} {
		t.Run(raw, func(t *testing.T) {
			a, p, _ := fixture(t)
			q := a.Queue
			id := addJob(t, a)
			p.err = context.DeadlineExceeded
			q.Process(t.Context(), id)
			p.err = nil
			if err := q.action(id, "delete", true, "1"); err != nil {
				t.Fatal(err)
			}
			reopenStore(t, a)
			same := raw == "https://FILES.example.test/fixture" || raw == "https://files.example.test:443/fixture"
			p.rows[0].URL = raw
			expireResults(a.Config.Accounts)
			next := addJob(t, a)
			q.Process(t.Context(), next)
			j := job(t, a, next)
			if j.needsApproval() != same || (p.resolves.Load() == 1) != same {
				t.Fatal("incorrect repeat detection", j.Status, p.resolves.Load())
			}
		})
	}
}

func TestRetryDeletedFreeCopy(t *testing.T) {
	for _, mode := range []string{"missing", "available", "prior debit", "paused before reservation"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _ := fixture(t)
			q := a.Queue
			id := addJob(t, a)
			if mode == "prior debit" {
				p.err = context.DeadlineExceeded
				q.Process(t.Context(), id)
				p.err = nil
				approveRetry(t, a, id)
			}
			account := &mirrorAccount{fakeProvider: p, server: true, files: []serverFile{finishedMirror(p.rows[0].URL, "41")}}
			q.serverDownloads = true
			q.provider = account
			if mode == "paused before reservation" {
				q.provider = pauseAfterListing{account, func() {
					if err := q.Action(id, "pause", false); err != nil {
						t.Fatal(err)
					}
				}}
			}
			old := q.client.Transport
			q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) { return responseFor(nil, 403, nil), nil })
			q.Process(t.Context(), id)
			j := job(t, a, id)
			if mode == "paused before reservation" {
				if j.PendingCopyID != "41" || j.Status != "Paused" {
					t.Fatal("expected pinned copy")
				}
				q.provider = account
			} else if j.Server == nil || j.Status != "Failed" || account.posts != 0 {
				t.Fatal("reuse setup", j.Error)
			}
			a.Config.DownloadKey = "client-key"
			reviewRequest(a, a.Config.DownloadKey, "POST", "/api?mode=queue&name=delete&value="+id, "")
			if !job(t, a, id).Archived {
				t.Fatal("delete failed")
			}
			if err := a.Store.prune(time.Now().Add(48 * time.Hour)); err != nil {
				t.Fatal(err)
			}
			reopenStore(t, a)
			expireResults(a.Config.Accounts)
			if mode != "available" {
				account.files = nil
			}
			q.client.Transport = old
			next := addJob(t, a)
			q.Process(t.Context(), next)
			if account.posts != 0 {
				t.Fatal("purchased after scoped deletion")
			}
			if mode == "available" {
				if job(t, a, next).Status != "Completed" {
					t.Fatal("failed to reuse returning copy")
				}
				return
			}
			r := pendingReviews(t, a, 1)[0]
			if r.CanApprove || r.ChargePossible != (mode == "prior debit") || r.Files[0].Previous == nil || *r.Files[0].Previous != 0 {
				t.Fatal(r)
			}
		})
	}
}

func TestRetrySeasonMapping(t *testing.T) {
	for _, after := range []int{0, 1, 3} {
		t.Run(fmt.Sprint(after), func(t *testing.T) {
			a, p, c := seasonFixture(t)
			q := a.Queue
			id := seasonJob(t, a)
			p.err = context.DeadlineExceeded
			q.Process(t.Context(), id)
			p.err = nil
			r := pendingReviews(t, a, 1)[0]
			if decision(a, id, "preview", r.Revision) != 200 {
				t.Fatal("preview")
			}
			r = pendingReviews(t, a, 1)[0]
			if decision(a, id, "approve", r.Revision) != 200 {
				t.Fatal("approval")
			}
			reopenStore(t, a)
			swap := func() { c.seasonIDs = []int{102, 101, 103} }
			validate := q.validate
			if after == 0 {
				swap()
			} else {
				q.validate = func(ctx context.Context, path, name string) error {
					if int(p.resolves.Load()) == 1+after {
						swap()
					}
					return validate(ctx, path, name)
				}
			}
			q.Process(t.Context(), id)
			folder, _ := q.Folder(id)
			if _, err := os.Stat(folder); !errors.Is(err, os.ErrNotExist) || int(p.resolves.Load()) != 1+after || job(t, a, id).Status != "Failed" || r.Files[0].EpisodeID != 101 {
				t.Fatal("remapped retry", r.Files[0].EpisodeID, p.resolves.Load(), err)
			}
			c.seasonIDs = nil
			q.validate = validate
			if err := q.Action(id, "retry", false); err != nil {
				t.Fatal(err)
			}
			q.Process(t.Context(), id)
			if job(t, a, id).Status != "Completed" || p.resolves.Load() != 4 {
				t.Fatal("could not finish at original mapping")
			}
		})
	}
}

func TestRetryMidnightAccounting(t *testing.T) {
	for _, zone := range []*time.Location{warsaw, time.UTC} {
		for _, earlier := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/prior=%t", zone, earlier), func(t *testing.T) {
				a, p, _ := fixture(t)
				q := a.Queue
				id := addJob(t, a)
				if err := a.Store.Mutate(id, func(j *Job) error { j.Status = "Downloading"; return nil }); err != nil {
					t.Fatal(err)
				}
				if zone == warsaw {
					q.limits.Daily = gib
				} else {
					q.dailyBytes = gib
				}
				now := time.Date(2026, 12, 21, 23, 59, 59, 0, zone).Add(-apiTimeout)
				var prior int
				if earlier {
					prior = 1
					tx, err := a.Store.db.Begin()
					if err != nil {
						t.Fatal(err)
					}
					defer tx.Rollback()
					if err := (transferTotals{Direct: 1, Quoted: 77}).record(tx, now); err != nil || tx.Commit() != nil {
						t.Fatal("prior transfer", err)
					}
				}
				q.now = func() time.Time { before := now; now = now.Add(apiTimeout + 2*time.Second); return before }
				src := source(t, a)
				if _, err := q.resolve(t.Context(), id, &src, false); err == nil || p.resolves.Load() != 0 {
					t.Fatal("expected cancelled reservation")
				}
				reopenStore(t, a)
				historyFor(t, a, "", 0)
				var guard, attempts, stat, quoted, used int
				if err := a.Store.db.QueryRow(`SELECT needs_review,(SELECT count(*) FROM transfer_attempts),
 (SELECT coalesce(sum(direct),0) FROM transfer_stats),(SELECT coalesce(sum(quoted),0) FROM transfer_stats),
 (SELECT coalesce(sum(used),0) FROM budget) FROM reserve_guard`).Scan(&guard, &attempts, &stat, &quoted, &used); err != nil {
					t.Fatal(err)
				}
				if guard != prior || attempts != 0 || stat != prior || quoted != 77*prior || used != 0 {
					t.Fatal("inconsistent rollback", guard, attempts, stat, quoted, used)
				}
				q.limits.Reserve = 50 * gib
				if err := q.checkBalance(t.Context(), src.Size); (err != nil) != earlier {
					t.Fatal("wrong settlement hold", err)
				}
			})
		}
	}
}

func migrateRetryFixture(t *testing.T, a *App) {
	t.Helper()
	if _, err := a.Store.db.Exec("DROP TRIGGER clear_retry_files; DROP TABLE retry_files; PRAGMA user_version=10"); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
}

func TestRetryUpgradeUnsubmitted(t *testing.T) {
	t.Run("reported offline", func(t *testing.T) {
		f := recoveryFixture(t, true)
		q := f.Queue
		src := f.result(t)
		id, err := q.Add(t.Context(), src.ID, false, "tv")
		if err != nil {
			t.Fatal(err)
		}
		q.Process(t.Context(), id)
		if !job(t, f.App, id).reportedFailure() || f.p.resolves.Load() != 0 {
			t.Fatal("expected offline release")
		}
		migrateRetryFixture(t, f.App)
		after := q.now().Add(2 * time.Hour)
		q.now = func() time.Time { return after }
		q.provider = f.p
		next, err := q.Add(t.Context(), src.ID, false, "tv")
		if err != nil {
			t.Fatal(err)
		}
		q.Process(t.Context(), next)
		if j := job(t, f.App, next); j.Status != "Completed" || f.p.resolves.Load() != 1 {
			t.Fatal(j.Status, j.Error)
		}
	})
	t.Run("budget with an unattributed accepted attempt", func(t *testing.T) {
		b := zipFixture(t, "file.mkv")
		n := len(b) * 2 / 3
		a, p, id := archiveFixture(t, []string{"Fixture.2026.zip.001", "Fixture.2026.zip.002"}, [][]byte{b[:n], b[n:]})
		q := a.Queue
		q.limits.Daily = int64(n)
		q.Process(t.Context(), id)
		j := job(t, a, id)
		if j.Volume != 1 || j.RetryAt == 0 || p.resolves.Load() != 1 {
			t.Fatal("expected wait between volumes")
		}
		if err := a.Store.Mutate(id, func(j *Job) error { j.TransferCosts = nil; return nil }); err != nil {
			t.Fatal(err)
		}
		migrateRetryFixture(t, a)
		q.now = func() time.Time { return time.Unix(j.RetryAt+1, 0) }
		q.Process(t.Context(), id)
		if p.resolves.Load() != 1 {
			t.Fatal("cannot tell which part was accepted in schema 10")
		}
		approveRetry(t, a, id)
		q.Process(t.Context(), id)
		if got := job(t, a, id); got.Status != "Completed" || p.resolves.Load() != 2 {
			t.Fatal(got.Status, got.Error)
		}
	})
}

func TestRetryEquivalentActiveClaims(t *testing.T) {
	a, p := standalone(t)
	row := p.rows[6]
	id := addProgressJob(t, a, row, row.Size, "books", false)
	row.URL = "https://FILES.example.test:443/" + row.Filename
	if other := addProgressJob(t, a, row, row.Size, "books", false); other != id {
		t.Fatal("two jobs can reserve the same file")
	}
}

func TestRetryLegacySeasonRequiresPreview(t *testing.T) {
	a, p, c := seasonFixture(t)
	id := seasonJob(t, a)
	p.err = context.DeadlineExceeded
	a.Queue.Process(t.Context(), id)
	p.err = nil
	if err := a.Store.Mutate(id, func(j *Job) error { j.ReviewEpisodes = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
	r := pendingReviews(t, a, 1)[0]
	if r.CanApprove || decision(a, id, "approve", r.Revision) != 409 {
		t.Fatal("approved an unbound pack")
	}
	if decision(a, id, "preview", r.Revision) != 200 {
		t.Fatal("could not bind legacy pack")
	}
	r = pendingReviews(t, a, 1)[0]
	if !r.CanApprove || r.Files[1].EpisodeID != 102 {
		t.Fatal(r)
	}
	c.seasonIDs = []int{102, 101, 103}
	if decision(a, id, "preview", r.Revision) != 409 {
		t.Fatal("changed IDs replaced the preview")
	}
}

func TestRetryMidnightKeepsEarlierPrice(t *testing.T) {
	a, p, _ := fixture(t)
	id := addJob(t, a)
	q := a.Queue
	q.limits.Daily = gib
	p.err = context.DeadlineExceeded
	q.Process(t.Context(), id)
	p.err = nil
	approveRetry(t, a, id)
	if err := a.Store.Mutate(id, func(j *Job) error { j.Status = "Downloading"; return nil }); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 21, 23, 59, 59, 0, warsaw).Add(-apiTimeout)
	q.now = func() time.Time { before := now; now = now.Add(apiTimeout + 2*time.Second); return before }
	src := source(t, a)
	q.provider = seasonProvider{p, func(s Source) (FileQuote, error) {
		cost := int64(10)
		return FileQuote{Charge: &cost, Hash: "fixture"}, nil
	}}
	if _, err := q.resolve(t.Context(), id, &src, false); err == nil || p.resolves.Load() != 1 {
		t.Fatal("expected cancelled retry")
	}
	reopenStore(t, a)
	if err := q.Action(id, "delete", true); err != nil {
		t.Fatal(err)
	}
	next := addJob(t, a)
	q.Process(t.Context(), next)
	r := pendingReviews(t, a, 1)[0]
	if r.Files[0].Previous == nil || *r.Files[0].Previous != src.Size || p.resolves.Load() != 1 {
		t.Fatal("lost prior cost", r)
	}
}
