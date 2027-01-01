package adapter

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type importReply struct {
	history, queue         []any
	historyDown, queueDown bool
	queuePage              http.HandlerFunc
}

type importFixture struct {
	*App
	id, base string
	replies  atomic.Pointer[importReply]
	calls    atomic.Int32
}

func (f *importFixture) server(t *testing.T) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		reply := f.replies.Load()
		rows, down := reply.history, reply.historyDown
		switch r.URL.Path {
		case "/api/v3/queue":
			if reply.queuePage != nil {
				reply.queuePage(w, r)
				return
			}
			rows, down = reply.queue, reply.queueDown
		case "/api/v3/history":
		default:
			t.Error("unexpected request", r.URL.Path)
		}
		if down {
			http.Error(w, "private error", 503)
			return
		}
		if rows == nil {
			rows = []any{}
		}
		importPage(w, 1, 100, len(rows), rows)
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func newImportFixture(t *testing.T) *importFixture {
	t.Helper()
	a, p, _ := seasonFixture(t)
	f := &importFixture{App: a}
	f.base = f.server(t)
	f.configure(f.base, "Adapter", "fixture-key")
	f.id = seasonJob(t, a)
	a.Queue.Process(t.Context(), f.id)
	t.Cleanup(func() {
		if p.resolves.Load() != 3 {
			t.Error("unexpected transfer count", p.resolves.Load())
		}
	})
	return f
}
func (f *importFixture) configure(base, name, key string) {
	f.Queue.imports = importVerifiers(Config{SonarrURL: base, SonarrImportClient: name, SonarrKey: key})
}
func (f *importFixture) check(t *testing.T, reply importReply) importReport {
	t.Helper()
	f.replies.Store(&reply)
	return refreshImport(t, f.App, f.id)
}
func (f *importFixture) events(ids ...int) []any {
	var rows []any
	for _, id := range ids {
		rows = append(rows, importEvent(f.id, id))
	}
	return rows
}
func (f *importFixture) event(id int, kind string) any {
	return map[string]any{"downloadId": f.id, "seriesId": 1, "episodeId": id, "eventType": kind, "data": map[string]string{"downloadClientName": "Adapter", "message": "private"}}
}
func (f *importFixture) queued(id int, client, state string) []any {
	return []any{map[string]any{"downloadId": f.id, "seriesId": 1, "episodeId": id, "downloadClient": client, "trackedDownloadState": state}}
}

func TestImportFileConflictSurvivesUnrelatedEvidence(t *testing.T) {
	f := newImportFixture(t)
	f.check(t, importReply{history: f.events(101, 102)})
	other := importEvent(f.id, 101)
	other["data"].(map[string]string)["fileId"] = "9001"
	f.check(t, importReply{history: []any{other}})
	reopenStore(t, f.App)
	for _, rows := range [][]any{nil, f.events(102, 103), f.events(103)} {
		r := f.check(t, importReply{history: rows})
		if r.Status != "unverified" || r.Next.IsZero() || !slices.Equal(r.Disputed, []int{101}) || slices.Contains(r.Missing, 101) {
			t.Fatal(r)
		}
	}
	if r := f.check(t, importReply{history: f.events(101)}); r.Status != "imported" || r.Confirmed != 3 {
		t.Fatal(r)
	}
}

func TestImportIndependentEndpoints(t *testing.T) {
	f := newImportFixture(t)
	all := f.events(101, 102, 103)
	r := f.check(t, importReply{history: all, queue: f.queued(103, "Other", "importBlocked")})
	if r.Status != "unverified" || r.Confirmed != 2 || !slices.Equal(r.Disputed, []int{103}) || len(r.Missing) != 0 {
		t.Fatal(r)
	}
	reopenStore(t, f.App)
	r = f.check(t, importReply{history: all, queueDown: true})
	if r.Status != "unverified" || r.Confirmed != 2 || r.CheckError != "queue_unavailable" || r.Next.IsZero() {
		t.Fatal(r)
	}
	r = f.check(t, importReply{historyDown: true, queue: f.queued(103, "Adapter", "importBlocked")})
	if r.Confirmed != 2 || r.Issue != "import_blocked" || r.CheckError != "history_unavailable" || !slices.Equal(r.Missing, []int{103}) {
		t.Fatal(r)
	}
	if r = f.check(t, importReply{history: f.events(103)}); r.Status != "imported" {
		t.Fatal(r)
	}
}

