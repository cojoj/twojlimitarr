package adapter

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type concurrentProvider struct {
	*fakeProvider
	serverName string
}

func (p *concurrentProvider) Check(_ context.Context, s Source) (FileQuote, error) {
	return FileQuote{Hash: s.Filename, Charge: &s.Size, Server: s.Filename == p.serverName}, nil
}

func (p *concurrentProvider) Download(_ context.Context, hash string, reserve func() error) (string, error) {
	if err := reserve(); err != nil {
		return "", err
	}
	p.resolves.Add(1)
	return "https://direct.twojlimit.pl/" + hash, nil
}

func (p *concurrentProvider) startServer(_ context.Context, _ string, reserve func() error) error {
	if err := reserve(); err != nil {
		return err
	}
	p.resolves.Add(1)
	return nil
}

func (p *concurrentProvider) serverFiles(context.Context) ([]serverFile, error) {
	return nil, nil
}

func TestConcurrentQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := standalone(t)
		q := a.Queue
		q.workers, q.validate, q.provider = 2, nil, &concurrentProvider{fakeProvider: p}
		var ids []string
		var writers []*io.PipeWriter
		responses := make(map[string]*http.Response)
		for i, size := range []int{16, 12, 8, 8} {
			r, w := io.Pipe()
			defer w.Close()
			writers = append(writers, w)
			responses["/"+p.rows[i].Filename] = streamResponse(r, size*1024, 0)
			ids = append(ids, addProgressJob(t, a, p.rows[i], int64(size)*1024, []string{"movies", "tv"}[i%2], false))
		}
		q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			resp := responses[req.URL.Path]
			context.AfterFunc(req.Context(), func() { resp.Body.Close() })
			return resp, nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() { q.Run(ctx); close(done) }()
		synctest.Wait()
		if p.resolves.Load() != 2 || job(t, a, ids[2]).Status != "Queued" || job(t, a, ids[3]).Status != "Queued" {
			t.Fatal("workers did not claim exactly the first two jobs")
		}
		time.Sleep(time.Second)
		writeChunk(t, writers[0], testData[:4096])
		const zero = "0:00:00"
		readQueue(t, a, "").check(t, "4 K", "4.00", zero, "0:00:03", zero, zero, zero)
		writeChunk(t, writers[1], testData[:2048])
		readQueue(t, a, "").check(t, "6 K", "6.00", "0:00:10", "0:00:03", "0:00:05", "0:00:06", "0:00:10")
		readQueue(t, a, "&cat=movies&start=1").check(t, "6 K", "6.00", "0:00:10", "0:00:06")
		writeChunk(t, writers[0], testData[4096:16*1024])
		writers[0].Close()
		synctest.Wait()
		time.Sleep(queuePollInterval)
		synctest.Wait()
		if job(t, a, ids[0]).Status != "Completed" || job(t, a, ids[2]).Status != "Downloading" || p.resolves.Load() != 3 {
			t.Fatal("free worker did not pick up exactly one waiting job")
		}
		if err := q.Action(ids[2], "pause", false); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		writeChunk(t, writers[1], testData[2048:4096])
		readQueue(t, a, "").check(t, "2 K", "2.00", "0:00:05", "0:00:04", zero, "0:00:05")
		time.Sleep(queuePollInterval)
		synctest.Wait()
		if p.resolves.Load() != 4 {
			t.Fatal("paused job did not free its slot")
		}
		if err := q.Action(ids[3], "delete", true); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		writeChunk(t, writers[1], testData[4096:5120])
		cancel()
		<-done
		if j := job(t, a, ids[1]); j.Status != "Failed" || j.Downloaded != 5120 || !strings.Contains(j.Error, "after acceptance") {
			t.Fatal("shutdown lost progress or allowed automatic resubmission", j)
		}
		if job(t, a, ids[2]).Status != "Paused" || !job(t, a, ids[3]).Archived || p.resolves.Load() != 4 {
			t.Fatal("actions affected other jobs")
		}
	})
}

func TestConcurrentServerWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := standalone(t)
		q := a.Queue
		q.workers, q.serverDownloads = 2, true
		q.provider = &concurrentProvider{fakeProvider: p, serverName: p.rows[0].Filename}
		server := addProgressJob(t, a, p.rows[0], int64(len(testData)), "movies", false)
		direct := addProgressJob(t, a, p.rows[1], int64(len(testData)), "movies", false)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go q.Process(ctx, server)
		synctest.Wait()
		go q.Process(ctx, direct)
		synctest.Wait()
		if job(t, a, server).Server == nil || job(t, a, direct).Status != "Completed" || p.resolves.Load() != 2 {
			t.Fatal("server polling blocked a direct transfer")
		}
		cancel()
		synctest.Wait()
		if job(t, a, server).Status != "Queued" {
			t.Fatal("server polling cannot resume after shutdown")
		}
	})
}

func TestConcurrentLimits(t *testing.T) {
	const size = 60 * gib
	for _, tc := range []struct {
		name, status, message string
		configure             func(*Queue)
	}{
		{"disk", "Failed", "insufficient free", func(q *Queue) { q.freeSpace = func() (uint64, error) { return size + gib, nil } }},
		{"daily", "Paused", "daily transfer limit", func(q *Queue) { q.limits.Daily = size }},
		{"bytes", "Failed", "daily transfer limit", func(q *Queue) { q.dailyBytes = size }},
		{"stale balance", "Failed", "minimum remaining", func(q *Queue) { q.limits.Reserve = gib }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, p := standalone(t)
				q := a.Queue
				q.workers = 2
				tc.configure(q)
				first := addProgressJob(t, a, p.rows[0], size, "movies", false)
				second := addProgressJob(t, a, p.rows[1], size, "movies", false)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					<-req.Context().Done()
					return nil, req.Context().Err()
				})
				go q.Process(ctx, first)
				synctest.Wait()
				go q.Process(ctx, second)
				synctest.Wait()
				if j := job(t, a, second); j.Status != tc.status || !strings.Contains(j.Error, tc.message) || p.resolves.Load() != 1 {
					t.Fatalf("second job %s %q, submissions %d", j.Status, j.Error, p.resolves.Load())
				}
				cancel()
				synctest.Wait()
			})
		})
	}
}

// Hold one real HTTP body open through a second complete download and a
// third quote. The provider keeps reporting its original balance.
func TestConcurrentHTTPBalance(t *testing.T) {
	a, fixtures := standalone(t)
	var charges atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	first := fixtures.rows[1].Filename
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			fmt.Fprint(w, `{"logged":true,"authtoken":"session"}`)
		case "/files/check":
			name := path.Base(r.FormValue("url"))
			fmt.Fprintf(w, `{"file":{"filename":%q,"hash":%q,"chargeuser":%d}}`, name, name, 35*gib)
		case "/account":
			fmt.Fprint(w, `{"account":{"transfer_left_gb":"125"}}`)
		case "/files/download":
			charges.Add(1)
			fmt.Fprintf(w, `{"file":{"url":"https://direct.twojlimit.pl/media/%s"}}`, r.FormValue("hash"))
		default:
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write(testData[:1024])
			w.(http.Flusher).Flush()
			if r.URL.Path == "/media/"+first {
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			w.Write(testData[1024:])
		}
	}))
	defer srv.Close()
	p := newTestAPI("fixture-user", "fixture-password")
	p.base = srv.URL + "/"
	q := a.Queue
	q.provider = p
	a.Config.MaxConcurrentDownloads = 2
	a.Config.Limits.Reserve = 50 * gib
	a = newTestApp(a.Config, a.Store, p, nil, q)
	q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		local := req.Clone(req.Context())
		local.URL.Scheme, local.URL.Host = "http", srv.Listener.Addr().String()
		return srv.Client().Transport.RoundTrip(local)
	})
	var ids []string
	for _, i := range []int{1, 4, 2} {
		ids = append(ids, addProgressJob(t, a, fixtures.rows[i], int64(len(testData)), "movies", false))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); q.Process(ctx, ids[0]) }()
	defer func() { cancel(); <-done }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("first HTTP transfer did not start")
	}
	if q.Process(ctx, ids[0]) || !q.Process(ctx, ids[1]) || job(t, a, ids[1]).Status != "Completed" {
		t.Fatal("expected a separate transfer while the first was open")
	}
	q.Process(ctx, ids[2])
	if j := job(t, a, ids[2]); !strings.Contains(j.Error, "minimum remaining") || charges.Load() != 2 {
		t.Fatalf("reused a completed job's balance: %q, charges %d", j.Error, charges.Load())
	}
	close(release)
	<-done
	if job(t, a, ids[0]).Status != "Completed" {
		t.Fatal("first HTTP transfer did not finish")
	}
}

