package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func addScheduledFile(t *testing.T, a *App, p *scheduledProvider, i int) string {
	return addProgressJob(t, a, p.rows[i], p.rows[i].Size, standaloneFiles[i].directory, false)
}

func advanceScheduler(n int) {
	time.Sleep(time.Duration(n) * time.Second)
	synctest.Wait()
}

type expiringCopy struct {
	*scheduledProvider
	expired   atomic.Bool
	listError atomic.Bool
	seen      atomic.Int32
	replace   bool
}

func (p *expiringCopy) serverFiles(ctx context.Context) ([]serverFile, error) {
	if p.listError.Load() {
		return nil, fmt.Errorf("temporary listing error")
	}
	files, err := p.scheduledProvider.serverFiles(ctx)
	if p.expired.Load() && p.submitted[2].Load() == 0 {
		filtered := files[:0]
		for _, f := range files {
			if f.ID.String() == "12" && p.replace {
				f.ID = "37"
			}
			if f.ID.String() != "12" {
				filtered = append(filtered, f)
			}
		}
		return filtered, err
	}
	if p.checks.Load() >= 2 {
		p.seen.Add(1)
	}
	return files, err
}

func TestSchedulerPreservesExistingCopy(t *testing.T) {
	for _, scenario := range []string{"room", "full", "full restart", "changed ID"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				slots := 1
				if scenario == "room" {
					slots = 2
				}
				a, p := scheduledQueue(t, slots)
				p.existing = true
				pr := &expiringCopy{scheduledProvider: p, replace: scenario == "changed ID"}
				a.Queue.provider = pr
				a.Queue.dailyBytes = 2 * p.rows[0].Size
				addScheduledFile(t, a, p, 0)
				stop := runScheduled(t, a.Queue)
				defer stop()
				id := addScheduledFile(t, a, p, 2)
				advanceScheduler(4)
				before := job(t, a, id)
				if scenario != "room" && before.Status != "Queued" {
					t.Fatal("expected deferral", before.Status)
				}
				if pr.seen.Load() == 0 || p.checks.Load() != 2 {
					t.Fatal("not probed")
				}
				pr.expired.Store(true)
				p.ready.Store(true)
				if scenario == "full restart" || scenario == "changed ID" {
					stop()
					reopenStore(t, a)
					q, e := NewQueue(a.Store, pr, nil, a.Queue.directory, "", true)
					if e != nil {
						t.Fatal(e)
					}
					defer q.Close()
					q.client, q.freeSpace, q.limits, q.serverDownloads = a.Queue.client, a.Queue.freeSpace, a.Queue.limits, true
					q.dailyBytes = a.Queue.dailyBytes
					a.Queue = q
					defer runScheduled(t, q)()
				}
				advanceScheduler(75)
				j := job(t, a, id)
				report, err := a.Queue.transferReport(t.Context(), 1)
				if err != nil || report.Budget == nil || report.Budget.Used != 2*p.rows[0].Size || report.Totals.Reused != 2 || report.Totals.Server != 0 || report.Totals.Quoted != 0 {
					t.Fatal("expected exactly two reused copies and no new charges", report, err)
				}
				if p.submitted[2].Load() != 0 || j.Status != "Failed" || j.Server == nil || j.Server.ID != "12" || !strings.Contains(j.Error, "server file not found") {
					t.Error("lost the original server ID or bought another copy", j.Status, j.Error)
				}
			})
		})
	}
}

func TestSchedulerLocalCopyReleasesPreparationCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := scheduledQueue(t, 2)
		q := a.Queue
		held := make(chan struct{})
		q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			select {
			case <-held:
				return responseFor(testData, 200, nil), nil
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		})
		first := addScheduledFile(t, a, p, 0)
		copyID := addScheduledFile(t, a, p, 3)
		defer runScheduled(t, q)()
		advanceScheduler(2)
		next := addScheduledFile(t, a, p, 1)
		advanceScheduler(60)

		if p.submitted[1].Load() != 1 || job(t, a, next).Status != "Downloading" || job(t, a, first).Status != "Downloading" || job(t, a, copyID).Status != "Downloading" {
			t.Error("local copy consumed a preparation slot")
		}
		addScheduledFile(t, a, p, 2)
		advanceScheduler(2)
		if p.submitted[2].Load() != 0 {
			t.Fatal("preparation bound exceeded")
		}
		close(held)
		advanceScheduler(2)
	})
}

