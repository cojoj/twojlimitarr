package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"
)

func approveRetry(t *testing.T, a *App, id string) {
	t.Helper()
	r := pendingReviews(t, a, 1)[0]
	if r.ID != id || r.Reason != reviewRetry || !r.CanPreview || a.Queue.Action(id, "resume", false) == nil || a.Queue.Action(id, "retry", false) == nil {
		t.Fatal("ordinary retry could repeat purchase", r)
	}
	if !r.CanApprove {
		if decision(a, id, "preview", r.Revision) != 200 {
			t.Fatal("preview", r)
		}
		r = pendingReviews(t, a, 1)[0]
	}
	if !r.CanApprove || decision(a, id, "approve", r.Revision) != 200 || decision(a, id, "approve", r.Revision) != 409 {
		t.Fatal("retry approval", r)
	}
}

func TestRetryAfterLostResponse(t *testing.T) {
	check := func(t *testing.T, a *App, p *fakeProvider, id string) {
		t.Helper()
		a.Config.DownloadKey = "client-key"
		q := a.Queue
		p.err = context.DeadlineExceeded
		q.Process(t.Context(), id)
		p.err = nil
		reopenStore(t, a)
		r := pendingReviews(t, a, 1)[0]
		if !r.ChargePossible || r.CanReject || r.RetryReason != "possible_repeat" || r.RetryPart != 1 ||
			!r.Files[0].PriorCharge || r.Maximum == nil || *r.Maximum != job(t, a, id).Size {
			t.Fatal(r)
		}
		for _, action := range []string{"retry", "queue&name=resume", "queue&name=approve&review_revision=1", "queue&name=delete&review_revision=1"} {
			w := reviewRequest(a, a.Config.DownloadKey, "POST", "/api?mode="+action+"&value="+id, "")
			if bytes.Contains(w.Body.Bytes(), []byte(`"status":true`)) {
				t.Fatal(action)
			}
		}
		if q.Process(t.Context(), id) || p.resolves.Load() != 1 {
			t.Fatal("repeated without approval")
		}
		approveRetry(t, a, id)
		q.Process(t.Context(), id)
		if j := job(t, a, id); j.Status != "Completed" || int(p.resolves.Load()) != 1+len(r.Files) {
			t.Fatal(j.Status, j.Error, p.resolves.Load())
		}
		pendingReviews(t, a, 0)
	}
	for i, file := range standaloneFiles {
		t.Run(file.directory, func(t *testing.T) {
			a, p := standalone(t)
			check(t, a, p, addProgressJob(t, a, p.rows[i], int64(len(testData)), file.directory, false))
		})
	}
	for _, app := range []string{"sonarr", "radarr"} {
		for _, mode := range []string{"missing", "upgrade"} {
			t.Run(app+"/"+mode, func(t *testing.T) {
				f := setupUpgrade(t, app == "sonarr")
				if mode == "missing" {
					f.mode.Store(mode)
				}
				id, err := f.Queue.Add(t.Context(), f.result(t).ID, false, "")
				if err != nil {
					t.Fatal(err)
				}
				check(t, f.App, f.p, id)
			})
		}
	}
	t.Run("verified title", func(t *testing.T) {
		f := setupEpisodeTitles(t)
		check(t, f.App, f.p, addJob(t, f.App))
	})
	for _, ep := range []string{"2", ""} {
		t.Run("TVmaze/episode"+ep, func(t *testing.T) {
			f := setupMaze(t, false)
			check(t, f.App, f.p, addReview(t, f.App, f.results(t, ep)[0]))
		})
	}
	t.Run("season", func(t *testing.T) {
		a, p, _ := seasonFixture(t)
		check(t, a, p, seasonJob(t, a))
	})
}