func TestImportConfigurationChange(t *testing.T) {
	for _, change := range []string{"client", "library", "key"} {
		t.Run(change, func(t *testing.T) {
			f := newImportFixture(t)
			f.check(t, importReply{history: f.events(101, 102)})
			record := job(t, f.App, f.id).Import
			record.Next = record.Completed
			if err := f.Store.saveImport(t.Context(), *record); err != nil {
				t.Fatal(err)
			}
			reopenStore(t, f.App)
			base, name := f.base, "Adapter"
			if change == "client" {
				name = "Other"
			}
			if change == "library" {
				base = f.server(t)
			}
			f.configure(base, name, "rotated-key")
			e := importEvent(f.id, 103)
			e["data"].(map[string]string)["downloadClientName"] = name
			before := f.calls.Load()
			r := f.check(t, importReply{history: []any{e}})
			if change == "key" {
				if r.Status != "imported" {
					t.Fatal(r)
				}
				return
			}
			if r.Status != "unverified" || r.Issue != "configuration_changed" || f.calls.Load() != before {
				t.Fatal(r)
			}
			if err := f.pollImports(t.Context(), "sonarr", f.Queue.imports["sonarr"]); err != nil || f.calls.Load() != before {
				t.Fatal("sent old job to changed library", err)
			}
			w := transferRequest(f.App, "GET", importsPath, f.Config.APIKey)
			var list struct{ Imports []importReport }
			if json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Imports) != 1 || list.Imports[0].Issue != r.Issue || strings.Contains(w.Body.String(), "scope") || strings.Contains(w.Body.String(), base) {
				t.Fatal(w.Body)
			}
			f.configure(f.base, "Adapter", "rotated-key")
			if r = f.check(t, importReply{history: f.events(103)}); r.Status != "imported" {
				t.Fatal(r)
			}
		})
	}
}

func TestImportQueueConflictAfterConfirmation(t *testing.T) {
	f := newImportFixture(t)
	all := f.events(101, 102, 103)
	if r := f.check(t, importReply{history: all}); r.Status != "imported" {
		t.Fatal(r)
	}
	f.check(t, importReply{history: all, queue: f.queued(101, "Other", "importBlocked")})
	reopenStore(t, f.App)
	for _, reply := range []importReply{{historyDown: true}, {history: f.events(102, 103)}} {
		r := f.check(t, reply)
		if r.Status != "unverified" || r.Confirmed != 2 || !slices.Equal(r.Disputed, []int{101}) || r.Next.IsZero() {
			t.Fatal(r)
		}
	}
	if r := f.check(t, importReply{history: f.events(101)}); r.Status != "imported" {
		t.Fatal(r)
	}
}

func TestImportPartialConflict(t *testing.T) {
	for _, split := range []bool{false, true} {
		f := newImportFixture(t)
		reply := importReply{history: f.events(101, 102)}
		if split {
			f.check(t, reply)
			reply.history = nil
		}
		reply.queue = f.queued(103, "Other", "importBlocked")
		r := f.check(t, reply)
		if r.Confirmed != 2 || r.Status != "unverified" || !slices.Equal(r.Disputed, []int{103}) || len(r.Missing) != 0 {
			t.Fatal(r)
		}
		if r = f.check(t, importReply{history: f.events(103)}); r.Status != "imported" {
			t.Fatal(r)
		}
	}
}

func TestImportFailureFollowsTarget(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		f := newImportFixture(t)
		failure := f.event(101, "downloadFailed")
		f.check(t, importReply{history: []any{failure}})
		reopenStore(t, f.App)
		if r := f.check(t, importReply{}); r.Status != "failed" || r.Issue != "download_failed" || !slices.Equal(r.Failed, []int{101}) {
			t.Fatal(r)
		}
		rows := append(f.events(101, 102), failure)
		if reverse {
			slices.Reverse(rows)
		}
		r := f.check(t, importReply{history: rows})
		if r.Status != "partial" || r.Issue != "" || len(r.Failed) != 0 || !slices.Equal(r.Missing, []int{103}) || strings.Contains(r.Action, "failure") {
			t.Fatal(r)
		}
	}
}

func TestImportIgnored(t *testing.T) {
	for _, signal := range []string{"history", "queue"} {
		f := newImportFixture(t)
		reply := importReply{}
		if signal == "queue" {
			reply.queue = f.queued(101, "Adapter", "ignored")
		} else {
			reply.history = []any{f.event(101, "downloadIgnored")}
		}
		for _, check := range []importReply{reply, {}} {
			r := f.check(t, check)
			if r.Status != "ignored" || r.Issue != "download_ignored" || !slices.Equal(r.Ignored, []int{101}) || !strings.Contains(strings.ToLower(r.Action), "ignored") {
				t.Fatal(r)
			}
		}
		r := f.check(t, importReply{history: append(f.events(101, 102, 103), f.event(101, "downloadIgnored"))})
		if r.Status != "imported" || r.Issue != "" {
			t.Fatal(r)
		}
	}
}