type seasonRequote struct {
	*fakeProvider
	quotes, bought atomic.Int32
	release        atomic.Bool
	increaseAfter  int32
}

func (p *seasonRequote) Check(_ context.Context, s Source) (FileQuote, error) {
	charge := int64(100)
	if s.Filename == testName && p.quotes.Add(1) > p.increaseAfter && p.increaseAfter > 0 {
		charge = 1000
	}
	return FileQuote{Server: s.Filename == testName || s.Filename == "Block.mkv" || strings.HasSuffix(s.Filename, ".002"), Hash: s.Filename, Charge: &charge}, nil
}

func (p *seasonRequote) startServer(_ context.Context, name string, reserve func() error) error {
	if err := reserve(); err != nil {
		return err
	}
	if name == testName {
		p.bought.Add(1)
	}
	return nil
}

func (p *seasonRequote) serverFiles(context.Context) ([]serverFile, error) {
	status := json.RawMessage(`"pending"`)
	if p.release.Load() {
		status = json.RawMessage(`"finish"`)
	}
	row := serverFile{ID: "10", Original: "https://files.test/block", Name: "Block.mkv", Size: json.Number(fmt.Sprint(len(testData))), Status: status, URL: "https://direct.twojlimit.pl/one"}
	files := []serverFile{row}
	if p.bought.Load() > 0 {
		row.Name = testName
		row.Original = "https://files.test/2"
		row.ID = "11"
		files = append(files, row)
	}
	return files, nil
}

func TestSchedulerSeasonPrice(t *testing.T) {
	for _, scenario := range []string{"immediate", "full", "during wait", "after restart"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, p, _ := seasonFixture(t)
				q := a.Queue
				pr := &seasonRequote{fakeProvider: p, increaseAfter: 1}
				if scenario == "during wait" || scenario == "after restart" {
					pr.increaseAfter = 2
				}
				q.now = time.Now
				q.serverDownloads = true
				q.provider = pr
				q.limits.Reserve = 50 * gib
				if scenario != "immediate" {
					addProgressJob(t, a, SearchRow{Filename: "Block.mkv", URL: "https://files.test/block"}, int64(len(testData)), "movies", false)
				}
				stop := runScheduled(t, q)
				defer stop()
				id := seasonJob(t, a)
				advanceScheduler(4)
				j := job(t, a, id)
				if pr.increaseAfter == 2 && (j.Status != "Queued" || j.Volume != 1) {
					t.Fatal("expected second episode waiting for capacity", j.Status, j.Error)
				}
				if scenario == "after restart" {
					stop()
					reopenStore(t, a)
					defer runScheduled(t, q)()
				}
				pr.release.Store(true)
				advanceScheduler(20)
				j = job(t, a, id)
				var spent int64
				if err := a.Store.db.QueryRow("SELECT COALESCE(SUM(bytes), 0) FROM transfer_attempts WHERE job_id=?", id).Scan(&spent); err != nil {
					t.Fatal(err)
				}

				if spent != 100 || j.Volume != 1 || j.Status != "Failed" || !j.needsApproval() || j.Error != errReviewPrice.Error() || pr.bought.Load() != 0 {
					t.Fatal("accepted a price increase", j.Status, j.Error, spent)
				}
				approveRetry(t, a, id)
				advanceScheduler(3)
				if j := job(t, a, id); j.Status != "Completed" || pr.bought.Load() != 1 || p.resolves.Load() != 2 {
					t.Fatal("manual retry did not refresh only outstanding episodes", j.Status, j.Error)
				}
			})
		})
	}
}

type mirrorChange struct {
	*scheduledProvider
	changed                     atomic.Bool
	mirrorChecks, primaryChecks atomic.Int32
}

func (p *mirrorChange) Check(ctx context.Context, s Source) (FileQuote, error) {
	if s.Filename != testName {
		return p.scheduledProvider.Check(ctx, s)
	}
	if s.URL == "https://mirror.test/next" {
		p.mirrorChecks.Add(1)
		if !p.changed.Load() {
			return FileQuote{Server: true, Hash: "mirror", Charge: &s.Size}, nil
		}
	} else {
		p.primaryChecks.Add(1)
		if p.changed.Load() {
			return FileQuote{Hash: "original", Charge: &s.Size}, nil
		}
	}
	return FileQuote{}, errFileUnavailable
}

func TestSchedulerPinnedHostAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := scheduledQueue(t, 1)
		pr := &mirrorChange{scheduledProvider: p}
		q := a.Queue
		q.provider = pr
		q.hostFallback = true
		addScheduledFile(t, a, p, 0)
		stop := runScheduled(t, q)
		defer stop()
		s, err := a.Store.SaveSource(Source{Filename: testName, URL: "https://first.test/original", Host: "first.test", Mirrors: []mirror{{URL: "https://mirror.test/next", Host: "mirror.test"}}, Size: int64(len(testData))})
		if err != nil {
			t.Fatal(err)
		}
		id, err := q.Add(t.Context(), s.ID, false, "tv")
		if err != nil {
			t.Fatal(err)
		}
		advanceScheduler(3)
		j := job(t, a, id)
		current, _ := a.Store.Source(j.SourceID)

		if current.Host != "mirror.test" || j.Status != "Queued" {
			t.Fatal("bad fixture")
		}
		stop()
		reopenStore(t, a)
		next, e := NewQueue(a.Store, pr, nil, q.directory, "", true)
		if e != nil {
			t.Fatal(e)
		}
		defer next.Close()
		next.client, next.freeSpace, next.limits, next.serverDownloads, next.hostFallback = q.client, q.freeSpace, q.limits, true, true
		a.Queue = next
		pr.changed.Store(true)
		defer runScheduled(t, next)()
		advanceScheduler(4)
		j = job(t, a, id)
		current, _ = a.Store.Source(j.SourceID)

		if p.resolves.Load() != 0 || current.Host != "mirror.test" || j.Status != "Failed" || pr.primaryChecks.Load() != 1 || pr.mirrorChecks.Load() != 2 {
			t.Error("paid on a different host after restart")
		}
	})
}

func TestSchedulerReadyAtDeadline(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprint(held), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, p := scheduledQueue(t, 1)
				q := a.Queue
				release := make(chan struct{})
				q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/"+p.rows[4].Filename {
						select {
						case <-release:
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
					}
					return responseFor(testData, 200, nil), nil
				})
				server := addScheduledFile(t, a, p, 0)
				go q.Process(t.Context(), server)
				synctest.Wait()
				if held {
					local := addScheduledFile(t, a, p, 4)
					go q.Process(t.Context(), local)
					synctest.Wait()
				}
				time.Sleep(2*time.Hour - time.Second)
				synctest.Wait()
				p.ready.Store(true)
				advanceScheduler(2)
				close(release)
				synctest.Wait()
				j := job(t, a, server)

				if j.Status != "Completed" {
					t.Error("discarded a ready copy on slot handoff")
				}
			})
		})
	}
}

type lateCopy struct {
	*scheduledProvider
	appears   atomic.Bool
	sightings atomic.Int32
	ambiguous bool
	onePoll   bool
	direct    bool
}

func (p *lateCopy) Check(ctx context.Context, s Source) (FileQuote, error) {
	quote, err := p.scheduledProvider.Check(ctx, s)
	if p.direct && p.sightings.Load() > 0 && s.Filename == p.rows[2].Filename {
		quote.Server = false
	}
	return quote, err
}

func (p *lateCopy) serverFiles(ctx context.Context) ([]serverFile, error) {
	f, e := p.scheduledProvider.serverFiles(ctx)
	if p.appears.Load() {
		if p.sightings.Add(1) > 1 && p.onePoll {
			return f, e
		}
		r := p.rows[2]
		f = append(f, serverFile{ID: "81", Name: r.Filename, Original: r.URL, Size: json.Number(fmt.Sprint(r.Size)), Status: json.RawMessage(`"finish"`), URL: "https://direct.twojlimit.pl/late"})
		if p.ambiguous {
			other := f[len(f)-1]
			other.ID = "82"
			f = append(f, other)
		}
	}
	return f, e
}

func TestSchedulerLateCopy(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		t.Run(fmt.Sprint(ambiguous), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, p := scheduledQueue(t, 1)
				pr := &lateCopy{scheduledProvider: p, ambiguous: ambiguous}
				a.Queue.provider = pr
				addScheduledFile(t, a, p, 0)
				defer runScheduled(t, a.Queue)()
				id := addScheduledFile(t, a, p, 2)
				advanceScheduler(3)
				if p.checks.Load() != 2 || p.submitted[2].Load() != 0 {
					t.Fatal("bad setup")
				}
				pr.appears.Store(true)
				advanceScheduler(10)
				if ambiguous {
					if j := job(t, a, id); j.Status != "Failed" || !strings.Contains(j.Error, "ambiguous") || p.submitted[2].Load() != 0 {
						t.Fatal("ambiguous late copy accepted", j.Status, j.Error)
					}
					return
				}
				if j := job(t, a, id); j.Status != "Completed" || j.Server == nil || j.Server.ID != "81" || p.submitted[2].Load() != 0 || pr.sightings.Load() == 0 {
					t.Error("newly visible finished copy ignored", j.Status, j.Error)
				}
			})
		})
	}
}