func TestRetryInterruptedArchivePart(t *testing.T) {
	z, seven := zipFixture(t, "file.mkv"), sevenFixture(true)
	n := len(testData) * 2 / 3
	split := func(b []byte) [][]byte { i := len(b) * 2 / 3; return [][]byte{b[:i], b[i:]} }
	for _, tc := range []struct {
		extensions []string
		parts      [][]byte
	}{
		{[]string{"zip"}, [][]byte{z}},
		{[]string{"7z"}, [][]byte{seven}},
		{[]string{"zip.001", "zip.002"}, split(z)},
		{[]string{"7z.001", "7z.002"}, split(seven)},
		{[]string{"part01.rar", "part02.rar"}, [][]byte{rarFixture(testData[:n], true), rarFixture(testData[n:], false)}},
		{[]string{"mkv.001", "mkv.002"}, split(testData)},
	} {
		t.Run(tc.extensions[0], func(t *testing.T) {
			var names []string
			for _, ext := range tc.extensions {
				names = append(names, "Fixture.2026."+ext)
			}
			a, p, id := archiveFixture(t, names, tc.parts)
			last := len(names) - 1
			q := a.Queue
			q.limits.Reserve = 50 * gib
			if last == 0 {
				p.err = context.DeadlineExceeded
			}
			q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
				i := job(t, a, id).Volume
				if i < last {
					p.err = context.DeadlineExceeded
				}
				return responseFor(tc.parts[i], 200, nil), nil
			})
			q.Process(t.Context(), id)
			p.err = nil
			reopenStore(t, a)
			r := pendingReviews(t, a, 1)[0]
			if r.CompletedParts != last || r.RetryPart != last+1 || !r.Files[last].PriorCharge || r.Maximum == nil || *r.Maximum != int64(len(tc.parts[last])) {
				t.Fatal(r)
			}
			approveRetry(t, a, id)
			q.Process(t.Context(), id)
			verifyArchive(t, a, id)
			page := historyFor(t, a, "?job_id="+id, len(names)+1)
			for i, item := range page.Attempts {
				part := min(last, len(names)-i)
				if item.Part != part+1 || item.Filename != names[part] || item.Reserved != int64(len(tc.parts[part])) || (item.Outcome == "uncertain") != (i == 1) {
					t.Fatal("wrong part history", item)
				}
			}
			historyFor(t, a, fmt.Sprintf("?job_id=%s&part=%d", id, last+1), 2)
			if int(p.resolves.Load()) != len(names)+1 {
				t.Fatal("wrong number of purchases")
			}
		})
	}
}

func TestRetryRegrabAfterDeletion(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("schema10=%v", legacy), func(t *testing.T) {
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
			next := addJob(t, a)
			if legacy {
				migrateRetryFixture(t, a)
			}
			q.Process(t.Context(), next)
			r := pendingReviews(t, a, 1)[0]
			if next == id || r.ID != next || r.CanReject || !r.Files[0].PriorCharge || decision(a, next, "reject", r.Revision) != 409 || p.resolves.Load() != 1 {
				t.Fatal("regrab lost purchase history", r)
			}
			approveRetry(t, a, next)
			q.Process(t.Context(), next)
			if job(t, a, next).Status != "Completed" || p.resolves.Load() != 2 {
				t.Fatal("approved regrab failed")
			}
			var count int
			if err := a.Store.db.QueryRow("SELECT count(*) FROM retry_files").Scan(&count); err != nil || count != 0 {
				t.Fatal("stale purchase records", count, err)
			}
		})
	}
}

type secondServerPart struct{ *mirrorAccount }

func (p secondServerPart) Check(_ context.Context, s Source) (FileQuote, error) {
	return FileQuote{Hash: "fixture", Charge: &s.Size, Server: s.URL == p.rows[1].URL}, nil
}

