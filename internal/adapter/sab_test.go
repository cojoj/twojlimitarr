package adapter

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"testing"
	"time"
)

// Seed history directly so the benchmark only measures a page request.
func seedHistory(t testing.TB, a *App, count int) {
	t.Helper()
	tx, err := a.Store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range count {
		j := Job{
			ID:         fmt.Sprintf("SABnzbd_nzo_%032x", i),
			SourceID:   fmt.Sprintf("%064x", i),
			EpisodeKey: fmt.Sprintf("1:1:%d", i),
			Name:       fmt.Sprintf("Example.S01E%02d", i),
			Category:   "tv", Status: "Completed", Size: 1024,
			Finished: time.Unix(int64(i), 0),
		}
		if i%2 == 1 {
			j.Category = "movies"
		}
		data, err := json.Marshal(j)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec("INSERT INTO jobs(id,episode_key,status,archived,data) VALUES(?,?,?,0,?)", j.ID, j.EpisodeKey, j.Status, data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryPagesAfterCategoryFilter(t *testing.T) {
	a, _, _ := fixture(t)
	seedHistory(t, a, 6)
	for _, tc := range []struct {
		query string
		total int
		want  []int
	}{
		{"cat=tv&start=1&limit=1", 3, []int{2}},
		{"category=movies&start=1&limit=0", 3, []int{3, 1}},
		{"cat=tv,movies&limit=2", 6, []int{5, 4}},
		{"cat=*&start=99", 6, nil},
		{"cat=audio", 0, nil},
	} {
		t.Run(tc.query, func(t *testing.T) {
			w := securityRequest(a, "/api?mode=history&"+tc.query, a.Config.APIKey, "")
			var body struct {
				History struct {
					Total int `json:"noofslots"`
					Slots []struct {
						ID       string `json:"nzo_id"`
						Storage  string
						Category string
					}
				}
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			h := body.History
			if h.Total != tc.total || h.Slots == nil || len(h.Slots) != len(tc.want) {
				t.Fatal(w.Body.String())
			}
			for i, slot := range h.Slots {
				id := fmt.Sprintf("SABnzbd_nzo_%032x", tc.want[i])
				if slot.ID != id || slot.Storage != filepath.Join(a.Queue.directory, slot.Category, id) {
					t.Fatalf("unexpected slot %+v", slot)
				}
			}
		})
	}
}

func TestQueueHistoryAndPendingImports(t *testing.T) {
	a, _, _ := fixture(t)
	seedHistory(t, a, 4)
	jobs, err := a.Store.Jobs()
	if err != nil {
		t.Fatal(err)
	}
	jobs[0].Status = "Queued"
	jobs[1].Status = "Failed"
	jobs[3].Archived = true
	for i, j := range jobs {
		j.EpisodeKey = fmt.Sprintf("movie:%d", i+1)
		if err := writeJob(a.Store.db, j); err != nil {
			t.Fatal(err)
		}
	}
	queue, err := a.Store.queueJobs()
	if err != nil || len(queue) != 2 || queue[0].ID != jobs[0].ID || queue[1].ID != jobs[1].ID {
		t.Fatalf("queue = %v, err = %v", queue, err)
	}
	history, err := a.Store.historyJobs()
	if err != nil || len(history) != 1 || history[0].ID != jobs[2].ID {
		t.Fatalf("history = %v, err = %v", history, err)
	}
	pending, err := a.Store.Pending()
	if err != nil || len(pending.keys) != 3 || !pending.keys["movie:3"] || pending.keys["movie:4"] {
		t.Fatalf("pending = %v, err = %v", pending.keys, err)
	}
}

func BenchmarkHistoryPage(b *testing.B)      { benchmarkPoll(b, "history") }
func BenchmarkQueueWithHistory(b *testing.B) { benchmarkPoll(b, "queue") }

func benchmarkPoll(b *testing.B, mode string) {
	a, _, _ := fixture(b)
	seedHistory(b, a, 500)
	p := url.Values{"mode": {mode}, "limit": {"10"}}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := a.Sab(b.Context(), p, nil); err != nil {
			b.Fatal(err)
		}
	}
}
