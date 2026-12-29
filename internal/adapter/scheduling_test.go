package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type scheduledProvider struct {
	*concurrentProvider
	submitted  [3]atomic.Int32
	existing   bool
	thirdReady atomic.Bool
	ready      atomic.Bool
	version    atomic.Int32
	checks     atomic.Int32
}

func (p *scheduledProvider) Check(_ context.Context, s Source) (FileQuote, error) {
	p.checks.Add(1)
	for _, row := range p.rows[:4] {
		if row.Filename == s.Filename {
			return FileQuote{Hash: s.Filename, Server: true, Charge: &s.Size}, nil
		}
	}
	return FileQuote{Hash: s.Filename, Charge: &s.Size}, nil
}

func (p *scheduledProvider) startServer(_ context.Context, hash string, reserve func() error) error {
	if err := reserve(); err != nil {
		return err
	}
	for i, row := range p.rows[:3] {
		if row.Filename == hash {
			p.submitted[i].Add(1)
			return nil
		}
	}
	return fmt.Errorf("unexpected server request")
}

func (p *scheduledProvider) serverFiles(context.Context) ([]serverFile, error) {
	var files []serverFile
	for i, r := range p.rows[:4] {
		if i < 3 && !p.existing && p.submitted[i].Load() == 0 {
			continue
		}
		status := json.RawMessage(`"pending"`)
		if i == 3 || p.ready.Load() || i == 2 && p.thirdReady.Load() {
			status = json.RawMessage(`"finish"`)
		}
		files = append(files, serverFile{
			ID: json.Number(fmt.Sprint(10 + i)), Name: r.Filename, Original: r.URL,
			Size: json.Number(fmt.Sprint(r.Size)), Status: status,
			URL: fmt.Sprintf("https://direct.twojlimit.pl/%d/%s", p.version.Load(), r.Filename),
		})
	}
	return files, nil
}

func scheduledQueue(t *testing.T, slots int) (*App, *scheduledProvider) {
	t.Helper()
	a, fake := standalone(t)
	p := &scheduledProvider{concurrentProvider: &concurrentProvider{fakeProvider: fake}}
	q := a.Queue
	q.provider, q.now, q.workers, q.serverDownloads = p, time.Now, slots, true
	q.limits.Reserve = 50 * gib
	return a, p
}

func runScheduled(t *testing.T, q *Queue) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	go q.Run(ctx)
	synctest.Wait()
	return func() { cancel(); synctest.Wait() }
}

func TestSchedulingReadyCopyAndRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := scheduledQueue(t, 2)
		q := a.Queue
		add := func(i int) string {
			return addProgressJob(t, a, p.rows[i], p.rows[i].Size, standaloneFiles[i].directory, false)
		}
		first, second := add(0), add(1)
		stop := runScheduled(t, q)
		defer stop()
		pending := []Job{job(t, a, first), job(t, a, second)}
		for i, j := range pending {
			if j.Server == nil || j.Server.ID != fmt.Sprint(10+i) || j.AttemptID == 0 {
				t.Fatal("missing initial reservation", j)
			}
		}
		ready := add(3)
		time.Sleep(queuePollInterval)
		synctest.Wait()
		if j := job(t, a, ready); j.Status != "Completed" || j.AttemptID != 0 {
			t.Fatal("ready copy held up by server polling", j)
		}
		third, direct := add(2), add(4)
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if p.submitted[2].Load() != 0 || p.checks.Load() != 5 || job(t, a, third).Status != "Queued" || job(t, a, direct).Status != "Completed" {
			t.Fatal("extra purchase, repeated quotes, or direct transfer blocked", p.checks.Load())
		}
		stop()
		reopenStore(t, a)
		next, err := NewQueue(a.Store, p, nil, q.directory, "", true)
		if err != nil {
			t.Fatal(err)
		}
		defer next.Close()
		next.freeSpace, next.client, next.validate = q.freeSpace, q.client, q.validate
		next.workers, next.serverDownloads, next.limits = 2, true, q.limits
		a.Queue = next
		defer runScheduled(t, next)()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if p.submitted[2].Load() != 0 {
			t.Fatal("restart lost preparation limit")
		}
		p.ready.Store(true)
		time.Sleep(12 * time.Second)
		synctest.Wait()
		for i, before := range pending {
			j := job(t, a, before.ID)
			if j.Status != "Completed" || j.Server == nil || *j.Server != *before.Server || j.AttemptID != before.AttemptID || p.submitted[i].Load() != 1 {
				t.Fatal("restart did not reuse submitted job", j)
			}
		}
		if p.submitted[2].Load() != 1 || job(t, a, third).Status != "Completed" {
			t.Fatal("waiting submission did not resume")
		}
		var count int
		var available int64
		if err := a.Store.db.QueryRow("SELECT (SELECT count(*) FROM transfer_attempts),available FROM transfer_balance").Scan(&count, &available); err != nil || count != 4 || available != 100*gib-4*p.rows[0].Size {
			t.Fatal("unexpected spend", count, available, err)
		}
		history, err := a.Sab(t.Context(), url.Values{"mode": {"history"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(history)
		for i, id := range []string{first, second, third, ready, direct} {
			path := filepath.Join(next.directory, standaloneFiles[i].directory, id)
			data, err := os.ReadFile(filepath.Join(path, p.rows[i].Filename))
			if err != nil || !bytes.Equal(data, testData) || !bytes.Contains(raw, []byte(path)) {
				t.Fatal("missing import path or incorrect media", path, err)
			}
		}
	})
}

func TestSchedulingExistingCopyFinishesAtCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := scheduledQueue(t, 2)
		p.existing = true
		add := func(i int) string {
			return addProgressJob(t, a, p.rows[i], p.rows[i].Size, "movies", false)
		}
		first, second := add(0), add(1)
		defer runScheduled(t, a.Queue)()
		third := add(2)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if job(t, a, third).Status != "Queued" || p.checks.Load() != 3 {
			t.Fatal("an existing pending file should wait without repeated quotes")
		}
		p.thirdReady.Store(true)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if job(t, a, first).Status != "Downloading" || job(t, a, second).Status != "Downloading" || job(t, a, third).Status != "Completed" {
			t.Fatal("the next server poll did not release a finished copy")
		}
		for i := range p.submitted {
			if p.submitted[i].Load() != 0 {
				t.Fatal("existing copy was purchased")
			}
		}
	})
}

func TestSchedulingReadyCopiesTakeNextSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := scheduledQueue(t, 2)
		q := a.Queue
		add := func(i int) string { return addProgressJob(t, a, p.rows[i], p.rows[i].Size, "movies", false) }
		first, second := add(0), add(1)
		started := make(chan string, 6)
		release := make(chan struct{})
		q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			started <- req.URL.Path
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case <-release:
				return responseFor(testData, 200, nil), nil
			}
		})
		defer runScheduled(t, q)()
		add(4)
		add(5)
		last := add(6)
		p.ready.Store(true)
		time.Sleep(11 * time.Second)
		synctest.Wait()
		if len(started) != 2 || job(t, a, last).Status != "Queued" {
			t.Fatal("local concurrency exceeded")
		}
		<-started
		<-started
		p.version.Store(1)
		release <- struct{}{}
		synctest.Wait()
		if len(started) != 1 || !strings.HasPrefix(<-started, "/1/") {
			t.Fatal("ready copy did not get the next slot with a fresh URL")
		}
		if err := q.Action(first, "pause", false); err != nil {
			t.Fatal(err)
		}
		close(release)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if job(t, a, first).Status != "Paused" || job(t, a, second).Status != "Completed" || job(t, a, last).Status != "Completed" {
			t.Fatal("pause or handoff stranded a job")
		}
		if err := q.Action(first, "resume", false); err != nil {
			t.Fatal(err)
		}
		time.Sleep(queuePollInterval)
		synctest.Wait()
		if job(t, a, first).Status != "Completed" || p.submitted[0].Load() != 1 {
			t.Fatal("resumed copy was repurchased")
		}
	})
}

func TestSchedulingLowerLimitAndPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := scheduledQueue(t, 2)
		q := a.Queue
		first := addProgressJob(t, a, p.rows[0], p.rows[0].Size, "movies", false)
		second := addProgressJob(t, a, p.rows[1], p.rows[1].Size, "movies", false)
		stop := runScheduled(t, q)
		stop()
		reopenStore(t, a)
		q.workers = 1
		defer runScheduled(t, q)()
		third := addProgressJob(t, a, p.rows[2], p.rows[2].Size, "audio", false)
		ready := addProgressJob(t, a, p.rows[3], p.rows[3].Size, "pc", false)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if job(t, a, first).Status != "Downloading" || job(t, a, second).Status != "Queued" || job(t, a, ready).Status != "Completed" {
			t.Fatal("resuming with one slot should leave one poller and room for ready files")
		}
		if err := q.Action(first, "pause", false); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if job(t, a, second).Status != "Downloading" || p.submitted[2].Load() != 0 {
			t.Fatal("deferred paid job could not reclaim the free poller")
		}
		if err := q.Action(second, "delete", true); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if job(t, a, third).Status != "Downloading" || p.submitted[2].Load() != 1 {
			t.Fatal("deletion did not free preparation capacity")
		}
		p.ready.Store(true)
		if err := q.Action(first, "resume", false); err != nil {
			t.Fatal(err)
		}
		time.Sleep(12 * time.Second)
		synctest.Wait()
		if job(t, a, first).Status != "Completed" || job(t, a, third).Status != "Completed" || p.submitted[0].Load() != 1 || p.submitted[1].Load() != 1 {
			t.Fatal("resume or delete changed a reservation")
		}
	})
}

func TestSchedulingWaitKeepsDiskReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := scheduledQueue(t, 1)
		q := a.Queue
		size := p.rows[0].Size
		q.freeSpace = func() (uint64, error) { return uint64(gib + size), nil }
		first := addProgressJob(t, a, p.rows[0], size, "movies", false)
		defer runScheduled(t, q)()
		direct := addProgressJob(t, a, p.rows[4], size, "tv", false)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if job(t, a, direct).Error != "insufficient free download space" || p.resolves.Load() != 0 || job(t, a, first).Status != "Downloading" {
			t.Fatal("server wait released disk space or allowed extra spending")
		}
	})
}