func TestRetryLostFreeVolume(t *testing.T) {
	b := zipFixture(t, "file.mkv")
	n := len(b) * 2 / 3
	a, p, id := archiveFixture(t, []string{"Fixture.2026.zip.001", "Fixture.2026.zip.002"}, [][]byte{b[:n], b[n:]})
	file := finishedMirror(p.rows[1].URL, "42")
	file.Name, file.Size = p.rows[1].Filename, json.Number(fmt.Sprint(p.rows[1].Size))
	account := &mirrorAccount{fakeProvider: p, files: []serverFile{file}, afterSelection: []serverFile{}}
	q := a.Queue
	q.provider, q.serverDownloads = secondServerPart{account}, true
	q.Process(t.Context(), id)
	reopenStore(t, a)
	r := pendingReviews(t, a, 1)[0]
	if r.CanApprove || r.RetryPart != 2 || r.RetryReason != "price_changed" || r.CompletedParts != 1 || account.posts != 0 || p.resolves.Load() != 1 {
		t.Fatal("free copy became paid", r)
	}
	if decision(a, id, "approve", r.Revision) != 409 || decision(a, id, "preview", r.Revision) != 200 {
		t.Fatal("expected fresh preview")
	}
	next := pendingReviews(t, a, 1)[0]
	if !next.CanApprove || next.Files[1].Previous == nil || *next.Files[1].Previous != 0 || next.Maximum == nil || *next.Maximum != p.rows[1].Size || account.posts != 0 || decision(a, id, "approve", r.Revision) != 409 {
		t.Fatal("changed price missing", next)
	}
}

func TestRetryHigherPriceAfterBudgetWait(t *testing.T) {
	a, p, _ := fixture(t)
	id := addJob(t, a)
	q := a.Queue
	now := q.now()
	q.now = func() time.Time { return now }
	q.limits.Daily = gib
	cost := int64(100)
	q.provider = seasonProvider{p, func(s Source) (FileQuote, error) { return FileQuote{Charge: &cost, Hash: "fixture"}, nil }}
	if _, err := a.Store.db.Exec("INSERT INTO transfer_attempts(job_id,day,bytes) VALUES(?,?,?)", "other-job", now.In(warsaw).Format(time.DateOnly), gib); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Paused" || j.RetryAt == 0 {
		t.Fatal(j.Status, j.Error)
	}
	reopenStore(t, a)
	now = now.Add(24 * time.Hour)
	cost++
	q.Process(t.Context(), id)
	r := pendingReviews(t, a, 1)[0]
	if r.CanApprove || r.RetryReason != "price_changed" || p.resolves.Load() != 0 {
		t.Fatal(r)
	}
	approveRetry(t, a, id)
	cost++
	q.Process(t.Context(), id)
	if p.resolves.Load() != 0 || pendingReviews(t, a, 1)[0].CanApprove {
		t.Fatal("spent above new ceiling")
	}
	approveRetry(t, a, id)
	q.Process(t.Context(), id)
	if p.resolves.Load() != 1 || job(t, a, id).Status != "Completed" {
		t.Fatal("failed at approved price")
	}
}

func TestRetryUnverifiedFullFile(t *testing.T) {
	for _, extra := range []bool{false, true} {
		t.Run(fmt.Sprintf("overrun=%v", extra), func(t *testing.T) {
			a, p, _ := fixture(t)
			id := addJob(t, a)
			q := a.Queue
			prior := q.client.Transport
			q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				r := responseFor(nil, 200, nil)
				r.ContentLength = -1
				end := io.Reader(brokenEnd{})
				if extra {
					end = bytes.NewReader([]byte("extra"))
				}
				r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(testData), end))
				return r, nil
			})
			q.Process(t.Context(), id)
			if j := job(t, a, id); j.VolumeVerified || j.Status != "Failed" || p.resolves.Load() != 1 {
				t.Fatal("bad EOF accepted", j.Status)
			}
			reopenStore(t, a)
			approveRetry(t, a, id)
			q.client.Transport = prior
			q.Process(t.Context(), id)
			if job(t, a, id).Status != "Completed" || p.resolves.Load() != 2 {
				t.Fatal("published incomplete file")
			}
		})
	}
}

type brokenEnd struct{}

