package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func TestApprovalPackEpisodeIDs(t *testing.T) {
	for _, kind := range []string{"mazePack", "variant"} {
		for _, after := range []int{0, 1, 3} {
			t.Run(fmt.Sprintf("%s/after-%d", kind, after), func(t *testing.T) {
				var a *App
				var p *fakeProvider
				var s Source
				if kind == "mazePack" {
					f := setupMaze(t, true)
					f.public = strings.ReplaceAll(f.public, "2024-01-02", "2024-01-01")
					f.dates = strings.ReplaceAll(f.dates, "2024-01-02", "2024-01-01")
					a, p, s = f.App, f.p, f.results(t, "")[0]
				} else {
					a, p, s = reviewFixture(t, kind)
				}
				c := a.Queue.catalog.(*fakeCatalog)
				id := addReview(t, a, s)
				r := pendingReviews(t, a, 1)[0]
				if len(r.Files) != 3 {
					t.Fatal(r)
				}
				for i, file := range r.Files {
					if file.Episode != i+1 || file.EpisodeID != 101+i {
						t.Fatal(file)
					}
				}
				if decision(a, id, "approve", r.Revision) != 200 {
					t.Fatal("approve")
				}
				reopenStore(t, a)
				q := a.Queue
				swap := func() { c.seasonIDs = []int{102, 101, 103} }
				validate := q.validate
				if after == 0 {
					swap()
				} else {
					q.validate = func(ctx context.Context, path, name string) error {
						if int(p.resolves.Load()) == after {
							swap()
						}
						return validate(ctx, path, name)
					}
				}
				q.Process(t.Context(), id)
				if j := job(t, a, id); j.Status != "Failed" || j.Volume != after || int(p.resolves.Load()) != after {
					t.Fatal(j)
				}
				folder, _ := q.Folder(id)
				if _, err := os.Stat(folder); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("published changed season", err)
				}
				r = pendingReviews(t, a, 1)[0]
				if r.Files[0].EpisodeID != 101 || decision(a, id, "preview", r.Revision) != 409 {
					t.Fatal("preview silently rebound the season", r)
				}
				c.seasonIDs = nil
				q.validate = validate
				reopenStore(t, a)
				if decision(a, id, "approve", r.Revision) != 200 {
					t.Fatal("reapprove")
				}
				q.Process(t.Context(), id)
				if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != 3 {
					t.Fatal(j)
				}
			})
		}
	}
}

func TestApprovalMazePackInvalidEpisodeIDs(t *testing.T) {
	f := setupMaze(t, true)
	s := f.results(t, "")[0]
	for _, ids := range [][]int{{0, 102, 103}, {101, 101, 103}, {101, 102, -1}} {
		f.c.seasonIDs = ids
		if _, err := f.Queue.Add(t.Context(), s.ID, false, "tv"); err == nil {
			t.Fatal("accepted invalid mapping", ids)
		}
	}
	pendingReviews(t, f.App, 0)
}

