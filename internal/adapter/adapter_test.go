package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"fetchbay/internal/connector"
)

const testName = "Przykladowy.Serial.PL.S01E02.1080p.WEB-DL.mkv"

var testData = bytes.Repeat([]byte("synthetic-media-fixture"), 1024)

type fakeProvider struct {
	rows     []SearchRow
	searches atomic.Int32
	resolves atomic.Int32
	err      error
}

func (p *fakeProvider) Search(context.Context, string) ([]connector.Hit, error) {
	p.searches.Add(1)
	return testHits(p.rows), p.err
}
func (p *fakeProvider) Check(_ context.Context, s Source) (FileQuote, error) {
	return FileQuote{Hash: "fixture", Charge: &s.Size}, nil
}
func (p *fakeProvider) Balance(context.Context) (int64, error) {
	return 100 * gib, nil
}
func (p *fakeProvider) Download(_ context.Context, _ string, reserve func() error) (string, error) {
	if err := reserve(); err != nil {
		return "", err
	}
	p.resolves.Add(1)
	return "https://direct.twojlimit.pl/test-signed-fixture", p.err
}

type fakeCatalog struct {
	seasonMissing func(int, int, int) bool
	seasonIDs     []int
	exists        atomic.Bool
	err           error
	shows         []Series
	candidates    []Candidate
}

func (c *fakeCatalog) Series(context.Context) ([]Series, error) { return c.shows, c.err }
func (c *fakeCatalog) MissingSeason(_ context.Context, id, season, count int, _ time.Time) ([]int, error) {
	if c.seasonMissing == nil || !c.seasonMissing(id, season, count) {
		return nil, c.err
	}
	if c.seasonIDs != nil {
		return c.seasonIDs, c.err
	}
	ids := make([]int, count)
	for i := range ids {
		ids[i] = 101 + i
	}
	return ids, c.err
}
func (c *fakeCatalog) QualityProfiles(context.Context) (qualityProfiles, error) {
	return nil, errSonarrCheck
}
func (c *fakeCatalog) UpgradeTargets(context.Context, Series, qualityProfiles) (upgradeTargets, error) {
	return nil, errSonarrCheck
}
func (c *fakeCatalog) EligibleEpisode(_ context.Context, s Source, _ Series) (int, bool, error) {
	if s.MazeTitle != nil && s.MazeTitle.Review {
		return 100 + s.Episode, !c.exists.Load(), c.err
	}
	return 0, !c.exists.Load(), c.err
}
func (c *fakeCatalog) Candidates(context.Context, time.Time, time.Time, qualityProfiles) ([]Candidate, []Series, error) {
	return c.candidates, c.shows, c.err
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func responseFor(b []byte, status int, headers map[string]string) *http.Response {
	h := http.Header{"Content-Type": {"video/x-matroska"}, "Etag": {`"v1"`}}
	for k, v := range headers {
		h.Set(k, v)
	}
	return &http.Response{StatusCode: status, Header: h, ContentLength: int64(len(b)), Body: io.NopCloser(bytes.NewReader(b))}
}
func fixture(t testing.TB) (*App, *fakeProvider, *fakeCatalog) {
	t.Helper()
	dir := t.TempDir()
	s, e := OpenStore(filepath.Join(dir, "state.db"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	p := &fakeProvider{rows: []SearchRow{{Filename: testName, Size: int64(len(testData)), URL: "https://files.example.test/fixture", Host: "fixture"}}}
	c := &fakeCatalog{shows: []Series{{ID: 1, TVDB: 100, Title: "Przykładowy Serial (PL)", Monitored: true}}}
	q, e := NewQueue(s, p, c, filepath.Join(dir, "downloads"), "ffprobe", true)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { q.Close() })
	// Keep unrelated tests outside the daily rollover window.
	q.now = func() time.Time { return time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC) }
	q.freeSpace = func() (uint64, error) { return 1 << 40, nil }
	q.validate = func(ctx context.Context, path, _ string) error {
		b, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		if !bytes.Equal(b, testData) {
			return fail("downloaded file failed media validation")
		}
		return nil
	}
	q.client = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { return responseFor(testData, 200, nil), nil })}
	a := newTestApp(Config{APIKey: strings.Repeat("test-key-", 8), PublicURL: "http://adapter.test:8486", DownloadsEnabled: true}, s, p, c, q)
	return a, p, c
}
func reopenStore(t *testing.T, a *App) {
	t.Helper()
	path := strings.TrimSuffix(a.Store.lockFile.Name(), ".lock")
	if err := a.Store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	a.Store, a.Queue.store = store, store
}

