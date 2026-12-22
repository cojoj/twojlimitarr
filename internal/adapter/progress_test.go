package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

type queueView struct {
	Speed, KBPerSec, TimeLeft, Status string
	Slots                             []struct {
		ID                                   string `json:"nzo_id"`
		Status, TimeLeft, MBLeft, Percentage string
	}
}

func readQueue(t *testing.T, a *App, params string) queueView {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api?mode=queue&output=json"+params, nil)
	r.Header.Set("X-Api-Key", a.Config.APIKey)
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	var response struct{ Queue queueView }
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != 200 {
		t.Fatalf("queue response %d: %s", w.Code, w.Body)
	}
	return response.Queue
}

func (v queueView) check(t *testing.T, speed, kb, eta string, slots ...string) {
	t.Helper()
	if v.Speed != speed || v.KBPerSec != kb || v.TimeLeft != eta || len(v.Slots) != len(slots) {
		t.Fatalf("expected speed %q (%s KiB/s), ETA %s, %d jobs, got %+v", speed, kb, eta, len(slots), v)
	}
	for i, want := range slots {
		if v.Slots[i].TimeLeft != want {
			t.Fatalf("slot %d expected ETA %s, got %+v", i, want, v)
		}
	}
}

// A pipe lets the real transfer loop block between chunks under the test clock.
func streamResponse(r *io.PipeReader, size, offset int) *http.Response {
	resp := responseFor(nil, 200, nil)
	resp.Body = r
	resp.ContentLength = int64(size - offset)
	if offset > 0 {
		resp.StatusCode = 206
		resp.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, size-1, size))
	}
	return resp
}

func writeChunk(t *testing.T, w *io.PipeWriter, chunk []byte) {
	t.Helper()
	if _, err := w.Write(chunk); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
}

func TestQueueSpeedAndStalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p, _ := fixture(t)
		id := addJob(t, a)
		const zero = "0:00:00"
		readQueue(t, a, "").check(t, "0", "0.00", zero, zero)
		r, w := io.Pipe()
		defer w.Close()
		a.Queue.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			return streamResponse(r, len(testData), 0), nil
		})
		go a.Queue.Process(t.Context(), id)
		synctest.Wait()
		time.Sleep(500 * time.Millisecond)
		writeChunk(t, w, testData[:1024])
		readQueue(t, a, "").check(t, "0", "0.00", zero, zero)
		time.Sleep(1500 * time.Millisecond)
		writeChunk(t, w, testData[1024:4096])
		for range 3 {
			v := readQueue(t, a, "")
			v.check(t, "2 K", "2.00", "0:00:10", "0:00:10")
			if v.Status != "Downloading" || v.Slots[0].ID != id || v.Slots[0].Percentage != "17" || v.Slots[0].MBLeft != mb(int64(len(testData)-4096)) {
				t.Fatal(v)
			}
		}
		time.Sleep(250 * time.Millisecond)
		readQueue(t, a, "").check(t, "2 K", "2.00", "0:00:10", "0:00:10")
		time.Sleep(1750 * time.Millisecond)
		readQueue(t, a, "").check(t, "1 K", "1.00", "0:00:19", "0:00:19")
		time.Sleep(8 * time.Second)
		stalled := readQueue(t, a, "")
		stalled.check(t, "0", "0.00", zero, zero)
		if stalled.Slots[0].Status != "Downloading" || stalled.Slots[0].Percentage != "17" {
			t.Fatal("stall changed job state", stalled)
		}
		writeChunk(t, w, testData[4096:5120])
		time.Sleep(time.Second)
		writeChunk(t, w, testData[5120:6144])
		readQueue(t, a, "").check(t, "1 K", "1.00", "0:00:17", "0:00:17")
		writeChunk(t, w, testData[6144:])
		readQueue(t, a, "").check(t, "0", "0.00", zero, zero)
		w.Close()
		synctest.Wait()
		readQueue(t, a, "").check(t, "0", "0.00", zero)
		if job(t, a, id).Status != "Completed" || p.resolves.Load() != 1 {
			t.Fatal("wrong completion or transfer charge count")
		}
	})
}

func TestQueueSpeedAfterServerWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newServerFixture(t)
		q := f.a.Queue
		q.now = time.Now
		f.list = func() string {
			if f.starts == 0 {
				return serverList()
			}
			if f.lists < 5 {
				return serverList(serverRow("75"))
			}
			return serverList(serverRow(`"finish"`))
		}
		r, w := io.Pipe()
		defer w.Close()
		q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
			return streamResponse(r, len(testData), 0), nil
		})
		go q.Process(t.Context(), f.id)
		synctest.Wait()
		time.Sleep(25 * time.Second)
		pending := readQueue(t, f.a, "")
		pending.check(t, "0", "0.00", "0:00:00", "0:00:00")
		if pending.Slots[0].Status != "Downloading" || pending.Slots[0].Percentage != "0" {
			t.Fatal("remote staging reported local bytes", pending)
		}
		time.Sleep(6 * time.Second)
		writeChunk(t, w, testData[:1024])
		readQueue(t, f.a, "").check(t, "1 K", "1.00", "0:00:22", "0:00:22")
		writeChunk(t, w, testData[1024:])
		w.Close()
		synctest.Wait()
		if job(t, f.a, f.id).Status != "Completed" || f.starts != 1 {
			t.Fatal("server job did not finish in one submission")
		}
	})
}

func TestQueueSpeedAfterTransportRetry(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprintf("resume=%t", resume), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, p, _ := fixture(t)
				id := addJob(t, a)
				first, w1 := io.Pipe()
				second, w2 := io.Pipe()
				defer w1.Close()
				defer w2.Close()
				offset := 0
				if resume {
					offset = 8 * 1024
				}
				a.Queue.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					if req.Header.Get("Range") == "" {
						return streamResponse(first, len(testData), 0), nil
					}
					if req.Header.Get("Range") != "bytes=8192-" || req.Header.Get("If-Range") != `"v1"` {
						t.Error("bad resume headers")
					}
					return streamResponse(second, len(testData), offset), nil
				})
				go a.Queue.Process(t.Context(), id)
				synctest.Wait()
				time.Sleep(time.Second)
				writeChunk(t, w1, testData[:7168])
				time.Sleep(time.Second / 2)
				writeChunk(t, w1, testData[7168:8192])
				if readQueue(t, a, "").Slots[0].Percentage != "34" {
					t.Fatal("live progress behind last write")
				}
				w1.CloseWithError(io.ErrUnexpectedEOF)
				synctest.Wait()
				backoff := readQueue(t, a, "")
				backoff.check(t, "0", "0.00", "0:00:00", "0:00:00")
				if backoff.Slots[0].Percentage != "34" {
					t.Fatal("backoff lost progress")
				}
				time.Sleep(time.Second)
				synctest.Wait()
				start := readQueue(t, a, "")
				start.check(t, "0", "0.00", "0:00:00", "0:00:00")
				if start.Slots[0].MBLeft != mb(int64(len(testData)-offset)) {
					t.Fatal("wrong resume baseline", start)
				}
				time.Sleep(time.Second)
				writeChunk(t, w2, testData[offset:offset+1024])
				want := "0:00:22"
				if resume {
					want = "0:00:14"
				}
				readQueue(t, a, "").check(t, "1 K", "1.00", want, want)
				writeChunk(t, w2, testData[offset+1024:])
				w2.Close()
				synctest.Wait()
				if job(t, a, id).Status != "Completed" || p.resolves.Load() != 1 {
					t.Fatal("transport retry changed billing or corrupted the file")
				}
			})
		})
	}
}

func addProgressJob(t *testing.T, a *App, row SearchRow, size int64, cat string, paused bool) string {
	t.Helper()
	src, err := a.Store.SaveSource(Source{Filename: row.Filename, URL: row.URL, Size: size})
	if err != nil {
		t.Fatal(err)
	}
	id, err := a.Queue.Add(t.Context(), src.ID, paused, cat)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func startQueueStream(t *testing.T, a *App, id string, validator bool) *io.PipeWriter {
	t.Helper()
	size := int(job(t, a, id).Size)
	r, w := io.Pipe()
	a.Queue.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		resp := streamResponse(r, size, 0)
		if !validator {
			resp.Header.Del("ETag")
		}
		return resp, nil
	})
	go a.Queue.Process(t.Context(), id)
	synctest.Wait()
	return w
}

