package adapter

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestApprovalServerConflict(t *testing.T) {
	for _, kind := range []string{"correction", "maze", "mazePack", "variant"} {
		for _, phase := range []string{"preview", "execution", "pause"} {
			t.Run(kind+"/"+phase, func(t *testing.T) {
				a, p, s := reviewFixture(t, kind)
				q := a.Queue
				account := &mirrorAccount{fakeProvider: p, server: true}
				q.provider, q.serverDownloads = account, true
				id := addReview(t, a, s)
				// In a pack the second episode alone has conflicting copies.
				volume := len(s.Parts) / 2
				var files []serverFile
				for i := range max(1, len(s.Parts)) {
					v := s.volume(i)
					row := finishedMirror(v.URL, fmt.Sprint(i+1))
					row.Name = v.Filename
					files = append(files, row)
				}
				duplicate := files[volume]
				duplicate.ID = "42"
				account.files = append(append([]serverFile{}, files...), duplicate)
				if phase == "preview" {
					if decision(a, id, "preview", 1) != 409 {
						t.Fatal("conflict should invalidate the preview")
					}
				} else {
					if decision(a, id, "approve", 1) != 200 {
						t.Fatal("approve")
					}
					if phase == "pause" {
						q.provider = pauseAfterListing{account, func() {
							if err := q.Action(id, "pause", false); err != nil {
								t.Fatal(err)
							}
						}}
					}
					q.Process(t.Context(), id)
					q.provider = account
				}
				reopenStore(t, a)
				r := pendingReviews(t, a, 1)[0]
				if r.CanApprove || r.Maximum != nil || decision(a, id, "approve", 1) != 409 || decision(a, id, "approve", r.Revision) != 409 || q.Action(id, "resume", false) == nil {
					t.Fatal("conflict left an approval usable", r)
				}
				account.files = nil
				if decision(a, id, "preview", r.Revision) == 200 {
					t.Fatal("empty listing cleared conflict")
				}
				account.server = false
				if decision(a, id, "preview", r.Revision) == 200 {
					t.Fatal("direct quote cleared conflict")
				}
				account.server = true
				account.files = append([]serverFile{}, files...)
				account.files[volume].Status = json.RawMessage(`"pending"`)
				if decision(a, id, "preview", r.Revision) == 200 {
					t.Fatal("pending copy cleared conflict")
				}
				account.files = files
				if decision(a, id, "preview", r.Revision) != 200 {
					t.Fatal("unique finished copy unavailable")
				}
				r = pendingReviews(t, a, 1)[0]
				if r.Maximum == nil || *r.Maximum != 0 || decision(a, id, "approve", r.Revision) != 200 {
					t.Fatal(r)
				}
				reopenStore(t, a)
				account.files = append([]serverFile{}, files...)
				account.files[volume].ID = "85"
				q.Process(t.Context(), id)
				if j := job(t, a, id); j.Status != "Failed" || account.posts != 0 || p.resolves.Load() != 0 {
					t.Fatal("replaced bound copy", j)
				}
				account.files = files
				r = pendingReviews(t, a, 1)[0]
				if decision(a, id, "approve", r.Revision) != 200 {
					t.Fatal("reapprove restored copy", r)
				}
				q.Process(t.Context(), id)
				if j := job(t, a, id); j.Status != "Completed" || account.posts != 0 || p.resolves.Load() != 0 {
					t.Fatal("expected free reuse", j)
				}
			})
		}
	}
}

func TestApprovalDuplicateGrab(t *testing.T) {
	for _, kind := range []string{"maze", "correction", "mazePack", "variant"} {
		t.Run(kind, func(t *testing.T) {
			a, p, s := reviewFixture(t, kind)
			account := &mirrorAccount{fakeProvider: p, server: true}
			a.Queue.provider, a.Queue.serverDownloads = account, true
			id := addReview(t, a, s)
			checks, lists := account.checks, account.lists
			reopenStore(t, a)
			account.checkErr = errFileUnavailable
			if addReview(t, a, s) != id || account.checks != checks || account.lists != lists || pendingReviews(t, a, 1)[0].Revision != 1 {
				t.Fatal("identical grab requested a new quote or changed the review")
			}
			if kind == "mazePack" {
				a.Queue.catalog.(*fakeCatalog).seasonIDs = []int{102, 101, 103}
			} else if kind == "maze" {
				s.URL += "?different"
				var err error
				s, err = a.Store.SaveSource(s)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				return
			}
			if _, err := a.Queue.Add(t.Context(), s.ID, false, "tv"); err != errGrabConflict {
				t.Fatal("changed grab reused an old approval", err)
			}
		})
	}
}

