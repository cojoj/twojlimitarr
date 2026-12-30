package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func pendingMirror(raw, id string) serverFile {
	f := finishedMirror(raw, id)
	f.Status = json.RawMessage(`"pending"`)
	return f
}

func TestCrossMirrorAmbiguousThenEmpty(t *testing.T) {
	a, p, _, src, id := mirrorJob(t)
	q := a.Queue
	raw := src.Mirrors[0].URL
	p.files = []serverFile{pendingMirror(raw, "42"), pendingMirror(raw, "43")}
	q.Process(t.Context(), id)
	reopenStore(t, a)
	p.files = nil
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Failed" || j.Archived || j.AttemptID != 0 || p.posts != 0 || p.resolves.Load() != 0 {
		t.Fatal("empty list erased ambiguous copies", j.Status, j.Error)
	}
	p.files = []serverFile{finishedMirror(raw, "42")}
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Completed" || j.Server == nil || j.Server.ID != "42" || p.posts != 0 || p.resolves.Load() != 0 {
		t.Fatal("corrected listing did not permit reuse", j.Status, j.Error)
	}
}

type pauseAfterListing struct {
	*mirrorAccount
	pause func()
}

func (p pauseAfterListing) serverFiles(ctx context.Context) ([]serverFile, error) {
	rows, err := p.mirrorAccount.serverFiles(ctx)
	p.pause()
	return rows, err
}

func TestCrossMirrorPauseAfterListing(t *testing.T) {
	a, p, _, src, id := mirrorJob(t)
	q := a.Queue
	p.offline = src.URL
	p.files = []serverFile{pendingMirror(src.Mirrors[0].URL, "42")}
	q.provider = pauseAfterListing{p, func() {
		if err := q.Action(id, "pause", false); err != nil {
			t.Fatal(err)
		}
	}}
	q.Process(t.Context(), id)
	reopenStore(t, a)
	q.provider = p
	p.files = nil
	if err := q.Action(id, "resume", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Failed" || j.Archived || j.AttemptID != 0 || p.posts != 0 || p.resolves.Load() != 0 {
		t.Fatal("pause lost pending identity", j.Status, j.Error)
	}
}

func TestCrossMirrorFinishedBeforePin(t *testing.T) {
	for _, mode := range []string{"shutdown", "pause", "moved", "replaced", "pending again", "unsafe peer", "unknown peer", "finished on refresh", "unchanged"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _, src, id := mirrorJob(t)
			q := a.Queue
			ready := finishedMirror(src.Mirrors[0].URL, "42")
			ready.URL += "?temporary=fixture"
			p.files = []serverFile{ready}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wantStatus, action := "Queued", ""
			switch mode {
			case "unsafe peer", "unknown peer", "finished on refresh":
				peer := finishedMirror(src.Mirrors[1].URL, "43")
				if mode == "unsafe peer" {
					peer.URL = "https://other.example.test/43"
				} else {
					peer.Status = json.RawMessage(`"unknown"`)
				}
				p.files = append(p.files, peer)
				if mode == "finished on refresh" {
					// The same ID becomes ready without changing the number of copies.
					p.offline, p.afterSelection = src.URL, p.files
					p.files = []serverFile{pendingMirror(ready.Original, "42")}
				}
				wantStatus, action = "Failed", "retry"
			case "pause":
				q.provider = pauseAfterListing{p, func() {
					if err := q.Action(id, "pause", false); err != nil {
						t.Fatal(err)
					}
				}}
				wantStatus, action = "Paused", "resume"
			default:
				q.provider = pauseAfterListing{p, cancel}
			}
			q.Process(ctx, id)
			reopenStore(t, a)
			j := job(t, a, id)
			if j.Status != wantStatus || j.Server != nil || j.AttemptID != 0 || j.SourceID != src.ID {
				t.Fatal("expected interrupted selection", j.Status, j.Error)
			}
			var data string
			if err := a.Store.db.QueryRow("SELECT data FROM jobs WHERE id=?", id).Scan(&data); err != nil || strings.Contains(data, "temporary=fixture") {
				t.Fatal("could not verify that temporary links stayed out of the database", err)
			}
			q.provider, p.files, p.afterSelection = p, nil, nil
			switch mode {
			case "moved":
				p.files = []serverFile{finishedMirror(src.Mirrors[1].URL, "42")}
			case "replaced":
				p.files = []serverFile{finishedMirror(ready.Original, "99")}
			case "pending again", "finished on refresh":
				p.files = []serverFile{pendingMirror(ready.Original, "42")}
			case "unchanged":
				p.files = []serverFile{finishedMirror(ready.Original, "42")}
			}
			if action != "" {
				if err := q.Action(id, action, false); err != nil {
					t.Fatal(err)
				}
			}
			q.Process(t.Context(), id)
			j = job(t, a, id)
			var attempts int
			if err := a.Store.db.QueryRow("SELECT count(*) FROM transfer_attempts WHERE job_id=?", id).Scan(&attempts); err != nil {
				t.Fatal(err)
			}
			if p.posts != 0 || p.resolves.Load() != 0 || attempts != 0 {
				t.Fatal("lost finished copy triggered a purchase", j.Status, j.Error)
			}
			if mode == "unchanged" {
				if j.Status != "Completed" || j.Server == nil || j.Server.ID != "42" || reportFor(t, a, "").Totals.Reused != 1 {
					t.Fatal("unchanged copy not reused", j.Status, j.Error)
				}
			} else if j.Status != "Failed" || j.Server != nil || j.Archived || reportFor(t, a, "").Totals.Reused != 0 {
				t.Fatal("expected review before transfer", j.Status, j.Error)
			}
		})
	}
}

