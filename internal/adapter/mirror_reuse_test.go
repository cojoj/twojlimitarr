package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type mirrorAccount struct {
	*fakeProvider
	files                []serverFile
	afterSelection       []serverFile
	checkErr, listErr    error
	refreshErr           error
	offline              string
	server               bool
	checks, lists, posts int
}

func (p *mirrorAccount) Check(_ context.Context, s Source) (FileQuote, error) {
	p.checks++
	if s.URL == p.offline {
		return FileQuote{}, errFileUnavailable
	}
	if p.checkErr != nil {
		return FileQuote{}, p.checkErr
	}
	return FileQuote{Hash: s.URL, Server: p.server, Charge: &s.Size}, nil
}

func (p *mirrorAccount) serverFiles(context.Context) ([]serverFile, error) {
	p.lists++
	if p.lists > 1 && (p.afterSelection != nil || p.refreshErr != nil) {
		return p.afterSelection, p.refreshErr
	}
	return p.files, p.listErr
}

func (p *mirrorAccount) startServer(_ context.Context, _ string, reserve func() error) error {
	if err := reserve(); err != nil {
		return err
	}
	p.posts++
	return fmt.Errorf("unexpected server purchase")
}

func mirrorFixture(t *testing.T) (*App, *mirrorAccount, *fakeCatalog, Source) {
	t.Helper()
	a, fake, catalog := fixture(t)
	fake.rows = hostRows(testName)
	a = hostApp(a)
	src := source(t, a)
	if len(src.Mirrors) != 2 {
		t.Fatal("expected a grouped result")
	}
	p := &mirrorAccount{fakeProvider: fake}
	q := a.Queue
	q.provider, q.serverDownloads, q.now = p, true, time.Now
	q.limits.Reserve = 50 * gib
	return a, p, catalog, src
}

func mirrorJob(t *testing.T) (*App, *mirrorAccount, *fakeCatalog, Source, string) {
	t.Helper()
	a, p, catalog, src := mirrorFixture(t)
	id, err := a.Queue.Add(t.Context(), src.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	return a, p, catalog, src, id
}

func finishedMirror(raw, id string) serverFile {
	return serverFile{
		ID: json.Number(id), Original: raw, Name: testName, Size: json.Number(fmt.Sprint(len(testData))),
		Status: json.RawMessage(`"finish"`), URL: "https://direct.twojlimit.pl/copy/" + id,
	}
}

type interruptMirror struct {
	*mirrorAccount
	at string
}

func (p *interruptMirror) Check(ctx context.Context, s Source) (FileQuote, error) {
	if p.at == "quote" {
		<-ctx.Done()
		return FileQuote{}, ctx.Err()
	}
	return p.mirrorAccount.Check(ctx, s)
}

func (p *interruptMirror) serverFiles(ctx context.Context) ([]serverFile, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestCrossMirrorInterruptedSelection(t *testing.T) {
	for _, at := range []string{"gate", "quote", "listing", "pause"} {
		t.Run(at, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, p, c, src, id := mirrorJob(t)
				q := a.Queue
				q.workers = 2
				p.files = []serverFile{finishedMirror(src.Mirrors[0].URL, "42")}
				q.provider = &interruptMirror{p, at}
				if at == "gate" {
					q.submitting <- struct{}{}
				}
				stop := runScheduled(t, q)
				if job(t, a, id).Status != "Downloading" {
					t.Fatal("worker did not claim job")
				}
				if at == "pause" {
					if err := q.Action(id, "pause", false); err != nil {
						t.Fatal(err)
					}
				}
				stop()
				reopenStore(t, a)
				next, err := NewQueue(a.Store, p, c, q.directory, "", true)
				if err != nil {
					t.Fatal(err)
				}
				defer next.Close()
				next.client, next.validate, next.freeSpace = q.client, q.validate, q.freeSpace
				cfg := a.Config
				cfg.Limits, cfg.ServerDownloadsEnabled, cfg.MaxConcurrentDownloads = q.limits, true, 2
				a = newTestApp(cfg, a.Store, p, c, next)
				if at == "pause" {
					if err := next.Action(id, "resume", false); err != nil {
						t.Fatal(err)
					}
				}
				defer runScheduled(t, next)()
				j := job(t, a, id)
				if j.Status != "Completed" || j.Server == nil || j.Server.ID != "42" || p.posts != 0 || p.resolves.Load() != 0 || reportFor(t, a, "").Totals.Reused != 1 {
					t.Fatal("lost reuse on restart", j.Status, j.Error, p.posts, p.resolves.Load())
				}
			})
		})
	}
}