type heldSubmission struct {
	*fakeProvider
	release chan struct{}
	calls   atomic.Int32
}

func (p *heldSubmission) Download(ctx context.Context, hash string, reserve func() error) (string, error) {
	p.calls.Add(1)
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-p.release:
		return p.fakeProvider.Download(ctx, hash, reserve)
	}
}

func TestConcurrentCancelWaitingSubmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := standalone(t)
		release := make(chan struct{})
		q := a.Queue
		provider := &heldSubmission{fakeProvider: p, release: release}
		q.workers, q.provider = 2, provider
		first := addProgressJob(t, a, p.rows[1], int64(len(testData)), "movies", false)
		second := addProgressJob(t, a, p.rows[4], int64(len(testData)), "tv", false)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go q.Process(ctx, first)
		synctest.Wait()
		go q.Process(ctx, second)
		synctest.Wait()
		if job(t, a, second).Status != "Downloading" || provider.calls.Load() != 1 {
			t.Fatal("second worker should wait for the first submission")
		}
		if err := q.Action(second, "pause", false); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		close(release)
		synctest.Wait()
		if job(t, a, first).Status != "Completed" || job(t, a, second).Status != "Paused" || p.resolves.Load() != 1 {
			t.Fatal("paused submission spent transfer or interrupted its neighbor")
		}
	})
}

func TestConcurrentResumeDuringCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := standalone(t)
		q := a.Queue
		q.workers = 2
		id := addProgressJob(t, a, p.rows[1], int64(len(testData)), "movies", false)
		closing := make(chan struct{})
		q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if p.resolves.Load() == 1 {
				<-req.Context().Done()
				<-closing
				return nil, req.Context().Err()
			}
			return responseFor(testData, 200, nil), nil
		})
		go q.Process(t.Context(), id)
		synctest.Wait()
		if err := q.Action(id, "pause", false); err != nil {
			t.Fatal(err)
		}
		resumed := q.Action(id, "resume", false) == nil
		early := decision(a, id, "approve", job(t, a, id).ReviewRevision)
		claimed := q.Process(t.Context(), id)
		close(closing)
		synctest.Wait()
		if resumed || early != 409 || claimed || p.resolves.Load() != 1 || !job(t, a, id).needsApproval() {
			t.Fatal("retry during cancellation")
		}
		approveRetry(t, a, id)
		if !q.Process(t.Context(), id) || job(t, a, id).Status != "Completed" || p.resolves.Load() != 2 {
			t.Fatal("resumed job did not run once after cancellation")
		}
	})
}

func TestConcurrentBalanceAfterServerRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := standalone(t)
		q := a.Queue
		q.workers, q.serverDownloads, q.limits.Reserve = 2, true, 10*gib
		q.provider = &concurrentProvider{fakeProvider: p, serverName: p.rows[0].Filename}
		server := addProgressJob(t, a, p.rows[0], 60*gib, "movies", false)
		direct := addProgressJob(t, a, p.rows[1], 60*gib, "tv", false)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go q.Process(ctx, server)
		synctest.Wait()
		if job(t, a, server).Server == nil || p.resolves.Load() != 1 {
			t.Fatal("missing server request")
		}
		stop()
		synctest.Wait()
		reopenStore(t, a)
		next, err := NewQueue(a.Store, q.provider, nil, q.directory, "", true)
		if err != nil {
			t.Fatal(err)
		}
		defer next.Close()
		next.now, next.freeSpace, next.client = q.now, q.freeSpace, q.client
		next.workers, next.serverDownloads, next.limits = 2, true, q.limits
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go next.Run(ctx)
		synctest.Wait()
		if job(t, a, server).Status != "Downloading" || !strings.Contains(job(t, a, direct).Error, "minimum remaining") || p.resolves.Load() != 1 {
			t.Error("restart reposted the server job or spent its balance again")
		}
		cancel()
		synctest.Wait()
	})
}