func TestApprovalUnverifiedSingle(t *testing.T) {
	for _, kind := range []string{"correction", "maze"} {
		for _, cause := range []string{"oversized", "broken EOF", "legacy"} {
			t.Run(kind+"/"+cause, func(t *testing.T) {
				a, p, s := reviewFixture(t, kind)
				id := addReview(t, a, s)
				q := a.Queue
				q.validate = nil
				original := q.client.Transport
				folder, _ := q.Folder(id)
				part := filepath.Join(folder, s.Filename+".part")
				prefix := bytes.Repeat([]byte{77}, len(testData))
				if cause == "legacy" {
					if err := os.MkdirAll(folder, 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(part, prefix, 0600); err != nil {
						t.Fatal(err)
					}
				} else {
					if decision(a, id, "approve", 1) != 200 {
						t.Fatal("approve")
					}
					q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
						resp := responseFor(nil, 200, nil)
						resp.ContentLength = -1
						var tail io.Reader = bytes.NewReader([]byte{55})
						if cause == "broken EOF" {
							tail = iotest.ErrReader(io.ErrUnexpectedEOF)
						}
						resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(prefix), tail))
						return resp, nil
					})
					q.Process(t.Context(), id)
					if j := job(t, a, id); j.Status != "Failed" || j.VolumeVerified || p.resolves.Load() != 1 {
						t.Fatal(j)
					}
					if cause == "oversized" {
						if info, err := os.Stat(part); err != nil || info.Size() != 0 {
							t.Fatal("kept rejected prefix", info, err)
						}
					}
				}
				q.client.Transport = original
				reopenStore(t, a)
				r := pendingReviews(t, a, 1)[0]
				if r.Maximum == nil || *r.Maximum != s.Size || decision(a, id, "approve", r.Revision) != 200 {
					t.Fatal(r)
				}
				q.Process(t.Context(), id)
				data, err := os.ReadFile(filepath.Join(folder, s.releaseName()))
				want := 2
				if cause == "legacy" {
					want = 1
				}
				if err != nil || !bytes.Equal(data, testData) || job(t, a, id).Status != "Completed" || int(p.resolves.Load()) != want {
					t.Fatal("unverified file reused", err, job(t, a, id))
				}
			})
		}
	}
}

func TestApprovalSinglePublication(t *testing.T) {
	for _, fault := range []string{"id", "imported", "series"} {
		t.Run(fault, func(t *testing.T) {
			f := setupCorrections(t)
			s := source(t, f.App)
			id := addReview(t, f.App, s)
			q := f.Queue
			original := q.client.Transport
			q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				f.parseFault = fault
				return original.RoundTrip(req)
			})
			folder, _ := q.Folder(id)
			target := filepath.Join(folder, s.releaseName())
			part := filepath.Join(folder, s.Filename+".part")
			for _, phase := range []string{"transfer", "synced", "renamed", "restored"} {
				reopenStore(t, f.App)
				r := pendingReviews(t, f.App, 1)[0]
				if phase != "transfer" && (r.Maximum == nil || *r.Maximum != 0) {
					t.Fatal(r)
				}
				if phase == "renamed" {
					if err := os.Rename(part, target); err != nil {
						t.Fatal(err)
					}
				}
				if decision(f.App, id, "approve", r.Revision) != 200 {
					t.Fatal("approve", phase)
				}
				q.Process(t.Context(), id)
				j := job(t, f.App, id)
				history := reviewRequest(f.App, f.Config.APIKey, "GET", "/api?mode=history", "")
				if history.Code != 200 || f.p.resolves.Load() != 1 {
					t.Fatal(phase, history.Code, j)
				}
				if phase == "restored" {
					if j.Status != "Completed" || !strings.Contains(history.Body.String(), id) {
						t.Fatal(j, history.Body.String())
					}
					return
				}
				if j.Status != "Failed" || !j.VolumeVerified || strings.Contains(history.Body.String(), id) {
					t.Fatal(phase, j, history.Body.String())
				}
				if _, err := os.Stat(target); phase != "renamed" && !errors.Is(err, os.ErrNotExist) {
					t.Fatal("published invalid mapping", err)
				}
				f.parseFault = ""
				q.client.Transport = original
				q.validate = func(context.Context, string, string) error {
					if phase != "renamed" {
						f.parseFault = fault
					}
					return nil
				}
			}
		})
	}
}

func approvalMirrors(t *testing.T, kind string) (*App, *mirrorAccount, Source, serverFile, serverFile) {
	t.Helper()
	a, p, s := reviewFixture(t, kind)
	s.Mirrors = []mirror{{URL: "https://another.test/other", Host: "another"}}
	s, err := a.Store.SaveSource(s)
	if err != nil {
		t.Fatal(err)
	}
	primary, alt := finishedMirror(s.URL, "12"), finishedMirror(s.Mirrors[0].URL, "13")
	primary.Name, alt.Name = s.Filename, s.Filename
	account := &mirrorAccount{fakeProvider: p}
	a.Queue.provider, a.Queue.hostFallback, a.Queue.serverDownloads = account, true, true
	return a, account, s, primary, alt
}