func source(t *testing.T, a *App) Source {
	t.Helper()
	v, e := a.Search(context.Background(), url.Values{"tvdbid": {"100"}, "season": {"1"}, "ep": {"2"}})
	if e != nil || len(v) != 1 {
		t.Fatalf("search: %d rows %v", len(v), e)
	}
	return v[0]
}
func addJob(t *testing.T, a *App) string {
	t.Helper()
	id, e := a.Queue.Add(context.Background(), source(t, a).ID, false, "")
	if e != nil {
		t.Fatal(e)
	}
	return id
}
func job(t *testing.T, a *App, id string) Job {
	t.Helper()
	j, e := a.Store.Job(id)
	if e != nil {
		t.Fatal(e)
	}
	return j
}
func TestSearchMatchesOnlyExactSeriesAndEpisode(t *testing.T) {
	a, p, _ := fixture(t)
	for _, name := range []string{"Other.Serial.PL.S01E02.mkv", "Przykladowy.Serial.S01E02.mkv", strings.ReplaceAll(testName, "E02", "E03"), strings.ReplaceAll(testName, "E02", "E02E03"), strings.ReplaceAll(testName, "E02", "E02-E03"), strings.ReplaceAll(testName, "E02", "E02-03"), "../../" + testName} {
		p.rows = append(p.rows, SearchRow{Filename: name, Size: 10, URL: "https://files.example.test/x"})
	}
	s := source(t, a)
	if s.Filename != testName {
		t.Fatal(s.Filename)
	}
	rows, e := a.Search(context.Background(), url.Values{"t": {"tvsearch"}, "q": {"Przykladowy Serial PL S01E02"}})
	if e != nil || len(rows) != 1 || rows[0].ID != s.ID {
		t.Fatal(rows, e)
	}
	if p.searches.Load() != 2 || p.resolves.Load() != 0 {
		t.Fatal("search has side effects or failed to cache")
	}
	jobs, _ := a.Store.Jobs()
	if len(jobs) != 0 {
		t.Fatal("search queued a download")
	}
}

func TestSearchCacheExpiryAndCatalogIdentity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p, catalog := fixture(t)
		queries := []url.Values{
			{"t": {"search"}, "q": {"Przykladowy Serial PL S01E02"}},
			{"t": {"tvsearch"}, "tvdbid": {"100"}, "season": {"1"}, "ep": {"2"}},
		}
		for pass := 0; pass < 3; pass++ {
			if pass == 2 {
				time.Sleep(time.Minute)
			}
			for i, query := range queries {
				rows, err := a.Search(context.Background(), query)
				if err != nil || len(rows) != 1 || rows[0].SeriesID != i {
					t.Fatalf("general/managed search isolation: %v %v", rows, err)
				}
			}
			want := int32(3)
			if pass == 2 {
				want = 6
			}
			if p.searches.Load() != want {
				t.Fatalf("pass %d: provider calls %d, want %d", pass, p.searches.Load(), want)
			}
		}
		// Removing and re-adding a series must not reuse its previous Sonarr identity.
		catalog.shows[0].ID = 2
		rows, err := a.Search(context.Background(), queries[1])
		if err != nil || len(rows) != 1 || rows[0].SeriesID != 2 {
			t.Fatalf("cached stale Sonarr identity: %v %v", rows, err)
		}
		if p.resolves.Load() != 0 {
			t.Fatal("metadata search resolved a download")
		}
	})
}