type balanceProvider struct {
	*fakeProvider
	balance, charge int64
}

func (p *balanceProvider) Balance(context.Context) (int64, error) { return p.balance, nil }
func (p *balanceProvider) Check(context.Context, Source) (FileQuote, error) {
	return FileQuote{Hash: "fixture", Charge: &p.charge}, nil
}

func TestConcurrentBalanceBetweenPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := standalone(t)
		q := a.Queue
		q.now = time.Now
		provider := &balanceProvider{p, 100 * gib, 35 * gib}
		q.workers, q.limits.Reserve, q.provider = 2, 10*gib, provider
		var last string
		for _, i := range []int{1, 4, 2} {
			last = addProgressJob(t, a, p.rows[i], int64(len(testData)), "movies", false)
		}
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go q.Run(ctx)
		synctest.Wait()
		if p.resolves.Load() != 2 || job(t, a, last).Status != "Queued" {
			t.Fatal("expected two fast completions")
		}
		time.Sleep(queuePollInterval)
		synctest.Wait()
		stop()
		synctest.Wait()
		if !strings.Contains(job(t, a, last).Error, "minimum remaining") || p.resolves.Load() != 2 {
			t.Fatal("idle workers released outstanding charges")
		}
		// Confirm that both charges posted before the user adds 20 GiB.
		for i, balance := range []int64{30 * gib, 30 * gib, 50 * gib} {
			if i == 1 {
				reopenStore(t, a)
				time.Sleep(30 * time.Second)
			}
			provider.balance = balance
			if err := q.Action(last, "retry", false); err != nil {
				t.Fatal(err)
			}
			q.Process(t.Context(), last)
			if balance == 30*gib && p.resolves.Load() != 2 {
				t.Fatal("spent the same balance twice")
			}
		}
		if j := job(t, a, last); j.Status != "Paused" || j.RetryAt != q.now().Add(30*time.Second).Unix() || p.resolves.Load() != 2 {
			t.Fatal("a single higher reading unlocked a charge", j)
		}
		reopenStore(t, a)
		time.Sleep(29 * time.Second)
		if q.Process(t.Context(), last) {
			t.Fatal("retried before confirmation was due")
		}
		time.Sleep(time.Second)
		q.Process(t.Context(), last)
		if job(t, a, last).Status != "Completed" || p.resolves.Load() != 3 {
			t.Fatal("confirmed top-up not credited after restart")
		}
	})
}

func TestConcurrentStaleBalanceRebound(t *testing.T) {
	a, p := standalone(t)
	q := a.Queue
	now := q.now()
	q.now = func() time.Time { return now }
	provider := &balanceProvider{p, 100 * gib, 35 * gib}
	q.workers, q.limits.Reserve, q.provider = 2, 10*gib, provider
	var waiting string
	for i, reading := range []int64{100 * gib, 65 * gib, 100 * gib} {
		provider.balance = reading
		if i == 1 {
			// Establish the first debit before the next submission. The
			// later 100 GiB rebound must still wait for confirmation.
			if err := q.checkBalance(t.Context(), provider.charge); err != nil {
				t.Fatal(err)
			}
			now = now.Add(31 * time.Second)
		}
		waiting = addProgressJob(t, a, p.rows[i], int64(len(testData)), "movies", false)
		q.Process(t.Context(), waiting)
	}
	if j := job(t, a, waiting); j.Status != "Paused" || j.RetryAt == 0 || p.resolves.Load() != 2 {
		t.Fatal("stale rebound authorized a third charge", j)
	}
	// A second job must not confirm the same cached value immediately.
	other := addProgressJob(t, a, p.rows[3], int64(len(testData)), "movies", false)
	q.Process(t.Context(), other)
	if job(t, a, other).Status != "Paused" || p.resolves.Load() != 2 {
		t.Fatal("second worker bypassed the wait")
	}
	// Smaller jobs may use the 30 GiB already available.
	provider.charge = 10 * gib
	small := addProgressJob(t, a, p.rows[4], int64(len(testData)), "tv", false)
	q.Process(t.Context(), small)
	if job(t, a, small).Status != "Completed" || p.resolves.Load() != 3 {
		t.Fatal("blocked spending from the confirmed balance")
	}
	provider.balance, provider.charge = 20*gib, 35*gib
	now = now.Add(30 * time.Second)
	q.Process(t.Context(), waiting)
	if j := job(t, a, waiting); !strings.Contains(j.Error, "minimum remaining") || p.resolves.Load() != 3 {
		t.Fatal("credited an increase the provider did not confirm", j)
	}
}