func checkUnbilledFailure(t *testing.T, a *App, p *scheduledProvider, id, reason string) {
	t.Helper()
	j := job(t, a, id)
	var attempts int
	if err := a.Store.db.QueryRow("SELECT COUNT(*) FROM transfer_attempts WHERE job_id=?", id).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if j.Status != "Failed" || !strings.Contains(j.Error, reason) || attempts != 0 || p.submitted[2].Load() != 0 || p.resolves.Load() != 0 {
		t.Fatalf("status=%s error=%q attempts=%d server=%d direct=%d", j.Status, j.Error, attempts, p.submitted[2].Load(), p.resolves.Load())
	}
	if report, err := a.Queue.transferReport(t.Context(), 1); err != nil || report.Totals.Failed != 1 {
		t.Fatal("expected one failed attempt in transfer statistics", report, err)
	}
}

func TestSchedulerAmbiguousPollStopsPurchase(t *testing.T) {
	for _, mode := range []string{"disappears", "switches to direct", "restart"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, p := scheduledQueue(t, 2)
				q := a.Queue
				pr := &lateCopy{scheduledProvider: p, ambiguous: true, onePoll: mode != "switches to direct", direct: mode == "switches to direct"}
				q.provider = pr
				q.Webhooks = NewWebhooks(Config{WebhookURL: "https://hooks.test"})
				addScheduledFile(t, a, p, 0)
				addScheduledFile(t, a, p, 1)
				stop := runScheduled(t, q)
				defer stop()
				id := addScheduledFile(t, a, p, 2)
				advanceScheduler(3)
				if p.checks.Load() != 3 || job(t, a, id).Status != "Queued" {
					t.Fatal("expected a deferred job")
				}
				pr.appears.Store(true)
				p.ready.Store(mode == "disappears")
				advanceScheduler(10)
				if pr.sightings.Load() == 0 {
					t.Fatal("no shared poll")
				}
				if mode == "restart" {
					stop()
					reopenStore(t, a)
					next, err := NewQueue(a.Store, pr, nil, q.directory, "", true)
					if err != nil {
						t.Fatal(err)
					}
					defer next.Close()
					next.client, next.freeSpace, next.limits = q.client, q.freeSpace, q.limits
					next.workers, next.serverDownloads, next.Webhooks = 2, true, q.Webhooks
					a.Queue = next
					p.ready.Store(true)
					defer runScheduled(t, next)()
				}
				advanceScheduler(15)
				checkUnbilledFailure(t, a, p, id, "ambiguous")
				if len(q.Webhooks.events) != 2 {
					t.Fatal("expected approval and failure notifications")
				}
				review, failure := <-q.Webhooks.events, <-q.Webhooks.events
				if review.JobID != id || review.Event != "approval.required" || failure.JobID != id || failure.Event != "download.failed" {
					t.Error(review, failure)
				}
				if r := pendingReviews(t, a, 1)[0]; r.CanApprove || r.RetryReason != "copy_conflict" || a.Queue.Action(id, "retry", false) == nil {
					t.Error("unresolved server conflict", r)
				}
			})
		})
	}
}

type deferredQuote struct {
	*scheduledProvider
	cost *int64
}

func (p *deferredQuote) Check(ctx context.Context, s Source) (FileQuote, error) {
	quote, err := p.scheduledProvider.Check(ctx, s)
	if s.Filename == p.rows[2].Filename && !p.ready.Load() {
		quote.Charge = p.cost
	}
	return quote, err
}