func TestApprovalConcurrentGrab(t *testing.T) {
	a, p, s := reviewFixture(t, "correction")
	entered, resume := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	a.Queue.provider = seasonProvider{p, func(file Source) (FileQuote, error) {
		if first.CompareAndSwap(false, true) {
			close(entered)
			<-resume
			file.Size++
		}
		return FileQuote{Charge: &file.Size, Hash: "fixture"}, nil
	}}
	type result struct {
		id  string
		err error
	}
	done := make(chan result, 1)
	go func() {
		id, err := a.Queue.Add(t.Context(), s.ID, false, "tv")
		done <- result{id, err}
	}()
	<-entered
	id, err := a.Queue.Add(t.Context(), s.ID, false, "tv")
	close(resume)
	other := <-done
	r := pendingReviews(t, a, 1)[0]
	if err != nil || other.err != nil || id != other.id || r.ID != id || *r.Maximum != s.Size || r.Revision != 1 {
		t.Fatal("stale quote replaced a concurrent grab", err, other, r)
	}
}

func TestApprovalCapacityPollConflict(t *testing.T) {
	f := setupMaze(t, true)
	q := f.Queue
	account := &mirrorAccount{fakeProvider: f.p, server: true}
	q.provider, q.serverDownloads = account, true
	busy := addReview(t, f.App, f.results(t, "1")[0])
	if decision(f.App, busy, "approve", 1) != 200 {
		t.Fatal("approve first job")
	}
	if err := f.Store.Mutate(busy, func(j *Job) error { j.Server = &ServerTransfer{ID: "10"}; return nil }); err != nil {
		t.Fatal(err)
	}
	s := f.results(t, "2")[0]
	id := addReview(t, f.App, s)
	if decision(f.App, id, "approve", 1) != 200 {
		t.Fatal("approve deferred job")
	}
	q.Process(t.Context(), id)
	if q.blocked[id] == nil {
		t.Fatal("expected to wait for capacity")
	}
	a, b := pendingMirror(s.URL, "11"), pendingMirror(s.URL, "12")
	a.Name, b.Name = s.Filename, s.Filename
	q.noticeFinished([]serverFile{a, b})
	reopenStore(t, f.App)
	r := pendingReviews(t, f.App, 1)[0]
	if r.ID != id || r.CanApprove || decision(f.App, id, "preview", r.Revision) == 200 || account.posts != 0 {
		t.Fatal("lost conflict during capacity wait", r)
	}
}

func TestApprovalMultipleCopyConflicts(t *testing.T) {
	a, p, s := reviewFixture(t, "variant")
	q := a.Queue
	id := addReview(t, a, s)
	if decision(a, id, "approve", 1) != 200 {
		t.Fatal("approve")
	}
	account := &mirrorAccount{fakeProvider: p, server: true}
	for i, part := range s.Parts[1:] {
		copy := finishedMirror(part.URL, fmt.Sprint(i+1))
		copy.Name = part.Filename
		duplicate := copy
		duplicate.ID = json.Number(fmt.Sprint(i + 11))
		account.files = append(account.files, copy, duplicate)
	}
	// The first episode is already paid when the shared listing changes.
	prior := q.client.Transport
	q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		q.provider, q.serverDownloads = account, true
		return prior.RoundTrip(req)
	})
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Volume != 1 || j.Status != "Failed" || p.resolves.Load() != 1 {
		t.Fatal(j)
	}
	reopenStore(t, a)
	r := pendingReviews(t, a, 1)[0]
	first, second := account.files[0], account.files[2]
	account.files = []serverFile{first}
	if decision(a, id, "preview", r.Revision) == 200 {
		t.Fatal("the third episode became billable when both copies disappeared")
	}
	account.files = []serverFile{first, second}
	if decision(a, id, "preview", r.Revision) != 200 {
		t.Fatal("could not restore both copies")
	}
	r = pendingReviews(t, a, 1)[0]
	if *r.Maximum != 0 || *r.Files[0].Maximum != s.Parts[0].Size || decision(a, id, "approve", r.Revision) != 200 {
		t.Fatal("lost prior ceiling or changed remaining price", r)
	}
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != 1 || account.posts != 0 {
		t.Fatal(j)
	}
}
