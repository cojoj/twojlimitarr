package adapter

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestConcurrentDiskWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := standalone(t)
		q := a.Queue
		release := make(chan struct{})
		held := &heldSubmission{fakeProvider: p, release: release}
		q.workers, q.provider = 2, held
		size := int64(len(testData))
		q.dailyBytes, q.limits.Reserve = size, gib
		first := addProgressJob(t, a, p.rows[1], size, "movies", false)
		second := addProgressJob(t, a, p.rows[4], size, "tv", false)
		free := uint64(2 * gib)
		q.freeSpace = func() (uint64, error) { return free, nil }
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go q.Process(ctx, first)
		synctest.Wait()
		go q.Process(ctx, second)
		synctest.Wait()
		if held.calls.Load() != 1 || job(t, a, second).Status != "Downloading" {
			t.Fatal("second job did not wait for submission")
		}
		free = gib
		if err := q.Action(first, "pause", false); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		close(release)
		synctest.Wait()
		if p.resolves.Load() != 0 || job(t, a, second).Error != "insufficient free download space" {
			t.Fatal("spent transfer after the disk filled")
		}
		var used int
		if err := a.Store.db.QueryRow("SELECT (SELECT count(*) FROM budget)+(SELECT count(*) FROM transfer_attempts)").Scan(&used); err != nil || used != 0 {
			t.Fatal("consumed budget while out of space", err)
		}
		free = 2 * gib
		if err := q.Action(second, "retry", false); err != nil {
			t.Fatal(err)
		}
		q.Process(ctx, second)
		if job(t, a, second).Status != "Completed" || p.resolves.Load() != 1 {
			t.Fatal("retry after freeing space failed")
		}
	})
}

func TestConcurrentDiskWriteDuringSample(t *testing.T) {
	a, p := standalone(t)
	q := a.Queue
	q.workers = 2
	q.provider = &concurrentProvider{fakeProvider: p}
	size := int64(len(testData))
	first := addProgressJob(t, a, p.rows[1], size, "movies", false)
	second := addProgressJob(t, a, p.rows[4], size, "tv", false)
	part := filepath.Join(q.directory, "movies", first, p.rows[1].Filename+".part")
	r, w := io.Pipe()
	q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/"+p.rows[1].Filename {
			return streamResponse(r, int(size), 0), nil
		}
		return responseFor(testData, 200, nil), nil
	})
	sampled := false
	q.freeSpace = func() (uint64, error) {
		free := uint64(gib + 2*size)
		if p.resolves.Load() == 2 && !sampled {
			sampled = true
			// Deliver data during the post-submission space check. If a write
			// reaches disk during the sample, reflect that in the free byte count.
			if _, e := w.Write(testData[:4096]); e != nil {
				return 0, e
			}
			deadline := time.Now().Add(50 * time.Millisecond)
			for time.Now().Before(deadline) {
				info, e := os.Stat(part)
				if e != nil {
					return 0, e
				}
				if info.Size() > 0 {
					return free - uint64(info.Size()), nil
				}
				time.Sleep(time.Millisecond)
			}
		}
		return free, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer r.Close()
		q.Process(t.Context(), first)
	}()
	defer func() { w.Close(); <-done }()
	// An empty pipe write waits for the transfer loop's first read.
	if _, err := w.Write(nil); err != nil {
		t.Fatal("first job did not reach transfer", err)
	}
	q.Process(t.Context(), second)
	if !sampled || job(t, a, second).Status != "Completed" {
		t.Fatal("second job did not fit alongside the first write")
	}
	if _, err := w.Write(testData[4096:]); err != nil {
		t.Fatal(err)
	}
	w.Close()
	<-done
	if job(t, a, first).Status != "Completed" || p.resolves.Load() != 2 {
		t.Fatal("both jobs should fit exactly")
	}
}

func TestConcurrentDiskRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := standalone(t)
		q := a.Queue
		q.workers = 2
		q.provider = &concurrentProvider{fakeProvider: p}
		size := int64(len(testData))
		first := addProgressJob(t, a, p.rows[1], size, "movies", false)
		second := addProgressJob(t, a, p.rows[4], size, "tv", false)
		part := filepath.Join(q.directory, "movies", first, p.rows[1].Filename+".part")
		q.freeSpace = func() (uint64, error) {
			free := uint64(gib + 2*size)
			if info, e := os.Stat(part); e == nil {
				free -= uint64(info.Size())
			}
			return free, nil
		}
		r, w := io.Pipe()
		defer w.Close()
		tries := 0
		q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/"+p.rows[1].Filename {
				tries++
				if tries == 1 {
					resp := streamResponse(r, int(size), 0)
					resp.Header.Del("ETag")
					return resp, nil
				}
				if req.Header.Get("Range") != "" {
					t.Error("resumed without a validator")
				}
				return responseFor(testData, 200, nil), nil
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go q.Process(ctx, first)
		synctest.Wait()
		writeChunk(t, w, testData[:4096])
		go q.Process(ctx, second)
		synctest.Wait()
		w.CloseWithError(io.ErrUnexpectedEOF)
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		if job(t, a, first).Status != "Completed" || job(t, a, second).Status != "Downloading" || tries != 2 || p.resolves.Load() != 2 {
			t.Error("full retry should fit without another charge")
		}
		stop()
		synctest.Wait()
	})
}

func TestConcurrentPartialDuringDiskCheck(t *testing.T) {
	for _, tc := range []struct{ name, action, del string }{
		{"pause", "pause", "0"},
		{"keep files", "delete", "0"},
		{"remove files", "delete", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p := standalone(t)
			q := a.Queue
			q.workers = 2
			first := addProgressJob(t, a, p.rows[0], int64(len(testData)), "movies", false)
			second := addProgressJob(t, a, p.rows[1], int64(len(testData)), "tv", false)
			folder, err := q.Folder(second)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.MkdirAll(folder, 0700); err != nil {
				t.Fatal(err)
			}
			part := filepath.Join(folder, p.rows[1].Filename+".part")
			if err = os.WriteFile(part, testData[:4096], 0600); err != nil {
				t.Fatal(err)
			}
			if err = a.Store.Mutate(second, func(j *Job) error { j.Downloaded = 4096; return nil }); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			entered, release := make(chan struct{}), make(chan struct{})
			once := true
			q.freeSpace = func() (uint64, error) {
				if once {
					once = false
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
						return 0, ctx.Err()
					}
				}
				return 5 * gib, nil
			}
			firstDone, secondDone := make(chan struct{}), make(chan struct{})
			go func() { defer close(firstDone); q.Process(ctx, first) }()
			select {
			case <-entered:
			case <-firstDone:
				t.Fatal("first job missed the space check")
			}
			go func() { defer close(secondDone); q.Process(ctx, second) }()
			for job(t, a, second).Status != "Downloading" && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			_, err = a.Sab(ctx, url.Values{"mode": {"queue"}, "name": {tc.action}, "value": {second}, "del_files": {tc.del}}, nil)
			close(release)
			<-firstDone
			<-secondDone
			if err != nil || ctx.Err() != nil || p.resolves.Load() != 1 {
				t.Fatalf("action %v, context %v, submissions %d", err, ctx.Err(), p.resolves.Load())
			}
			b, err := os.ReadFile(part)
			if tc.del == "1" {
				if !os.IsNotExist(err) {
					t.Fatal("explicit delete kept data")
				}
			} else if err != nil || !bytes.Equal(b, testData[:4096]) || job(t, a, second).Downloaded != 4096 {
				t.Fatal("cancelled worker discarded partial data", err)
			}
		})
	}
}

func TestConcurrentKeepFilesAfterLateResponse(t *testing.T) {
	a, _, _ := fixture(t)
	id := addJob(t, a)
	makePartial(t, a, id)
	a.Queue.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if err := a.Queue.Action(id, "delete", false); err != nil {
			t.Fatal(err)
		}
		// An HTTP 200 response to Range would normally truncate the file.
		return responseFor(testData, 200, nil), nil
	})
	a.Queue.Process(t.Context(), id)
	dir, err := a.Queue.Folder(id)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, testName+".part"))
	if err != nil || !bytes.Equal(b, testData[:100]) || !job(t, a, id).Archived {
		t.Fatal("late response truncated a kept file", err)
	}
}