func TestCrossMirrorRecheckListing(t *testing.T) {
	for _, mode := range []string{"duplicate primary", "duplicate mirror", "timeout", "failed copy", "unsafe link"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _, src, id := mirrorJob(t)
			q := a.Queue
			f := finishedMirror(src.Mirrors[0].URL, "42")
			switch mode {
			case "duplicate primary", "duplicate mirror":
				if mode == "duplicate primary" {
					f.Original = src.URL
				}
				p.files = append(p.files, finishedMirror(f.Original, "43"))
			case "timeout":
				p.listErr = context.DeadlineExceeded
			case "failed copy":
				f.Status = json.RawMessage(`"error_download"`)
			case "unsafe link":
				f.URL = "https://other.example.test/42"
			}
			p.files = append(p.files, f)
			for range 2 {
				q.Process(t.Context(), id)
				j := job(t, a, id)
				if j.Status != "Failed" || j.AttemptID != 0 || p.posts != 0 || p.resolves.Load() != 0 {
					t.Fatal("unresolved listing allowed a purchase", j.Status, j.Error)
				}
				reopenStore(t, a)
				if err := q.Action(id, "retry", false); err != nil {
					t.Fatal(err)
				}
			}
			p.listErr = nil
			p.files = []serverFile{finishedMirror(src.Mirrors[1].URL, "44")}
			q.Process(t.Context(), id)
			j := job(t, a, id)
			if j.Status != "Completed" || j.Server == nil || j.Server.ID != "44" || p.posts != 0 || p.resolves.Load() != 0 {
				t.Fatal("corrected listing did not recover", j.Status, j.Error)
			}
		})
	}
}

func TestCrossMirrorPendingBlocksRecovery(t *testing.T) {
	a, p, _, src := mirrorFixture(t)
	q := a.Queue
	q.failureRecovery = true
	id, err := q.Add(t.Context(), src.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	p.checkErr = errFileUnavailable
	f := finishedMirror(src.Mirrors[1].URL, "43")
	f.Status = json.RawMessage(`"pending"`)
	p.files = []serverFile{f}
	q.Process(t.Context(), id)
	j := job(t, a, id)
	if j.Archived || j.Status != "Failed" || !strings.Contains(j.Error, "pending") {
		t.Fatal("sent a pending copy to Arr recovery", j.Status, j.Error)
	}
	p.files[0] = finishedMirror(f.Original, "43")
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	j = job(t, a, id)
	if j.Status != "Completed" || j.Server == nil || j.Server.ID != "43" || p.posts != 0 || p.resolves.Load() != 0 {
		t.Fatal("pending copy not reused", j.Status, j.Error)
	}
}

func TestCrossMirrorRefresh(t *testing.T) {
	for _, mode := range []string{"late ready", "late direct", "late duplicates", "pending missing", "pending replaced", "pending finished", "failed before ready", "empty"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, p, _, src, id := mirrorJob(t)
				p.offline, p.server = src.URL, mode != "late direct"
				second, third := finishedMirror(src.Mirrors[0].URL, "42"), finishedMirror(src.Mirrors[1].URL, "43")
				pending := second
				pending.Status = json.RawMessage(`"pending"`)
				want := ""
				switch mode {
				case "late ready", "late direct":
					pending.Original, pending.ID = third.Original, third.ID
					p.files, p.afterSelection = []serverFile{pending}, []serverFile{third}
					want = "43"
				case "late duplicates":
					p.afterSelection = []serverFile{third, finishedMirror(third.Original, "44")}
				case "pending missing":
					p.files, p.afterSelection = []serverFile{pending}, []serverFile{}
				case "pending replaced":
					p.files, p.afterSelection = []serverFile{pending}, []serverFile{finishedMirror(second.Original, "44")}
				case "pending finished":
					p.files, p.afterSelection = []serverFile{pending}, []serverFile{second}
					want = "42"
				case "failed before ready":
					p.offline = ""
					second.Status = json.RawMessage(`"error_download"`)
					p.files = []serverFile{second, third}
					want = "43"
				case "empty":
					p.server = false
				}
				q := a.Queue
				q.Process(t.Context(), id)
				j := job(t, a, id)
				if mode == "empty" {
					selected, err := a.Store.Source(j.SourceID)
					if err != nil || selected.URL != second.Original || p.resolves.Load() != 1 || p.posts != 0 || j.Status != "Completed" {
						t.Fatal("lost host order", j.Status, j.Error)
					}
					return
				}
				if want == "" {
					if j.Status != "Failed" || j.Server != nil {
						t.Fatal("unsafe refreshed listing", j.Status, j.Error)
					}
					if mode == "pending missing" || mode == "pending replaced" {
						reopenStore(t, a)
						if err := q.Action(id, "retry", false); err != nil {
							t.Fatal(err)
						}
						q.Process(t.Context(), id)
						j = job(t, a, id)
						if j.Status != "Failed" {
							t.Fatal("lost pending identity on retry", j.Status)
						}
					}
				} else if j.Status != "Completed" || j.Server == nil || j.Server.ID != want || reportFor(t, a, "").Totals.Reused != 1 {
					t.Fatal("incorrect copy", j.Status, j.Error, j.Server)
				}
				if p.posts != 0 || p.resolves.Load() != 0 || j.AttemptID != 0 {
					t.Fatal("unexpected purchase", p.posts, p.resolves.Load())
				}
			})
		})
	}
}