func TestImportRadarrIgnoredAfterCleanup(t *testing.T) {
	a, p := standalone(t)
	a, _ = withRadarr(t, a)
	f := &importFixture{App: a}
	f.base = f.server(t)
	a.Queue.imports = importVerifiers(Config{RadarrURL: f.base, RadarrImportClient: "Adapter"})
	id, err := a.Queue.Add(t.Context(), movieSource(t, a).ID, false, "movies")
	if err != nil {
		t.Fatal(err)
	}
	f.id = id
	a.Queue.Process(t.Context(), id)
	if err := a.Queue.Action(id, "delete", false); err != nil {
		t.Fatal(err)
	}
	ignored := map[string]any{"downloadId": id, "movieId": 42, "eventType": "downloadIgnored", "data": map[string]string{"downloadClientName": "Adapter", "message": "private"}}
	f.check(t, importReply{history: []any{ignored}})
	reopenStore(t, a)
	if r := f.check(t, importReply{}); r.Status != "ignored" || !slices.Equal(r.Ignored, []int{42}) {
		t.Fatal(r)
	}
	imported := map[string]any{"downloadId": id, "movieId": 42, "eventType": "downloadFolderImported", "data": map[string]string{"downloadClientName": "Adapter", "fileId": "55"}}
	r := f.check(t, importReply{history: []any{imported, ignored}})
	if r.Status != "imported" || len(r.Ignored) != 0 || p.resolves.Load() != 1 || job(t, a, id).Status != "Deleted" {
		t.Fatal(r)
	}
}

func TestImportSeasonConflict(t *testing.T) {
	for _, id := range []int{0, 999} {
		t.Run(fmt.Sprint(id), func(t *testing.T) {
			f := newImportFixture(t)
			all := f.events(101, 102, 103)
			f.check(t, importReply{history: f.events(101, 102)})
			queue := f.queued(id, "Other", "importBlocked")
			if id == 0 {
				delete(queue[0].(map[string]any), "episodeId")
			}
			f.check(t, importReply{history: f.events(103), queue: queue})
			reopenStore(t, f.App)
			for _, reply := range []importReply{
				{historyDown: true}, {}, {history: f.events(101)},
				{history: all, queueDown: true}, {history: all, queue: queue}, {},
			} {
				r := f.check(t, reply)
				if r.Status != "unverified" || r.Issue != "identity_conflict" || r.Next.IsZero() ||
					r.Confirmed != 0 || !slices.Equal(r.Disputed, []int{101, 102, 103}) || len(r.Missing) != 0 || len(r.Matches) < 2 {
					t.Fatal(r)
				}
			}
			if r := f.check(t, importReply{history: all}); r.Status != "imported" || r.Confirmed != 3 || !r.Next.IsZero() {
				t.Fatal(r)
			}
		})
	}
}

func TestImportQueuePages(t *testing.T) {
	row := func(id int) any {
		return map[string]any{"downloadId": "shared", "id": id, "episodeId": 100 + id}
	}
	pages := func(first, second []any) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			switch req.URL.Query().Get("page") {
			case "1":
				importPage(w, 1, len(first), 3, first)
			case "2":
				importPage(w, 2, 2, 3, second)
			default:
				t.Error("unexpected page")
			}
		}
	}
	pair := []any{row(1), row(2)}
	for _, tc := range []struct {
		name string
		page http.HandlerFunc
	}{
		{"overlap", pages(pair, []any{row(2)})},
		{"size change", pages(pair[:1], []any{row(2), row(3)})},
		{"missing ID", pages(pair, []any{map[string]any{"downloadId": "shared", "episodeId": 103}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newImportFixture(t)
			all := f.events(101, 102, 103)
			f.check(t, importReply{history: all, queue: f.queued(103, "Other", "importBlocked")})
			r := f.check(t, importReply{history: all, queuePage: tc.page})
			if r.Status != "unverified" || r.CheckError != "queue_unavailable" || r.Confirmed != 2 || r.Next.IsZero() {
				t.Fatal(r)
			}
			r = f.check(t, importReply{history: all, queuePage: pages(pair, []any{row(3)})})
			if r.Status != "imported" || r.CheckError != "" {
				t.Fatal(r)
			}
		})
	}
}