func TestApprovalMirrorSelection(t *testing.T) {
	for _, state := range []string{"failed primary", "failed alternate", "both failed", "ambiguous"} {
		t.Run(state, func(t *testing.T) {
			a, p, s, primary, alt := approvalMirrors(t, "correction")
			failed := json.RawMessage(`"error_download"`)
			if state != "failed alternate" {
				primary.Status = failed
			}
			if state == "failed alternate" || state == "both failed" {
				alt.Status = failed
			}
			p.files = []serverFile{alt, primary}
			if state == "ambiguous" {
				other := primary
				other.ID = "14"
				p.files = append(p.files, other)
			}
			id, err := a.Queue.Add(t.Context(), s.ID, false, "tv")
			if state == "both failed" || state == "ambiguous" {
				if err == nil || p.resolves.Load() != 0 || p.posts != 0 {
					t.Fatal("unsafe selection", id)
				}
				pendingReviews(t, a, 0)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			r := pendingReviews(t, a, 1)[0]
			if r.Maximum == nil || *r.Maximum != 0 || decision(a, id, "approve", r.Revision) != 200 {
				t.Fatal(r)
			}
			reopenStore(t, a)
			a.Queue.Process(t.Context(), id)
			if j := job(t, a, id); j.Status != "Completed" || p.posts != 0 || p.resolves.Load() != 0 {
				t.Fatal(j)
			}
		})
	}
}

func TestApprovalPendingMirror(t *testing.T) {
	for _, seen := range []string{"grab", "preview"} {
		for _, change := range []string{"missing", "replaced", "finished", "quote failure"} {
			t.Run(seen+"/"+change, func(t *testing.T) {
				a, p, s, _, alt := approvalMirrors(t, "correction")
				pending := alt
				pending.Status = json.RawMessage(`"pending"`)
				if seen == "grab" {
					p.files = []serverFile{pending}
				}
				id := addReview(t, a, s)
				if seen == "preview" {
					p.files = []serverFile{pending}
					if decision(a, id, "preview", 1) != 200 {
						t.Fatal("preview")
					}
				}
				r := pendingReviews(t, a, 1)[0]
				if r.Maximum == nil || *r.Maximum != s.Size || decision(a, id, "approve", r.Revision) != 200 {
					t.Fatal(r)
				}
				reopenStore(t, a)
				switch change {
				case "missing":
					p.files = nil
				case "replaced":
					p.files[0].ID = "207"
				case "finished":
					p.files = []serverFile{alt}
				case "quote failure":
					p.checkErr = errors.New("temporary error")
					a.Queue.Process(t.Context(), id)
					p.checkErr = nil
					p.files = nil
					r = pendingReviews(t, a, 1)[0]
					if decision(a, id, "approve", r.Revision) != 200 {
						t.Fatal(r)
					}
				}
				a.Queue.Process(t.Context(), id)
				if change != "finished" {
					if j := job(t, a, id); j.Status != "Failed" || p.posts != 0 || p.resolves.Load() != 0 {
						t.Fatal(j)
					}
					r = pendingReviews(t, a, 1)[0]
					if decision(a, id, "preview", r.Revision) == 200 {
						t.Fatal("forgot original copy")
					}
					p.files = []serverFile{alt}
					if decision(a, id, "approve", r.Revision) != 200 {
						t.Fatal("approve restored copy")
					}
					a.Queue.Process(t.Context(), id)
				}
				if j := job(t, a, id); j.Status != "Completed" || p.posts != 0 || p.resolves.Load() != 0 {
					t.Fatal(j)
				}
			})
		}
	}
}

func TestApprovalAmbiguousPreview(t *testing.T) {
	a, p, s, _, alt := approvalMirrors(t, "correction")
	id := addReview(t, a, s)
	other := alt
	other.ID = "14"
	p.files = []serverFile{alt, other}
	if decision(a, id, "preview", 1) != 409 || decision(a, id, "approve", 1) != 409 {
		t.Fatal("ambiguous preview left the old decision usable")
	}
	reopenStore(t, a)
	r := pendingReviews(t, a, 1)[0]
	p.files = nil
	if r.CanApprove || r.Maximum != nil || decision(a, id, "preview", r.Revision) == 200 {
		t.Fatal("lost ambiguity on restart", r)
	}
	p.files = []serverFile{alt}
	if decision(a, id, "preview", r.Revision) != 200 {
		t.Fatal("preview of verified copy")
	}
	r = pendingReviews(t, a, 1)[0]
	if r.Maximum == nil || *r.Maximum != 0 || decision(a, id, "approve", r.Revision) != 200 {
		t.Fatal(r)
	}
	a.Queue.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Completed" || p.posts != 0 || p.resolves.Load() != 0 {
		t.Fatal(j)
	}
}