func TestAmbiguousTitleAndUnsupportedQueries(t *testing.T) {
	a, p, c := fixture(t)
	c.shows = append(c.shows, c.shows[0])
	for _, params := range []url.Values{{"t": {"tvsearch"}, "q": {"Przykladowy Serial PL"}}, {"t": {"tvsearch"}, "tvdbid": {"999"}}, {}} {
		rows, e := a.Search(context.Background(), params)
		if e != nil || len(rows) != 0 {
			t.Fatal(rows, e)
		}
	}
	if p.searches.Load() != 0 {
		t.Fatal("unmatched search reached provider")
	}
	if _, e := a.Search(context.Background(), url.Values{"q": {"x"}, "season": {"-1"}}); e == nil {
		t.Fatal("invalid season accepted")
	}
}
func TestShowOutsideSonarrFallsBackToTitleSearch(t *testing.T) {
	a, p, c := fixture(t)
	p.rows = append(p.rows, SearchRow{Filename: "Another.Show.S01E03.mkv", Size: 10, URL: "https://files.example.test/other"})
	rows, e := a.Search(context.Background(), url.Values{"t": {"tvsearch"}, "q": {"Another Show"}, "season": {"1"}, "ep": {"2"}})
	if e != nil || len(rows) != 1 || rows[0].Filename != testName || rows[0].SeriesID != 0 {
		t.Fatalf("fallback must search by title and filter the episode: %v %v", rows, e)
	}
	if p.searches.Load() != 1 {
		t.Fatal("fallback did not reach the provider once")
	}
	// Sonarr does not know the show, so its library cannot veto the grab.
	c.exists.Store(true)
	if _, e = a.Queue.Add(context.Background(), rows[0].ID, true, ""); e != nil {
		t.Fatal(e)
	}
	// A show Sonarr does know keeps its library identity.
	if managed := source(t, a); managed.SeriesID != 1 {
		t.Fatal(managed)
	}
}
func TestTicketIsOpaqueSignedAndInstanceSpecific(t *testing.T) {
	a, p, _ := fixture(t)
	s := source(t, a)
	b, e := a.Ticket(s.ID)
	if e != nil {
		t.Fatal(e)
	}
	if bytes.Contains(b, []byte(s.URL)) || bytes.Contains(b, []byte("signed-fixture")) {
		t.Fatal("ticket leaked URL")
	}
	if id, e := a.ReadTicket(b); e != nil || id != s.ID {
		t.Fatal(id, e)
	}
	for _, bad := range [][]byte{bytes.ReplaceAll(b, []byte(s.ID), []byte(strings.Repeat("0", 64))), append([]byte("<!DOCTYPE nzb>"), b...), bytes.ReplaceAll(b, []byte(nzbNS), []byte("invalid"))} {
		if _, e := a.ReadTicket(bad); e == nil {
			t.Fatal("invalid ticket accepted")
		}
	}
	a.Config.APIKey = "another-key"
	if _, e := a.ReadTicket(b); e == nil {
		t.Fatal("other instance ticket accepted")
	}
	if p.resolves.Load() != 0 {
		t.Fatal("ticket generated download")
	}
}
func TestConcurrentDuplicateGrabs(t *testing.T) {
	a, _, _ := fixture(t)
	s := source(t, a)
	var wg sync.WaitGroup
	ids := make(chan string, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, e := a.Queue.Add(context.Background(), s.ID, false, "")
			if e != nil {
				t.Error(e)
			}
			ids <- id
		}()
	}
	wg.Wait()
	close(ids)
	unique := map[string]bool{}
	for id := range ids {
		unique[id] = true
	}
	if len(unique) != 1 {
		t.Fatal(unique)
	}
}
func TestDownloadGuards(t *testing.T) {
	a, p, c := fixture(t)
	s := source(t, a)
	a.Queue.enabled = false
	if _, e := a.Queue.Add(context.Background(), s.ID, false, ""); !errors.Is(e, ErrDisabled) {
		t.Fatal(e)
	}
	a.Queue.enabled = true
	c.exists.Store(true)
	if _, e := a.Queue.Add(context.Background(), s.ID, false, ""); e == nil {
		t.Fatal("existing episode accepted")
	}
	c.exists.Store(false)
	id := addJob(t, a)
	c.exists.Store(true)
	a.Queue.Process(context.Background(), id)
	if job(t, a, id).Status != "Failed" || p.resolves.Load() != 0 {
		t.Fatal("worker did not recheck Sonarr")
	}
}
func TestDownloadPreservesBytesAndHistory(t *testing.T) {
	a, p, _ := fixture(t)
	id := addJob(t, a)
	a.Queue.Process(context.Background(), id)
	j := job(t, a, id)
	if j.Status != "Completed" || j.Downloaded != int64(len(testData)) {
		t.Fatal(j)
	}
	folder, _ := a.Queue.Folder(id)
	b, e := os.ReadFile(filepath.Join(folder, testName))
	if e != nil || !bytes.Equal(b, testData) {
		t.Fatal(e)
	}
	if p.resolves.Load() != 1 {
		t.Fatal("unexpected paid-link requests")
	}
	history, e := a.Sab(context.Background(), url.Values{"mode": {"history"}}, nil)
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(history)
	if !bytes.Contains(raw, []byte("Completed")) || !bytes.Contains(raw, []byte(folder)) {
		t.Fatal(string(raw))
	}
}
func makePartial(t *testing.T, a *App, id string) {
	t.Helper()
	folder, _ := a.Queue.Folder(id)
	if e := os.MkdirAll(folder, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(folder, testName+".part"), testData[:100], 0600); e != nil {
		t.Fatal(e)
	}
	if e := a.Store.Mutate(id, func(j *Job) error { j.Validator = `"v1"`; j.Downloaded = 100; return nil }); e != nil {
		t.Fatal(e)
	}
}
func TestResumeValidation(t *testing.T) {
	for _, scenario := range []string{"valid", "ignored", "changed", "wrong-range", "missing-validator"} {
		t.Run(scenario, func(t *testing.T) {
			a, _, _ := fixture(t)
			id := addJob(t, a)
			makePartial(t, a, id)
			a.Queue.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Range") != "bytes=100-" || r.Header.Get("If-Range") != `"v1"` {
					t.Fatal("missing resume headers")
				}
				if scenario == "ignored" {
					return responseFor(testData, 200, nil), nil
				}
				h := map[string]string{"Content-Range": fmt.Sprintf("bytes 100-%d/%d", len(testData)-1, len(testData))}
				if scenario == "changed" {
					h["ETag"] = `"v2"`
				}
				if scenario == "wrong-range" {
					h["Content-Range"] = "bytes 101-200/201"
				}
				if scenario == "missing-validator" {
					h["ETag"] = ""
				}
				return responseFor(testData[100:], 206, h), nil
			})}
			a.Queue.Process(context.Background(), id)
			want := "Failed"
			if scenario == "valid" || scenario == "ignored" {
				want = "Completed"
			}
			if got := job(t, a, id).Status; got != want {
				t.Fatal(got, want)
			}
		})
	}
}
func TestInvalidMediaResponsesRemainPaused(t *testing.T) {
	for _, scenario := range []string{"html", "wrong-size", "encoded", "oversized", "invalid-media", "disk-full", "provider-secret"} {
		t.Run(scenario, func(t *testing.T) {
			a, p, _ := fixture(t)
			id := addJob(t, a)
			a.Queue.client = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
				b := testData
				h := map[string]string{}
				if scenario == "html" {
					h["Content-Type"] = "text/html"
				}
				if scenario == "wrong-size" {
					b = b[:20]
				}
				if scenario == "encoded" {
					h["Content-Encoding"] = "gzip"
				}
				if scenario == "oversized" {
					b = append(bytes.Clone(b), 1)
				}
				resp := responseFor(b, 200, h)
				if scenario == "oversized" {
					resp.ContentLength = -1
				}
				return resp, nil
			})}
			if scenario == "invalid-media" {
				a.Queue.validate = func(context.Context, string, string) error { return fail("downloaded file failed media validation") }
			}
			if scenario == "disk-full" {
				a.Queue.freeSpace = func() (uint64, error) { return 0, nil }
			}
			if scenario == "provider-secret" {
				p.err = errors.New("credential-in-signed-url")
			}
			a.Queue.Process(context.Background(), id)
			if scenario == "disk-full" && p.resolves.Load() != 0 {
				t.Fatal("requested a paid download without free space")
			}
			if job(t, a, id).Status != "Failed" {
				t.Fatal(job(t, a, id))
			}
			h, _ := a.Sab(context.Background(), url.Values{"mode": {"history"}}, nil)
			b, _ := json.Marshal(h)
			if bytes.Contains(b, []byte(id)) {
				t.Fatal("failed job exposed to Sonarr failed-history replacement")
			}
			q, _ := a.Sab(context.Background(), url.Values{"mode": {"queue"}}, nil)
			b, _ = json.Marshal(q)
			if !bytes.Contains(b, []byte("Paused")) || bytes.Contains(b, []byte("credential-in-signed-url")) {
				t.Fatal(string(b))
			}
		})
	}
}
func TestTransportRetriesReuseOneResolvedURL(t *testing.T) {
	a, p, _ := fixture(t)
	a.Queue.limits.Daily = int64(len(testData))
	id := addJob(t, a)
	var attempts int
	a.Queue.client = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		attempts++
		if attempts < 3 {
			return nil, errors.New("secret transport URL")
		}
		return responseFor(testData, 200, nil), nil
	})}
	a.Queue.Process(context.Background(), id)
	if attempts != 3 || p.resolves.Load() != 1 || job(t, a, id).Status != "Completed" {
		t.Fatal(attempts, p.resolves.Load(), job(t, a, id))
	}
}
func TestPauseResumeAndDeleteDuringTransfer(t *testing.T) {
	for _, action := range []string{"pause", "delete"} {
		t.Run(action, func(t *testing.T) {
			a, _, _ := fixture(t)
			a.Queue.Webhooks = NewWebhooks(Config{WebhookURL: "https://receiver.test"})
			id := addJob(t, a)
			started := make(chan struct{})
			a.Queue.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				close(started)
				<-r.Context().Done()
				return nil, r.Context().Err()
			})}
			done := make(chan struct{})
			go func() { a.Queue.Process(context.Background(), id); close(done) }()
			<-started
			if e := a.Queue.Action(id, action, true); e != nil {
				t.Fatal(e)
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("transfer did not cancel")
			}
			j := job(t, a, id)
			if action == "pause" {
				if len(a.Queue.Webhooks.events) != 1 || (<-a.Queue.Webhooks.events).Event != "approval.required" {
					t.Fatal("missing review notification")
				}
			}
			if j.RecoveryPending || len(a.Queue.Webhooks.events) != 0 {
				t.Fatal("manual action triggered a failure alert")
			}
			if action == "pause" {
				if j.Status != "Paused" {
					t.Fatal(j)
				}
				approveRetry(t, a, id)
				a.Queue.client = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { return responseFor(testData, 200, nil), nil })}
				a.Queue.Process(context.Background(), id)
				if job(t, a, id).Status != "Completed" {
					t.Fatal(job(t, a, id))
				}
			} else {
				if !j.Archived || j.Status != "Deleted" {
					t.Fatal(j)
				}
				folder, _ := a.Queue.Folder(id)
				if _, e := os.Stat(folder); !os.IsNotExist(e) {
					t.Fatal("deleted job folder retained")
				}
			}
		})
	}
}
func TestRestartRecoveryAndForeignDatabase(t *testing.T) {
	a, _, _ := fixture(t)
	id := addJob(t, a)
	_ = a.Store.Mutate(id, func(j *Job) error { j.Status = "Downloading"; return nil })
	var path string
	var seq int
	var name string
	if e := a.Store.db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); e != nil {
		t.Fatal(e)
	}
	a.Store.Close()
	s, e := OpenStore(path)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	j, e := s.Job(id)
	if e != nil || j.Status != "Queued" {
		t.Fatal(j, e)
	}
	_, e = s.db.Exec("PRAGMA application_id=0")
	if e != nil {
		t.Fatal(e)
	}
	s.Close()
	if unexpected, e := OpenStore(path); e == nil {
		unexpected.Close()
		t.Fatal("Python/foreign state database accepted")
	}
}
func TestPathAndURLConfinement(t *testing.T) {
	a, _, _ := fixture(t)
	for _, id := range []string{"../outside", "all", ""} {
		if _, e := a.Queue.Folder(id); e == nil {
			t.Fatal(id)
		}
	}
	for _, raw := range []string{"http://direct.twojlimit.pl/x", "https://twojlimit.pl.evil.test/x", "https://user:pass@twojlimit.pl/x", "https://localhost/x", "https://twojlimit.pl:444/x", "https://twojlimit.pl/x#fragment"} {
		if a.Queue.hosts.validate(raw) == nil {
			t.Fatal(raw)
		}
	}
	for _, raw := range []string{"https://direct.twojlimit.pl/x", "https://sd30.twojlimit.eu/x"} {
		if e := a.Queue.hosts.validate(raw); e != nil {
			t.Fatal(e)
		}
	}
	for _, ip := range []string{"127.0.0.1", "10.0.0.1", "::1", "::ffff:192.168.1.1", "169.254.169.254", "100.64.0.1", "192.0.2.1", "fc00::1"} {
		if publicAddress(netip.MustParseAddr(ip)) {
			t.Fatal(ip)
		}
	}
	if !publicAddress(netip.MustParseAddr("1.1.1.1")) {
		t.Fatal("public IP rejected")
	}
	id := addJob(t, a)
	folder, _ := a.Queue.Folder(id)
	os.MkdirAll(folder, 0700)
	outside := filepath.Join(t.TempDir(), "untouched")
	os.WriteFile(outside, []byte("keep"), 0600)
	os.Symlink(outside, filepath.Join(folder, testName+".part"))
	a.Queue.Process(context.Background(), id)
	b, _ := os.ReadFile(outside)
	if string(b) != "keep" || job(t, a, id).Status != "Failed" {
		t.Fatal("symlink was followed")
	}
}
func TestDiscoveryCutoffPersistenceAndFailure(t *testing.T) {
	a, p, c := fixture(t)
	now := time.Now().Truncate(time.Second)
	c.candidates = []Candidate{{Source: Source{SeriesID: 1, Season: 1, Episode: 2}, show: c.shows[0]}}
	d := NewDiscovery(a, now.Add(-time.Hour))
	a.Discovery = d
	if e := d.Refresh(context.Background(), now); e != nil {
		t.Fatal(e)
	}
	r, e := d.Releases()
	if e != nil || len(r) != 1 || !r[0].Published.Equal(now) {
		t.Fatal(r, e)
	}
	if e = d.Refresh(context.Background(), now.Add(15*time.Minute)); e != nil {
		t.Fatal(e)
	}
	if p.searches.Load() != 2 || p.resolves.Load() != 0 {
		t.Fatal("discovery repeated search or generated download")
	}
	r, _ = d.Releases()
	if !r[0].Published.Equal(now) {
		t.Fatal("publication date changed")
	}
	d2 := NewDiscovery(a, d.since)
	if e = d2.Refresh(context.Background(), now.Add(30*time.Minute)); e != nil {
		t.Fatal(e)
	}
	r, _ = d2.Releases()
	if len(r) != 1 || !r[0].Published.Equal(now) {
		t.Fatal("discovery persistence lost")
	}
	_ = addJob(t, a)
	r, _ = d.Releases()
	if len(r) != 0 {
		t.Fatal("queued episode remains in RSS")
	}
	c.err = errors.New("provider failure")
	if e = d.Refresh(context.Background(), now); e == nil {
		t.Fatal("failure ignored")
	}
	if _, ok := d.Health(); ok {
		t.Fatal("failure reports healthy")
	}
	r, _ = d.Releases()
	if len(r) != 0 {
		t.Fatal("failed discovery exposes stale results")
	}
}
func TestDiscoveryFairnessAndLimit(t *testing.T) {
	a, p, c := fixture(t)
	now := time.Now()
	for ep := 1; ep <= 21; ep++ {
		c.candidates = append(c.candidates, Candidate{Source: Source{SeriesID: 1, Season: 1, Episode: ep}, show: c.shows[0]})
	}
	d := NewDiscovery(a, now.Add(-time.Hour))
	for i, want := range []int32{20, 40, 42} {
		if e := d.Refresh(context.Background(), now.Add(time.Duration(i)*15*time.Minute)); e != nil {
			t.Fatal(e)
		}
		if p.searches.Load() != want {
			t.Fatal(p.searches.Load(), want)
		}
	}
}
func TestHTTPNewznabAndSABFlow(t *testing.T) {
	a, p, _ := fixture(t)
	checkHTTPDownload(t, a, p, testName)
}