func (brokenEnd) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestRetryMigration(t *testing.T) {
	for _, evidence := range []bool{false, true} {
		t.Run(fmt.Sprint(evidence), func(t *testing.T) {
			a, p, _ := fixture(t)
			id := addJob(t, a)
			// A later preflight can clear AttemptID even though an earlier
			// request was sent. Schema 10 retained its ledger entry.
			err := a.Store.Mutate(id, func(j *Job) error {
				j.Started = time.Now()
				j.Status = "Failed"
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if evidence {
				if _, err := a.Store.db.Exec("INSERT INTO transfer_attempts(job_id,day,bytes) VALUES(?,?,0)", id, "2026-01-01"); err != nil {
					t.Fatal(err)
				}
			}
			migrateRetryFixture(t, a)
			reopenStore(t, a)
			if evidence {
				r := pendingReviews(t, a, 1)[0]
				if r.CanApprove || r.RetryReason != "legacy_attempt" || !r.ChargePossible {
					t.Fatal(r)
				}
				approveRetry(t, a, id)
			} else if err := a.Queue.Action(id, "retry", false); err != nil {
				t.Fatal(err)
			}
			a.Queue.Process(t.Context(), id)
			if p.resolves.Load() != 1 || job(t, a, id).Status != "Completed" {
				t.Fatal("could not finish after upgrade")
			}
		})
	}
}

func TestRetryUnknownChargeAndReserve(t *testing.T) {
	a, p, _ := fixture(t)
	q := a.Queue
	id := addJob(t, a)
	q.provider = seasonProvider{p, func(s Source) (FileQuote, error) { return FileQuote{Hash: "fixture"}, nil }}
	p.err = context.DeadlineExceeded
	q.Process(t.Context(), id)
	p.err = nil
	reopenStore(t, a)
	r := pendingReviews(t, a, 1)[0]
	if r.CanApprove || r.Maximum != nil || r.PriorAttempt != "uncertain" || decision(a, id, "preview", r.Revision) == 200 || decision(a, id, "approve", r.Revision) != 409 {
		t.Fatal("unknown charge treated as free", r)
	}
	q.provider = p
	approveRetry(t, a, id)
	q.limits.Reserve = 100 * gib
	q.Process(t.Context(), id)
	if p.resolves.Load() != 1 || !reportFor(t, a, "").ReviewRequired || job(t, a, id).Status != "Failed" {
		t.Fatal("approval bypassed settlement")
	}
	reconcileFixture(t, a, p, "100")
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if p.resolves.Load() != 1 || job(t, a, id).Status != "Failed" {
		t.Fatal("approval bypassed reserve")
	}
	reopenStore(t, a)
	q.limits.Reserve = 50 * gib
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if p.resolves.Load() != 2 || job(t, a, id).Status != "Completed" {
		t.Fatal("unused approval did not survive a blocked reservation")
	}
}

func TestRetryApprovalCoversOneSubmission(t *testing.T) {
	a, p, _ := fixture(t)
	id := addJob(t, a)
	q := a.Queue
	q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		return responseFor(nil, http.StatusForbidden, nil), nil
	})
	q.Process(t.Context(), id)
	first := pendingReviews(t, a, 1)[0]
	if first.PriorAttempt != "accepted" {
		t.Fatal(first)
	}
	approveRetry(t, a, id)
	if err := q.Action(id, "pause", false); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
	pendingReviews(t, a, 0)
	if err := q.Action(id, "resume", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	next := pendingReviews(t, a, 1)[0]
	if next.Revision <= first.Revision || decision(a, id, "approve", first.Revision) != 409 || q.Process(t.Context(), id) || p.resolves.Load() != 2 {
		t.Fatal("one decision covered multiple submissions", next)
	}
}

func TestRetryFreeTransferBecomesPaid(t *testing.T) {
	a, p, _ := fixture(t)
	q := a.Queue
	id := addJob(t, a)
	q.provider = seasonProvider{p, func(s Source) (FileQuote, error) { return FileQuote{Charge: new(int64), Hash: "fixture"}, nil }}
	p.err = context.DeadlineExceeded
	q.Process(t.Context(), id)
	p.err = nil
	reopenStore(t, a)
	pendingReviews(t, a, 0)
	q.provider = p
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	r := pendingReviews(t, a, 1)[0]
	if r.CanApprove || r.RetryReason != "price_changed" || r.Files[0].Previous == nil || *r.Files[0].Previous != 0 || p.resolves.Load() != 1 {
		t.Fatal("zero ceiling lost", r)
	}
	approveRetry(t, a, id)
	q.Process(t.Context(), id)
	if p.resolves.Load() != 2 || job(t, a, id).Status != "Completed" {
		t.Fatal("failed at approved price")
	}
}