func TestApprovalUpgradeRecovery(t *testing.T) {
	for _, kind := range []string{"maze", "mazePack", "correction"} {
		for _, phase := range []string{"held", "uncertain", "accepted", "shutdown"} {
			t.Run(kind+"/"+phase, func(t *testing.T) {
				a, p, s := reviewFixture(t, kind)
				id := addReview(t, a, s)
				db := a.Store.db
				if phase != "held" {
					attempt, err := reserveTransfer(db, id, s.volume(0).Size, 0, a.Queue.now())
					if err != nil {
						t.Fatal(err)
					}
					if phase == "accepted" {
						if _, err = db.Exec("UPDATE transfer_attempts SET accepted=1 WHERE id=?", attempt); err != nil {
							t.Fatal(err)
						}
					}
					if err := a.Store.Mutate(id, func(j *Job) error {
						j.Status, j.TitleReview, j.AttemptID = "Downloading", false, attempt
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					if phase == "shutdown" {
						if err := a.Store.Mutate(id, func(j *Job) error { return a.Store.recoverDownload(j, true) }); err != nil {
							t.Fatal(err)
						}
					}
				}
				if _, err := db.Exec(`UPDATE jobs SET data=json_remove(CAST(data AS TEXT),'$.ReviewRevision','$.ReviewKind','$.ReviewEpisodes','$.SeasonCosts');
     PRAGMA user_version=9`); err != nil {
					t.Fatal(err)
				}
				hooks := NewWebhooks(Config{WebhookURL: "https://hooks.test/events"})
				for startup := range 2 {
					reopenStore(t, a)
					if err := a.Store.NotifyRecovered(hooks); err != nil {
						t.Fatal(err)
					}
					var failures int
					if err := a.Store.db.QueryRow("SELECT COALESCE(SUM(failed),0) FROM transfer_stats").Scan(&failures); err != nil {
						t.Fatal(err)
					}
					r := pendingReviews(t, a, 1)[0]
					if r.CanApprove || a.Queue.Process(t.Context(), id) || p.resolves.Load() != 0 {
						t.Fatal("legacy approval reused", r)
					}
					if phase == "held" {
						if failures != 0 || len(hooks.events) != 0 {
							t.Fatal("ordinary review generated a failure")
						}
						continue
					}
					j := job(t, a, id)
					message := "uncertain"
					if phase == "accepted" {
						message = "after acceptance"
					}
					if failures != 1 || j.Status != "Failed" || !strings.Contains(j.Error, message) || !r.ChargePossible {
						t.Fatal(failures, j)
					}
					if startup == 0 {
						events := map[string]int{}
						for len(hooks.events) > 0 {
							e := <-hooks.events
							if e.JobID != id {
								t.Fatal(e)
							}
							events[e.Event]++
						}
						if len(events) != 2 || events["approval.required"] != 1 || events["download.failed"] != 1 {
							t.Fatal(events)
						}
					} else if len(hooks.events) != 0 {
						t.Fatal("replayed alerts")
					}
				}
			})
		}
	}
}

func TestApprovalLateAliasConflict(t *testing.T) {
	a, p, s := reviewFixture(t, "correction")
	q := a.Queue
	id := addReview(t, a, s)
	if decision(a, id, "approve", 1) != 200 {
		t.Fatal("approve")
	}
	prior := q.client.Transport
	q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if _, err := a.Store.recordMazeTitles(t.Context(), 200, 1, []mazeTitle{{Name: "Superstore"}}); err != nil {
			t.Fatal(err)
		}
		return prior.RoundTrip(req)
	})
	q.Process(t.Context(), id)
	folder, _ := q.Folder(id)
	if _, err := os.Stat(filepath.Join(folder, s.releaseName())); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published conflicting alias", err)
	}
	history := reviewRequest(a, a.Config.APIKey, "GET", "/api?mode=history", "")
	if j := job(t, a, id); j.Status != "Failed" || !j.VolumeVerified || history.Code != 200 || strings.Contains(history.Body.String(), id) {
		t.Fatal(j, history.Body.String())
	}
	reopenStore(t, a)
	r := pendingReviews(t, a, 1)[0]
	if *r.Maximum != 0 || decision(a, id, "preview", r.Revision) != 409 {
		t.Fatal(r)
	}
	if _, err := a.Store.db.Exec("DELETE FROM tvmaze_titles WHERE tvdb=200"); err != nil {
		t.Fatal(err)
	}
	if decision(a, id, "approve", r.Revision) != 200 {
		t.Fatal("reapprove")
	}
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != 1 {
		t.Fatal(j)
	}
}