func TestQueueCumulativeETA(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := standalone(t)
		var ids []string
		for i, cat := range []string{"movies", "tv", "movies", "books", "movies", "tv"} {
			ids = append(ids, addProgressJob(t, a, p.rows[i], 16*1024, cat, i == 0 || i == 2))
		}
		q := a.Queue
		if err := a.Store.Mutate(ids[3], func(j *Job) error { j.Status = "Failed"; return nil }); err != nil {
			t.Fatal(err)
		}
		if err := q.Action(ids[5], "delete", false); err != nil {
			t.Fatal(err)
		}
		w := startQueueStream(t, a, ids[1], true)
		defer w.Close()
		time.Sleep(time.Second)
		writeChunk(t, w, testData[:4096])
		if err := q.Action(ids[0], "resume", false); err != nil {
			t.Fatal(err)
		}
		const zero = "0:00:00"
		readQueue(t, a, "").check(t, "4 K", "4.00", "0:00:13", "0:00:08", "0:00:03", zero, zero, "0:00:13")
		readQueue(t, a, "&cat=movies").check(t, "4 K", "4.00", "0:00:13", "0:00:08", zero, "0:00:13")
		readQueue(t, a, "&category=movies&start=2&limit=1").check(t, "4 K", "4.00", "0:00:13", "0:00:13")
		time.Sleep(200 * time.Millisecond)
		writeChunk(t, w, testData[4096:8192])
		if err := q.Action(ids[1], "pause", false); err != nil {
			t.Fatal(err)
		}
		checkPaused := func() {
			t.Helper()
			v := readQueue(t, a, "")
			v.check(t, "0", "0.00", zero, zero, zero, zero, zero, zero)
			if v.Slots[1].Status != "Paused" || v.Slots[1].Percentage != "50" {
				t.Fatal("pause lost the last write", v.Slots[1])
			}
		}
		checkPaused()
		w.Close()
		synctest.Wait()
		reopenStore(t, a)
		checkPaused()
		folder, err := q.Folder(ids[1])
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filepath.Join(folder, p.rows[1].Filename+".part"))
		if err != nil || info.Size() != 8192 {
			t.Fatal("partial file not preserved", err)
		}
	})
}

func TestQueueETAIncludesWorkerWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := standalone(t)
		q := a.Queue
		q.validate = nil
		var ids []string
		sizes := []int{2048, 1024, 1024, 1024, 1024, 1024}
		for i, size := range sizes {
			cat := []string{"movies", "tv"}[i%2]
			ids = append(ids, addProgressJob(t, a, p.rows[i], int64(size), cat, false))
		}

		// Transfer exactly 1 KiB per second and let the worker schedule each job.
		requests := 0
		q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
			size := sizes[requests]
			requests++
			r, w := io.Pipe()
			go func() {
				defer w.Close()
				for n := 0; n < size; n += 1024 {
					time.Sleep(time.Second)
					if _, err := w.Write(testData[n : n+1024]); err != nil {
						t.Error(err)
						return
					}
				}
			}()
			return streamResponse(r, size, 0), nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go q.Run(ctx)
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		at := time.Now()
		v := readQueue(t, a, "")
		filtered := readQueue(t, a, "&cat=tv&start=2&limit=1")
		time.Sleep(11 * time.Second)
		synctest.Wait()
		var want []string
		for _, id := range ids {
			j := job(t, a, id)
			if j.Status != "Completed" {
				t.Fatal("job did not finish", j.Status)
			}
			want = append(want, fmt.Sprintf("0:00:%02d", int(j.Finished.Sub(at).Seconds())))
		}
		v.check(t, "1 K", "1.00", "0:00:11", want...)
		filtered.check(t, "1 K", "1.00", "0:00:11", "0:00:11")
	})
}

func TestQueueSpeedAfterSparseWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, _ := fixture(t)
		w := startQueueStream(t, a, addJob(t, a), true)
		defer w.Close()
		time.Sleep(100 * time.Millisecond)
		writeChunk(t, w, testData[:16*1024])
		time.Sleep(9800 * time.Millisecond)
		writeChunk(t, w, testData[16*1024:17*1024])
		time.Sleep(9 * time.Second)
		writeChunk(t, w, testData[17*1024:18*1024])
		time.Sleep(100 * time.Millisecond)
		// Only the two 1 KiB writes are still in the ten-second window.
		readQueue(t, a, "").check(t, "205", "0.20", "0:00:25", "0:00:25")
		time.Sleep(900 * time.Millisecond)
		readQueue(t, a, "").check(t, "102", "0.10", "0:00:50", "0:00:50")
		writeChunk(t, w, testData[18*1024:])
		w.Close()
		synctest.Wait()
	})
}