func TestCrossMirrorMixedListingRetry(t *testing.T) {
	for _, mode := range []string{"failed", "duplicate", "unsafe", "refresh failed", "refresh unknown", "earlier unsafe"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _, src, id := mirrorJob(t)
			q := a.Queue
			p.server, p.offline = true, src.URL
			pending := pendingMirror(src.Mirrors[0].URL, "42")
			peer := finishedMirror(src.Mirrors[1].URL, "43")
			switch mode {
			case "failed", "refresh failed":
				peer.Status = json.RawMessage(`"error_download"`)
			case "refresh unknown":
				peer.Status = json.RawMessage(`"unknown"`)
			case "unsafe", "earlier unsafe":
				peer.URL = "https://other.example.test/43"
				if mode == "earlier unsafe" {
					peer.Original, pending.Original = pending.Original, peer.Original
				}
			}
			rows := []serverFile{pending, peer}
			if mode == "duplicate" {
				rows = append(rows, finishedMirror(peer.Original, "44"))
			}
			if mode == "refresh failed" || mode == "refresh unknown" {
				p.afterSelection = rows
			} else {
				p.files = rows
			}
			q.Process(t.Context(), id)
			if j := job(t, a, id); j.Status != "Failed" || j.Archived || j.Server != nil {
				t.Fatal("expected review", j.Status, j.Error)
			}
			for _, copyID := range []string{"", "99", "42"} {
				reopenStore(t, a)
				p.files, p.afterSelection = nil, nil
				if copyID != "" {
					p.files = []serverFile{finishedMirror(pending.Original, copyID)}
				}
				if err := q.Action(id, "retry", false); err != nil {
					t.Fatal(err)
				}
				q.Process(t.Context(), id)
				j := job(t, a, id)
				if p.posts != 0 || p.resolves.Load() != 0 || j.AttemptID != 0 {
					t.Fatal("new purchase after listing error", copyID, j.Error)
				}
				if copyID == "42" {
					if j.Status != "Completed" || j.Server == nil || j.Server.ID != "42" || reportFor(t, a, "").Totals.Reused != 1 {
						t.Fatal("original copy not reused", j.Status, j.Error)
					}
				} else if j.Status != "Failed" || j.Server != nil || j.Archived {
					t.Fatal("lost original copy", copyID, j.Status)
				}
			}
		})
	}
}