func TestCrossMirrorReuse(t *testing.T) {
	for _, mode := range []string{"direct", "server", "offline", "third host", "primary ready"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, p, _, src, id := mirrorJob(t)
				q := a.Queue
				p.server = mode == "server"
				if mode == "offline" {
					p.checkErr = errFileUnavailable
				}
				want := src.Mirrors[0].URL
				if mode == "third host" {
					want = src.Mirrors[1].URL
				}
				if mode == "primary ready" {
					want = src.URL
				}
				p.files = []serverFile{finishedMirror(want, "42")}
				if mode == "primary ready" {
					p.files = append([]serverFile{finishedMirror(src.Mirrors[0].URL, "43")}, p.files...)
				}
				q.dailyBytes = src.Size
				q.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path != "/copy/42" {
						t.Fatal("wrong download URL")
					}
					return responseFor(testData, 200, nil), nil
				})
				q.Process(t.Context(), id)
				j := job(t, a, id)
				selected, err := a.Store.Source(j.SourceID)
				if err != nil || j.Status != "Completed" || selected.URL != want || len(selected.Mirrors) != 2 || j.Server == nil || j.Server.ID != "42" || j.AttemptID != 0 {
					t.Fatal(j.Status, j.Error, selected.URL, err)
				}
				if p.posts != 0 || p.resolves.Load() != 0 || p.lists != 2 || p.checks != 1 {
					t.Fatal("unexpected provider requests", p.posts, p.resolves.Load(), p.lists, p.checks)
				}
				r := reportFor(t, a, "")
				if r.Totals != (transferTotals{Reused: 1, Completed: 1, CompletedBytes: src.Size}) || r.Budget == nil || r.Budget.Used != src.Size {
					t.Fatal("unexpected accounting", r)
				}
				if other, err := q.Add(t.Context(), src.ID, false, "tv"); err != nil || other != id {
					t.Fatal("original grab lost its identity", other, err)
				}
			})
		})
	}
}

func TestCrossMirrorVanishesBeforeTransfer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p, _, src, id := mirrorJob(t)
		p.files = []serverFile{finishedMirror(src.Mirrors[0].URL, "42")}
		p.afterSelection = []serverFile{finishedMirror(src.Mirrors[0].URL, "99"), finishedMirror(src.URL, "43")}
		q := a.Queue
		q.Process(t.Context(), id)
		reopenStore(t, a)
		if err := q.Action(id, "retry", false); err != nil {
			t.Fatal(err)
		}
		q.Process(t.Context(), id)
		j := job(t, a, id)
		if j.Status != "Failed" || !strings.Contains(j.Error, "server file not found") || j.Server == nil || j.Server.ID != "42" {
			t.Fatal("lost original copy", j.Status, j.Error)
		}
		if p.posts != 0 || p.resolves.Load() != 0 || p.checks != 1 || reportFor(t, a, "").Totals.Reused != 1 {
			t.Fatal("lost copy triggered a second request or reservation")
		}
	})
}