func TestQueueETAForPartialFile(t *testing.T) {
	const size = 16 * 1024
	for _, tc := range []struct {
		name, eta, wantRange string
		written              int
	}{
		{"restart", "0:00:08", "", 15 * 1024},
		{"resume", "0:00:05", "bytes=15360-", 15 * 1024},
		{"complete without validator", "0:00:04", "", size},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, p := standalone(t)
				first := addProgressJob(t, a, p.rows[0], size, "movies", false)
				second := addProgressJob(t, a, p.rows[6], size, "books", false)
				w := startQueueStream(t, a, first, tc.wantRange != "")
				defer w.Close()
				writeChunk(t, w, testData[:tc.written])
				if err := a.Queue.Action(first, "pause", false); err != nil {
					t.Fatal(err)
				}
				w.Close()
				synctest.Wait()
				w = startQueueStream(t, a, second, true)
				defer w.Close()
				time.Sleep(time.Second)
				writeChunk(t, w, testData[:4096])
				if err := a.Queue.Action(first, "resume", false); err != nil {
					t.Fatal(err)
				}
				readQueue(t, a, "").check(t, "4 K", "4.00", tc.eta, tc.eta, "0:00:03")
				writeChunk(t, w, testData[4096:size])
				w.Close()
				synctest.Wait()
				a.Queue.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					if tc.written == size {
						t.Error("complete partial file was downloaded again")
					}
					if got := req.Header.Get("Range"); got != tc.wantRange {
						t.Errorf("Range %q, want %q", got, tc.wantRange)
					}
					if tc.wantRange == "" {
						return responseFor(testData[:size], 200, nil), nil
					}
					return responseFor(testData[tc.written:size], 206, map[string]string{"Content-Range": "bytes 15360-16383/16384"}), nil
				})
				a.Queue.Process(t.Context(), first)
				if job(t, a, first).Status != "Completed" {
					t.Fatal("rescheduled job did not finish")
				}
			})
		})
	}
}

func TestQueueETAAcrossDailyReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p := standalone(t)
		q := a.Queue
		now := time.Date(2026, 1, 1, 23, 58, 0, 0, warsaw)
		q.now = func() time.Time { return now }
		q.limits.Daily = 32 * 1024
		used := addProgressJob(t, a, p.rows[0], 16*1024, "movies", false)
		due := addProgressJob(t, a, p.rows[3], 24*1024, "pc", false)
		active := addProgressJob(t, a, p.rows[6], 16*1024, "books", false)
		later := addProgressJob(t, a, p.rows[7], 8*1024, "other", false)
		q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
			return responseFor(testData[:16*1024], 200, nil), nil
		})
		q.Process(t.Context(), used)
		q.Process(t.Context(), due)
		w := startQueueStream(t, a, active, true)
		defer w.Close()
		time.Sleep(time.Second)
		writeChunk(t, w, testData[:4096])
		readQueue(t, a, "").check(t, "4 K", "4.00", "0:00:06", "0:00:00", "0:00:03", "0:00:06")
		now = now.Add(2 * time.Minute)
		time.Sleep(time.Second)
		writeChunk(t, w, testData[4096:8192])
		v := readQueue(t, a, "")
		v.check(t, "4 K", "4.00", "0:00:12", "0:00:00", "0:00:02", "0:00:12")
		if v.Slots[0].Status != "Paused" {
			t.Fatal("retry started before the active transfer finished")
		}
		writeChunk(t, w, testData[8192:16*1024])
		w.Close()
		synctest.Wait()
		q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
			return responseFor(make([]byte, 24*1024), 200, nil), nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go q.Run(ctx)
		synctest.Wait()
		if job(t, a, due).Status != "Completed" || job(t, a, later).Status != "Queued" {
			t.Fatal("worker order disagrees with ETA")
		}
	})
}

func TestRollingDownloadRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var m transferMeter
		m.start("job", 1<<30)
		total := int64(1 << 30)
		for i := range 24 {
			time.Sleep(time.Second)
			if i < 14 {
				total += 10 << 20
			} else {
				total += 1 << 20
			}
			m.record(total)
		}
		_, _, rate := m.snapshot()
		if rate != 1<<20 {
			t.Fatalf("old samples affected current rate: %v", rate)
		}
	})
}

func TestSABSpeedAndTimeFormat(t *testing.T) {
	for rate, want := range map[float64]string{0: "0", 500: "500", 1024: "1 K", 1048575: "1.0 M", 1.5 * (1 << 20): "1.5 M", 2 * (1 << 30): "2.0 G"} {
		if got := speedText(rate); got != want {
			t.Errorf("%f bytes/s: got %q want %q", rate, got, want)
		}
	}
	for bytes, want := range map[float64]string{0: "0:00:00", 0.1: "0:00:01", 60: "0:01:00", 3661: "1:01:01", 86400: "1:00:00:00", 183845: "2:03:04:05", 1 << 62: "0:00:00"} {
		if got := (queueEstimate{bytes: bytes}).timeLeft(1); got != want {
			t.Errorf("%v bytes: got %q want %q", bytes, got, want)
		}
	}
}