type approvalEpisodeCatalog struct {
	Catalog
	id int
}

func (c *approvalEpisodeCatalog) EligibleEpisode(context.Context, Source, Series) (int, bool, error) {
	return c.id, true, nil
}

func TestApprovalMazeSingleEpisodeID(t *testing.T) {
	a, p, s := reviewFixture(t, "maze")
	q := a.Queue
	c := &approvalEpisodeCatalog{Catalog: q.catalog}
	q.catalog = c
	for _, invalid := range []int{0, -1} {
		c.id = invalid
		if _, err := q.Add(t.Context(), s.ID, false, "tv"); err == nil {
			t.Fatal("grab without positive episode ID")
		}
	}
	c.id = 102
	id := addReview(t, a, s)
	r := pendingReviews(t, a, 1)[0]
	if r.Files[0].EpisodeID != 102 {
		t.Fatal(r)
	}
	// Simulate an older job pointing to the signed search result, before
	// the adapter learned the Sonarr ID. Even a saved price cannot approve it.
	if s.SonarrEpisodeID != 0 {
		t.Fatal("expected a search ticket without an ID")
	}
	if err := a.Store.Mutate(id, func(j *Job) error { j.SourceID = s.ID; return nil }); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
	r = pendingReviews(t, a, 1)[0]
	c.id = 0
	if r.CanApprove || r.Maximum != nil || decision(a, id, "approve", r.Revision) != 409 || decision(a, id, "preview", r.Revision) != 409 {
		t.Fatal(r)
	}
	c.id = 102
	if decision(a, id, "preview", r.Revision) != 200 || decision(a, id, "approve", r.Revision) != 409 {
		t.Fatal("legacy preview did not replace the review")
	}
	reopenStore(t, a)
	r = pendingReviews(t, a, 1)[0]
	if !r.CanApprove || r.Files[0].EpisodeID != 102 || decision(a, id, "approve", r.Revision) != 200 {
		t.Fatal(r)
	}
	c.id = 103
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Failed" || p.resolves.Load() != 0 {
		t.Fatal("rebinding after review", j)
	}
	c.id = 102
	r = pendingReviews(t, a, 1)[0]
	if decision(a, id, "approve", r.Revision) != 200 {
		t.Fatal("approve restored episode")
	}
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != 1 {
		t.Fatal(j)
	}
}