func TestImportBlockAfterIgnore(t *testing.T) {
	f := newImportFixture(t)
	f.check(t, importReply{queue: f.queued(101, "Adapter", "ignored")})
	for _, reply := range []importReply{{queueDown: true}, {}} {
		if r := f.check(t, reply); r.Status != "ignored" {
			t.Fatal(r)
		}
	}
	block := f.queued(101, "Adapter", "importBlocked")
	block[0].(map[string]any)["statusMessages"] = []any{map[string]any{"messages": []string{"No audio tracks detected"}}}
	for _, reply := range []importReply{{queue: block}, {queueDown: true}} {
		r := f.check(t, reply)
		if r.Status != "blocked" || r.Issue != "import_blocked" || r.Diagnostic != "no_audio" || !strings.Contains(r.Action, "audio") || len(r.Ignored) != 0 {
			t.Fatal(r)
		}
	}
	if r := f.check(t, importReply{history: f.events(101, 102, 103)}); r.Status != "imported" || r.Issue != "" {
		t.Fatal(r)
	}
}

func (f *importFixture) archivedImport(t *testing.T, n int, completed time.Time) string {
	t.Helper()
	j := job(t, f.App, f.id)
	j.ID = fmt.Sprintf("SABnzbd_nzo_%032x", n)
	j.Archived, j.Status = true, "Deleted"
	j.Import.JobID, j.Import.Completed, j.Import.Next = j.ID, completed, completed
	data, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Store.db.Exec("INSERT INTO jobs(id,episode_key,status,archived,data) VALUES(?,?,?,1,?)", j.ID, j.EpisodeKey, j.Status, data); err != nil {
		t.Fatal(err)
	}
	return j.ID
}

func TestImportPollWindow(t *testing.T) {
	t.Run("expired batch", func(t *testing.T) {
		f := newImportFixture(t)
		var expired string
		for i := range 10 {
			expired = f.archivedImport(t, i, time.Now().UTC().Add(-30*24*time.Hour))
		}
		reopenStore(t, f.App)
		f.replies.Store(&importReply{history: f.events(101, 102, 103)})
		poll := func() {
			t.Helper()
			if err := f.pollImports(t.Context(), "sonarr", f.Queue.imports["sonarr"]); err != nil {
				t.Fatal(err)
			}
		}
		poll()
		poll()
		if f.calls.Load() != 2 || !job(t, f.App, f.id).Import.Next.IsZero() || !job(t, f.App, expired).Import.Checked.IsZero() {
			t.Fatal("expected only a queue and history check for the fresh job", f.calls.Load())
		}
		w := transferRequest(f.App, "GET", importsPath+"?job_id="+expired, f.Config.APIKey)
		if w.Code != 200 || !strings.Contains(w.Body.String(), expired) || strings.Contains(w.Body.String(), "next_check_at") {
			t.Fatal(w.Body)
		}
		f.replies.Store(&importReply{history: []any{importEvent(expired, 101)}})
		if r := refreshImport(t, f.App, expired); r.Confirmed != 1 || !r.Next.IsZero() {
			t.Fatal(r)
		}
	})
	t.Run("last interval", func(t *testing.T) {
		f := newImportFixture(t)
		id := f.archivedImport(t, 1, time.Now().UTC().Add(-7*24*time.Hour+time.Minute))
		f.replies.Store(&importReply{})
		if r := refreshImport(t, f.App, id); !r.Next.IsZero() {
			t.Fatal(r)
		}
	})
}

func TestImportCompletionOrder(t *testing.T) {
	f := newImportFixture(t)
	base := time.Now().UTC().Truncate(time.Second).Add(time.Second)
	whole := f.archivedImport(t, 1, base)
	short := f.archivedImport(t, 2, base.Add(500*time.Millisecond))
	first := f.archivedImport(t, 3, base.Add(500*time.Millisecond+time.Nanosecond))
	second := f.archivedImport(t, 4, base.Add(500*time.Millisecond+time.Nanosecond))
	for offset, want := range []string{first, second, short, whole, f.id} {
		w := transferRequest(f.App, "GET", fmt.Sprintf("%s?limit=1&offset=%d", importsPath, offset), f.Config.APIKey)
		var list struct{ Imports []importReport }
		if json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Imports) != 1 || list.Imports[0].JobID != want {
			t.Fatalf("offset %d expected %s, got %s", offset, want, w.Body)
		}
	}
}