func TestSchedulerInvalidQuoteRequiresRetry(t *testing.T) {
	overDaily, overReserve := int64(2*gib), int64(55*gib)
	for _, tc := range []struct {
		reason string
		cost   *int64
		daily  int64
	}{
		{"valid transfer cost", nil, 0},
		{"entire daily transfer limit", &overDaily, gib},
		{"minimum remaining transfer", &overReserve, 0},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, p := scheduledQueue(t, 2)
				q := a.Queue
				q.provider = &deferredQuote{p, tc.cost}
				q.limits.Daily = tc.daily
				addScheduledFile(t, a, p, 0)
				addScheduledFile(t, a, p, 1)
				defer runScheduled(t, q)()
				id := addScheduledFile(t, a, p, 2)
				advanceScheduler(3)
				if p.checks.Load() != 3 {
					t.Fatal("expected initial quote at capacity")
				}
				p.ready.Store(true)
				advanceScheduler(15)
				checkUnbilledFailure(t, a, p, id, tc.reason)
				if err := q.Action(id, "retry", false); err != nil {
					t.Fatal(err)
				}
				advanceScheduler(3)
				if job(t, a, id).Status != "Completed" || p.submitted[2].Load() != 1 {
					t.Error("manual retry did not accept the new quote exactly once")
				}
			})
		})
	}
}

func TestSchedulerMissingCopyReleasesSpace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := scheduledQueue(t, 2)
		p.existing = true
		pr := &expiringCopy{scheduledProvider: p}
		q := a.Queue
		q.provider = pr
		q.freeSpace = func() (uint64, error) { return uint64(gib + 3*p.rows[0].Size), nil }
		addScheduledFile(t, a, p, 0)
		addScheduledFile(t, a, p, 1)
		defer runScheduled(t, q)()
		id := addScheduledFile(t, a, p, 2)
		advanceScheduler(3)
		pr.expired.Store(true)
		advanceScheduler(50)
		if j := job(t, a, id); j.Status != "Queued" || j.Server == nil || j.Server.ID != "12" {
			t.Fatal("lost the bound copy during its grace period")
		}
		advanceScheduler(20)
		ready := addScheduledFile(t, a, p, 3)
		advanceScheduler(3)
		if j := job(t, a, ready); j.Status != "Completed" {
			t.Error("ready copy blocked by stale reservation", j.Status, j.Error)
		}
		checkUnbilledFailure(t, a, p, id, "server file not found")
		if j := job(t, a, id); j.Server == nil || j.Server.ID != "12" {
			t.Error("missing copy lost its identity")
		}
	})
}

func TestSchedulerListingErrorDoesNotExpireCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := scheduledQueue(t, 1)
		p.existing = true
		pr := &expiringCopy{scheduledProvider: p}
		a.Queue.provider = pr
		addScheduledFile(t, a, p, 0)
		defer runScheduled(t, a.Queue)()
		id := addScheduledFile(t, a, p, 2)
		advanceScheduler(65)
		pr.listError.Store(true)
		advanceScheduler(20)
		if j := job(t, a, id); j.Status != "Queued" || j.Server == nil || j.Server.ID != "12" {
			t.Fatal("listing errors treated as a missing copy", j.Status, j.Error)
		}
		pr.listError.Store(false)
		p.thirdReady.Store(true)
		advanceScheduler(12)
		if j := job(t, a, id); j.Status != "Completed" || p.submitted[2].Load() != 0 {
			t.Error("did not reuse the copy after listing recovered", j.Status, j.Error)
		}
	})
}

func TestSchedulerDeferredCopyPriority(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := scheduledQueue(t, 1)
		p.existing = true
		q := a.Queue
		addScheduledFile(t, a, p, 0)
		defer runScheduled(t, q)()
		older := addProgressJob(t, a, p.rows[5], p.rows[5].Size, "movies", true)
		copyID := addScheduledFile(t, a, p, 2)
		advanceScheduler(3)
		if p.checks.Load() != 2 {
			t.Fatal("bad setup")
		}
		release := make(chan struct{})
		starts := make(chan string, 3)
		q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			starts <- filepath.Base(req.URL.Path)
			if req.URL.Path == "/"+p.rows[4].Filename || req.URL.Path == "/"+p.rows[5].Filename {
				select {
				case <-release:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			return responseFor(testData, 200, nil), nil
		})
		active := addScheduledFile(t, a, p, 4)
		advanceScheduler(3)
		p.thirdReady.Store(true)
		advanceScheduler(6)
		if e := q.Action(older, "resume", false); e != nil {
			t.Fatal(e)
		}
		if e := q.Action(active, "pause", false); e != nil {
			t.Fatal(e)
		}
		advanceScheduler(3)

		if len(starts) < 2 || <-starts != p.rows[4].Filename || <-starts != p.rows[2].Filename || job(t, a, copyID).Status != "Completed" {
			t.Error("a paid direct job jumped a known finished deferred copy", job(t, a, copyID).Status, job(t, a, older).Status)
		}
		close(release)
		advanceScheduler(3)
		if job(t, a, older).Status != "Completed" {
			t.Fatal("resumed transfer never ran")
		}
	})
}