func checkHTTPDownload(t *testing.T, a *App, p *fakeProvider, wantName string) {
	t.Helper()
	server := httptest.NewServer(a)
	defer server.Close()
	a.Config.PublicURL = server.URL
	get := func(path string) (int, []byte) {
		t.Helper()
		resp, e := http.Get(server.URL + path)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	if status, _ := get("/newznab/api?t=caps"); status != 401 {
		t.Fatal(status)
	}
	if status, _ := get("/health"); status != 200 {
		t.Fatal(status)
	}
	auth := "&apikey=" + a.Config.APIKey
	_, b := get("/newznab/api?t=caps" + auth)
	if !bytes.Contains(b, []byte("tv-search")) {
		t.Fatal(string(b))
	}
	_, b = get("/newznab/api?t=tvsearch&tvdbid=100&season=1&ep=2" + auth)
	var feed struct {
		Items []struct {
			Link  string `xml:"link"`
			Title string `xml:"title"`
		} `xml:"channel>item"`
	}
	if e := xml.Unmarshal(b, &feed); e != nil || len(feed.Items) != 1 || feed.Items[0].Title != wantName {
		t.Fatal(string(b), e)
	}
	resp, e := http.Get(feed.Items[0].Link)
	if e != nil {
		t.Fatal(e)
	}
	ticketBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if p.resolves.Load() != 0 {
		t.Fatal("search or reference fetch resolved media")
	}
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	part, _ := writer.CreateFormFile("name", "fixture.nzb")
	part.Write(ticketBytes)
	writer.WriteField("cat", "tv")
	writer.Close()
	resp, e = http.Post(server.URL+"/api?mode=addfile"+auth, writer.FormDataContentType(), &form)
	if e != nil {
		t.Fatal(e)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	var result struct {
		Status bool     `json:"status"`
		IDs    []string `json:"nzo_ids"`
	}
	if e = json.Unmarshal(b, &result); e != nil || !result.Status || len(result.IDs) != 1 {
		t.Fatal(string(b), e)
	}
	a.Queue.Process(context.Background(), result.IDs[0])
	_, b = get("/api?mode=history" + auth)
	if !bytes.Contains(b, []byte("Completed")) {
		t.Fatal(string(b))
	}
	_, b = get("/api?mode=history&name=delete&value=" + result.IDs[0] + auth)
	if !bytes.Contains(b, []byte(`"status":true`)) {
		t.Fatal(string(b))
	}
	if !job(t, a, result.IDs[0]).Archived {
		t.Fatal("Sonarr cleanup did not archive job")
	}
}
func TestHTTPBodyLimitsAndSafeErrors(t *testing.T) {
	a, _, _ := fixture(t)
	server := httptest.NewServer(a)
	defer server.Close()
	resp, e := http.Post(server.URL+"/api?mode=addfile&apikey="+a.Config.APIKey, "application/x-www-form-urlencoded", strings.NewReader("name="+strings.Repeat("x", 2*1024*1024)))
	if e != nil {
		t.Fatal(e)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Contains(b, []byte("request body too large")) {
		t.Fatal(string(b))
	}
}

func TestPublicErrorOnlyExposesExplicitMessages(t *testing.T) {
	if got := publicError(errInvalidQuery); got != "invalid search query" {
		t.Fatal(got)
	}
	for _, err := range []error{
		errors.New("https://secret.invalid/token"),
		errors.New(errInvalidQuery.Error()),
		fmt.Errorf("upstream token: %w", errInvalidQuery),
	} {
		if got := publicError(err); got != "adapter request failed; upstream or state unavailable" {
			t.Fatalf("unexpected public message %q", got)
		}
	}
}

func TestConfigDefaultsAndValidation(t *testing.T) {
	t.Setenv("PREFERRED_HOSTS", "")
	t.Setenv("HOST_FALLBACK_ENABLED", "")
	t.Setenv("SERVER_DOWNLOADS_ENABLED", "")
	t.Setenv("SEASON_PACKS_ENABLED", "")
	for _, k := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "SONARR_API_KEY", "ADAPTER_API_KEY"} {
		t.Setenv(k, strings.Repeat("fixture-", 8))
		t.Setenv(k+"_FILE", "")
	}
	for _, k := range []string{"DOWNLOADS_ENABLED", "RSS_ENABLED", "RSS_SINCE", "LISTEN_ADDR", "PUBLIC_URL", "TMDB_ACCESS_TOKEN", "TMDB_ACCESS_TOKEN_FILE", "SONARR_URL", "RADARR_URL", "RADARR_API_KEY", "RADARR_API_KEY_FILE", "STATE_PATH", "DOWNLOAD_DIR"} {
		t.Setenv(k, "")
	}
	t.Setenv("SONARR_URL", "http://127.0.0.1:8989")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("Sonarr key reused for adapter")
	}
	t.Setenv("SONARR_API_KEY", "fixture-sonarr-key")
	c, e := LoadConfig()
	if e != nil || c.DownloadsEnabled || c.ServerDownloadsEnabled || c.SeasonPacksEnabled || c.HostFallbackEnabled || len(c.PreferredHosts) != 0 || c.RSSEnabled || c.Listen != "127.0.0.1:8486" {
		t.Fatal(c.Listen, e)
	}
	t.Setenv("SEASON_PACKS_ENABLED", "bad")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("invalid season pack setting accepted")
	}
	t.Setenv("SEASON_PACKS_ENABLED", "true")
	if cfg, err := LoadConfig(); err != nil || !cfg.SeasonPacksEnabled {
		t.Fatal("could not enable season packs", err)
	}
	t.Setenv("SONARR_URL", "")
	t.Setenv("SONARR_API_KEY", "")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("season packs without Sonarr")
	}
	t.Setenv("SEASON_PACKS_ENABLED", "")
	t.Setenv("SONARR_URL", "http://127.0.0.1:8989")
	t.Setenv("SONARR_API_KEY", "fixture-sonarr-key")
	t.Setenv("PREFERRED_HOSTS", "https://first.test")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("invalid host accepted")
	}
	t.Setenv("PREFERRED_HOSTS", "First.test, second")
	t.Setenv("HOST_FALLBACK_ENABLED", "bad")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("invalid fallback flag accepted")
	}
	t.Setenv("HOST_FALLBACK_ENABLED", "true")
	if cfg, err := LoadConfig(); err != nil || !cfg.HostFallbackEnabled || strings.Join(cfg.PreferredHosts, ",") != "first.test,second" || cfg.DownloadsEnabled {
		t.Fatal("unexpected host settings", err)
	}
	t.Setenv("SERVER_DOWNLOADS_ENABLED", "bad")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("invalid server download flag accepted")
	}
	t.Setenv("SERVER_DOWNLOADS_ENABLED", "true")
	if cfg, err := LoadConfig(); err != nil || !cfg.ServerDownloadsEnabled || cfg.DownloadsEnabled {
		t.Fatal("unexpected server download settings", err)
	}
	t.Setenv("RSS_ENABLED", "true")
	t.Setenv("RSS_SINCE", "2025-01-01")
	if _, e = LoadConfig(); e == nil {
		t.Fatal("timezone-less cutoff accepted")
	}
	t.Setenv("RSS_SINCE", "2025-01-01T00:00:00Z")
	if _, e = LoadConfig(); e != nil {
		t.Fatal(e)
	}
	t.Setenv("ADAPTER_API_KEY", "a-key-you-make-up-with-32-or-more-characters")
	if _, e = LoadConfig(); e == nil || !strings.Contains(e.Error(), "ADAPTER_API_KEY") {
		t.Fatal("accepted the public example key", e)
	}
	t.Setenv("ADAPTER_API_KEY", c.APIKey)
	t.Setenv("DOWNLOADS_ENABLED", "typo")
	if _, e = LoadConfig(); e == nil {
		t.Fatal("invalid boolean silently accepted")
	}
}