func TestCrossMirrorIdentityBeforeRanking(t *testing.T) {
	for _, mode := range []string{"moves up", "moves down", "missing", "replaced", "intact"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _, src, id := mirrorJob(t)
			p.server, p.offline = true, src.URL
			second, third := src.Mirrors[0].URL, src.Mirrors[1].URL
			pending := pendingMirror(third, "43")
			preferred := finishedMirror(second, "42")
			p.files = []serverFile{pending}
			switch mode {
			case "moves up":
				p.afterSelection = []serverFile{finishedMirror(second, "43")}
			case "moves down":
				p.files = []serverFile{pendingMirror(second, "43")}
				p.afterSelection = []serverFile{finishedMirror(third, "43")}
			case "missing":
				p.afterSelection = []serverFile{preferred}
			case "replaced":
				p.afterSelection = []serverFile{preferred, finishedMirror(third, "99")}
			case "intact":
				p.afterSelection = []serverFile{preferred, pending}
			}
			a.Queue.Process(t.Context(), id)
			j := job(t, a, id)
			if p.posts != 0 || p.resolves.Load() != 0 || j.AttemptID != 0 {
				t.Fatal("unexpected purchase")
			}
			if mode == "intact" {
				if j.Status != "Completed" || j.Server == nil || j.Server.ID != "42" {
					t.Fatal("higher ranked copy lost", j.Status, j.Error)
				}
			} else if j.Status != "Failed" || j.Server != nil || j.SourceID != src.ID || j.Archived {
				t.Fatal("accepted conflicting identity", j.Status, j.Server)
			}
		})
	}
}

func TestCrossMirrorRefreshBeforeRecovery(t *testing.T) {
	for _, mode := range []string{"ready", "pending", "ambiguous", "failed", "timeout", "empty"} {
		t.Run(mode, func(t *testing.T) {
			a, p, _, src := mirrorFixture(t)
			q := a.Queue
			q.failureRecovery = true
			id, err := q.Add(t.Context(), src.ID, false, "tv")
			if err != nil {
				t.Fatal(err)
			}
			p.checkErr = errFileUnavailable
			last := src.Mirrors[1].URL
			p.afterSelection = []serverFile{finishedMirror(last, "42")}
			switch mode {
			case "pending":
				p.afterSelection[0] = pendingMirror(last, "42")
			case "ambiguous":
				p.afterSelection = append(p.afterSelection, finishedMirror(last, "43"))
			case "failed":
				p.afterSelection[0].Status = json.RawMessage(`"error_download"`)
			case "timeout":
				p.afterSelection, p.refreshErr = nil, context.DeadlineExceeded
			case "empty":
				p.afterSelection = []serverFile{}
			}
			q.Process(t.Context(), id)
			reopenStore(t, a)
			j := job(t, a, id)
			history := recoverySlots(t, a, "history", "tv")
			same, grabErr := q.Add(t.Context(), src.ID, false, "tv")
			alt := src
			alt.URL, alt.Mirrors = "https://new.example.test/other", nil
			alt, err = a.Store.SaveSource(alt)
			if err != nil {
				t.Fatal(err)
			}
			replacement, replaceErr := q.Add(t.Context(), alt.ID, false, "tv")
			if p.checks != 3 || p.posts != 0 || p.resolves.Load() != 0 || j.AttemptID != 0 {
				t.Fatal("unexpected provider activity", p.checks, p.posts, p.resolves.Load())
			}
			if mode == "empty" {
				if !j.reportedFailure() || len(history) != 1 || history[0]["status"] != "Failed" || !errors.Is(grabErr, errRecentlyUnavailable) || replaceErr != nil || replacement == id {
					t.Fatal("legitimate recovery blocked", j.Status, grabErr, replaceErr)
				}
			} else {
				if j.Archived || same != id || grabErr != nil || !errors.Is(replaceErr, errGrabConflict) {
					t.Fatal("released title or applied cooldown", j.Status, grabErr, replaceErr)
				}
				if mode == "ready" {
					if j.Status != "Completed" || j.Server == nil || j.Server.ID != "42" || len(history) != 1 || history[0]["status"] != "Completed" {
						t.Fatal("missed finished copy", j.Status, j.Error)
					}
				} else if j.Status != "Failed" || len(history) != 0 || len(recoverySlots(t, a, "queue", "tv")) != 1 {
					t.Fatal("expected review hold", j.Status, j.Error)
				}
			}
			wantLists := 2
			if mode == "ready" {
				wantLists++
			}
			if p.lists != wantLists {
				t.Fatal("unexpected listing count", p.lists)
			}
		})
	}
}