func TestSchedulerDeferredSeasonKeepsSpace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p, _ := seasonFixture(t)
		q := a.Queue
		pr := &seasonRequote{fakeProvider: p}
		q.now = time.Now
		q.serverDownloads = true
		q.provider = pr
		q.limits.Reserve = 50 * gib
		size := int64(len(testData))
		q.freeSpace = func() (uint64, error) {
			free := int64(gib) + 4*size
			err := filepath.Walk(q.directory, func(_ string, info os.FileInfo, e error) error {
				if e == nil && info.Mode().IsRegular() {
					free -= info.Size()
				}
				return e
			})
			return uint64(free), err
		}
		block := addProgressJob(t, a, SearchRow{Filename: "Block.mkv", URL: "https://files.test/block"}, size, "movies", false)
		defer runScheduled(t, q)()
		id := seasonJob(t, a)
		advanceScheduler(4)
		j := job(t, a, id)
		if j.Volume != 1 || j.Status != "Queued" {
			t.Fatal("not deferred", j.Status, j.Volume, j.Error)
		}

		other := addProgressJob(t, a, SearchRow{Filename: "Other.mkv", URL: "https://files.test/other"}, size, "movies", false)
		advanceScheduler(3)
		pr.release.Store(true)
		advanceScheduler(15)
		j = job(t, a, id)

		if j.Status != "Completed" || job(t, a, block).Status != "Completed" || job(t, a, other).Error != "insufficient free download space" {
			t.Error("paid season lost disk reservation", j.Status, j.Error, job(t, a, other).Status)
		}
	})
}

func TestSchedulerMultipartReservationAfterRestart(t *testing.T) {
	for _, action := range []string{"pause", "delete"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := len(testData) * 2 / 3
				a, p, id := archiveFixture(t, []string{"Fixture.2026.mkv.001", "Fixture.2026.mkv.002"}, [][]byte{testData[:n], testData[n:]})
				q := a.Queue
				q.provider = &seasonRequote{fakeProvider: p}
				q.serverDownloads = true
				if err := q.Action(id, "pause", false); err != nil {
					t.Fatal(err)
				}
				size := int64(len(testData))
				addProgressJob(t, a, SearchRow{Filename: "Block.mkv", URL: "https://files.test/block"}, size, "movies", false)
				stop := runScheduled(t, q)
				defer stop()
				if err := q.Action(id, "resume", false); err != nil {
					t.Fatal(err)
				}
				advanceScheduler(3)
				if j := job(t, a, id); j.Volume != 1 || j.Status != "Queued" || p.resolves.Load() != 1 {
					t.Fatal("first volume was not staged", j.Status, j.Error)
				}
				stop()
				reopenStore(t, a)
				next, err := NewQueue(a.Store, q.provider, nil, q.directory, "", true)
				if err != nil {
					t.Fatal(err)
				}
				defer next.Close()
				next.archives, next.serverDownloads, next.client = true, true, q.client
				a.Queue = next
				// Exactly enough for the blocker, second part and joined output.
				free := uint64(gib + 3*size - int64(n))
				next.freeSpace = func() (uint64, error) { return free, nil }
				defer runScheduled(t, next)()
				if err := next.checkSpace(); err != nil {
					t.Fatal(err)
				}
				free--
				if next.checkSpace() == nil {
					t.Fatal("lost the remaining part or joined output reservation")
				}
				if err := next.Action(id, action, false); err != nil {
					t.Fatal(err)
				}
				if err := next.checkSpace(); err != nil {
					t.Fatal("reservation leaked after", action, err)
				}
			})
		})
	}
}

func TestSchedulerOutstandingChargesProtectReserve(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := scheduledQueue(t, 2)
		q := a.Queue
		size := p.rows[0].Size
		q.limits.Reserve = 100*gib - 2*size - (gib+99)/100
		addScheduledFile(t, a, p, 0)
		addScheduledFile(t, a, p, 1)
		defer runScheduled(t, q)()
		id := addScheduledFile(t, a, p, 4)
		advanceScheduler(4)
		j := job(t, a, id)
		if !strings.Contains(j.Error, "minimum remaining") || p.resolves.Load() != 0 {
			t.Fatal("reserve bypass")
		}
	})
}