func TestCrossMirrorGuards(t *testing.T) {
	for _, mode := range []string{"duplicate", "shared ID", "wrong name", "wrong size", "unsafe link", "unknown status", "unreadable list", "check failed"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _, src, id := mirrorJob(t)
			f := finishedMirror(src.Mirrors[0].URL, "42")
			switch mode {
			case "duplicate":
				p.files = append(p.files, finishedMirror(f.Original, "43"))
			case "shared ID":
				p.files = append(p.files, finishedMirror(src.Mirrors[1].URL, "42"))
			case "wrong name":
				f.Name = "different.mkv"
			case "wrong size":
				f.Size = "1"
			case "unsafe link":
				f.URL = "https://other.example.test/42"
			case "unknown status":
				f.Status = json.RawMessage(`"unknown"`)
			case "unreadable list":
				p.listErr = context.DeadlineExceeded
			case "check failed":
				p.checkErr = context.DeadlineExceeded
			}
			p.files = append(p.files, f)
			a.Queue.Process(t.Context(), id)
			j := job(t, a, id)
			if j.Status != "Failed" || j.Archived || j.Server != nil || p.resolves.Load() != 0 || p.posts != 0 || reportFor(t, a, "").Totals != (transferTotals{Failed: 1}) {
				t.Fatal("unsafe choice", j.Status, j.Error)
			}
		})
	}
}

func TestCrossMirrorKeepsHost(t *testing.T) {
	for _, mode := range []string{"fallback off", "server off", "outside group", "different URL", "pending", "partial", "retry"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _, src, id := mirrorJob(t)
			q := a.Queue
			f := finishedMirror(src.Mirrors[0].URL, "42")
			switch mode {
			case "fallback off":
				q.hostFallback = false
			case "server off":
				q.serverDownloads = false
			case "outside group":
				f.Original = p.rows[0].URL
			case "different URL":
				f.Original += "?another=file"
			case "pending":
				f.Status = json.RawMessage(`"pending"`)
			case "partial":
				dir, err := q.Folder(id)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(filepath.Join(dir, testName+".part"), testData[:10], 0600); err != nil {
					t.Fatal(err)
				}
			case "retry":
				p.checkErr = context.DeadlineExceeded
				q.Process(t.Context(), id)
				p.checkErr = nil
				if err := q.Action(id, "retry", false); err != nil {
					t.Fatal(err)
				}
			}
			p.files = []serverFile{f}
			q.Process(t.Context(), id)
			j := job(t, a, id)
			if j.Status != "Completed" || j.SourceID != src.ID || j.Server != nil || p.resolves.Load() != 1 || p.posts != 0 {
				t.Fatal("changed the original host", j.Status, j.Error)
			}
			if (mode == "fallback off" || mode == "server off" || mode == "partial" || mode == "retry") && p.lists != 0 {
				t.Fatal("unexpected mirror lookup")
			}
		})
	}
}

func TestCrossMirrorPinSurvivesRestart(t *testing.T) {
	for _, mode := range []string{"unchanged", "replaced", "missing", "library changed"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, p, c, src, id := mirrorJob(t)
				q := a.Queue
				p.files = []serverFile{finishedMirror(src.Mirrors[0].URL, "42")}
				q.dailyBytes = src.Size - 1
				q.Process(t.Context(), id)
				j := job(t, a, id)
				if j.Status != "Failed" || !strings.Contains(j.Error, "limit") || j.PendingCopyID != "42" || j.Server != nil {
					t.Fatal("expected a byte cap hold", j.Status, j.Error)
				}
				reopenStore(t, a)
				q.dailyBytes = src.Size
				q.hostFallback = false
				switch mode {
				case "replaced":
					p.files[0].ID = "99"
				case "missing":
					p.files = nil
				case "library changed":
					c.exists.Store(true)
				}
				p.files = append(p.files, finishedMirror(src.URL, "43"))
				if err := q.Action(id, "retry", false); err != nil {
					t.Fatal(err)
				}
				q.Process(t.Context(), id)
				j = job(t, a, id)
				if (j.Status == "Completed") != (mode == "unchanged") || p.checks != 1 || p.posts != 0 || p.resolves.Load() != 0 {
					t.Fatal("changed a pinned copy", j.Status, j.Error)
				}
			})
		})
	}
}