func TestConcurrentBalanceReconciliation(t *testing.T) {
	for _, outcome := range []string{"reflected", "uncertain", "rejected locally"} {
		t.Run(outcome, func(t *testing.T) {
			a, p := standalone(t)
			q := a.Queue
			provider := &balanceProvider{p, 100 * gib, 60 * gib}
			q.provider, q.limits.Reserve = provider, 10*gib
			first := addProgressJob(t, a, p.rows[1], int64(len(testData)), "movies", false)
			second := addProgressJob(t, a, p.rows[4], int64(len(testData)), "tv", false)
			switch outcome {
			case "uncertain":
				p.err = context.DeadlineExceeded
			case "rejected locally":
				if _, err := a.Store.db.Exec("CREATE TRIGGER reject BEFORE UPDATE ON jobs WHEN NEW.status='Downloading' AND json_extract(NEW.data,'$.AttemptID')>0 BEGIN SELECT RAISE(ABORT,'write failure'); END;"); err != nil {
					t.Fatal(err)
				}
			}
			q.Process(t.Context(), first)
			p.err = nil
			switch outcome {
			case "reflected":
				provider.balance, provider.charge = 40*gib, 25*gib
			case "rejected locally":
				if p.resolves.Load() != 0 {
					t.Fatal("sent despite failed transaction")
				}
				if _, err := a.Store.db.Exec("DROP TRIGGER reject"); err != nil {
					t.Fatal(err)
				}
			}
			q.Process(t.Context(), second)
			j := job(t, a, second)
			if outcome == "uncertain" {
				if !strings.Contains(j.Error, "minimum remaining") || p.resolves.Load() != 1 {
					t.Fatal("forgot uncertain charge")
				}
			} else if j.Status != "Completed" {
				t.Fatal("deducted a debit twice or failed to roll back", j.Error)
			}
		})
	}
}

func TestConcurrentRetryAfterLastByte(t *testing.T) {
	for _, validator := range []bool{false, true} {
		t.Run(fmt.Sprintf("etag=%t", validator), func(t *testing.T) {
			a, p, _ := fixture(t)
			id := addJob(t, a)
			q := a.Queue
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				if validator {
					w.Header().Set("ETag", `"v1"`)
				}
				if requests.Add(1) == 1 {
					// Drop a chunked response after the payload, before its terminator.
					w.(http.Flusher).Flush()
					w.Write(testData)
					w.(http.Flusher).Flush()
					panic(http.ErrAbortHandler)
				}
				if r.Header.Get("Range") != "" || r.Header.Get("If-Range") != "" {
					t.Error("requested a range beyond EOF")
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				w.Write(testData)
			}))
			defer srv.Close()
			q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				local := req.Clone(req.Context())
				local.URL.Scheme, local.URL.Host = "http", srv.Listener.Addr().String()
				return srv.Client().Transport.RoundTrip(local)
			})
			q.Process(t.Context(), id)
			if j := job(t, a, id); j.Status != "Completed" || requests.Load() != 2 || p.resolves.Load() != 1 {
				t.Fatalf("status %s, HTTP requests %d, paid requests %d", j.Status, requests.Load(), p.resolves.Load())
			}
		})
	}
}
