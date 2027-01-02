package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fetchbay/internal/connector"
)

type discoveryOnly struct {
	err   error
	calls int
}

func (p *discoveryOnly) Test(context.Context) error { return p.err }
func (p *discoveryOnly) Search(context.Context, string) ([]connector.Hit, error) {
	p.calls++
	return []connector.Hit{{Name: "Example.mkv", Bytes: 4352, Host: "sample", Approximate: true, Ref: "sensitive-ref"}}, p.err
}

type testBackend struct {
	*fakeProvider
	cost *int64
}

func (p *testBackend) Check(context.Context, Source) (FileQuote, error) {
	return FileQuote{Charge: p.cost, Hash: "sensitive-hash"}, nil
}

func (p *testBackend) Preview(ctx context.Context, h connector.Hit) (connector.Quote, error) {
	return p.Check(ctx, Source{})
}

func workspaceFixture(t *testing.T) (*App, *testBackend, *discoveryOnly) {
	t.Helper()
	a, f, _ := fixture(t)
	f.rows = []SearchRow{{Filename: "Example.mkv", Size: int64(len(testData)), URL: "https://files.example.test/private-reference", Host: "example"}}
	cost := int64(32)
	p := &testBackend{f, &cost}
	a.Queue.provider = p
	a.Queue.catalog = nil
	a.Catalog = nil
	r := new(connector.Registry)
	other := new(discoveryOnly)
	if err := r.Add("xt7-default", "XT7", other); err != nil {
		t.Fatal(err)
	}
	if err := r.Add(ownerID, "TwójLimit", p); err != nil {
		t.Fatal(err)
	}
	a.Config.Accounts = r
	return a, p, other
}

func workspaceRequest(t *testing.T, a *App, path, body, key string, code int) string {
	t.Helper()
	method := "GET"
	if body != "" {
		method = "POST"
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("X-Api-Key", key)
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	if w.Code != code {
		t.Fatalf("%s: got %d, want %d", path, w.Code, code)
	}
	for _, private := range []string{"private-reference", "sensitive-ref", "sensitive-hash", a.Config.APIKey} {
		if strings.Contains(w.Body.String(), private) {
			t.Fatal("sensitive value exposed")
		}
	}
	return w.Body.String()
}

func TestWorkspaceAccounts(t *testing.T) {
	for _, key := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "XT7_USERNAME", "XT7_PASSWORD", "ADAPTER_API_KEY", "SONARR_URL", "RADARR_URL", "RSS_ENABLED", "DOWNLOADS_ENABLED"} {
		t.Setenv(key, "")
		t.Setenv(key+"_FILE", "")
	}
	t.Setenv("ADAPTER_API_KEY", strings.Repeat("a", 32))
	if _, err := LoadConfig(); err == nil {
		t.Fatal("no accounts")
	}
	t.Setenv("XT7_USERNAME", "fixture")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("partial account")
	}
	file := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(file, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XT7_PASSWORD_FILE", file)
	t.Setenv("DOWNLOADS_ENABLED", "true")
	c, err := LoadConfig()
	if err != nil || c.Delivery(nil) != nil || c.DownloadsEnabled || len(c.Accounts.Accounts()) != 1 {
		t.Fatal("XT7 only", err)
	}
	t.Setenv("XT7_PASSWORD", "duplicate")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("duplicate credential sources")
	}
	t.Setenv("XT7_PASSWORD", "")
	t.Setenv("TWOJLIMIT_USERNAME", "fixture")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("partial TwójLimit account")
	}
	t.Setenv("TWOJLIMIT_PASSWORD", "synthetic")
	c, err = LoadConfig()
	if err != nil || c.Delivery(nil) == nil || !c.DownloadsEnabled || len(c.Accounts.Accounts()) != 2 {
		t.Fatal("combined install", err)
	}
	if c.Accounts.Get(ownerID).Client != c.Delivery(nil).(transferAccount).Client {
		t.Fatal("detached delivery session")
	}
}

func TestWorkspaceDiscoveryIsolation(t *testing.T) {
	a, p, other := workspaceFixture(t)
	key := a.Config.APIKey
	a.Config.SearchKey = "search-only"
	workspaceRequest(t, a, accountsPath+"?apikey="+key, "", "", 401)
	workspaceRequest(t, a, queuePath, "", a.Config.SearchKey, 403)
	workspaceRequest(t, a, testsPath, `{"account":"xt7-default"}`, key, 200)
	workspaceRequest(t, a, searchPath, `{"query":"   "}`, key, 400)
	workspaceRequest(t, a, searchPath, `{"query":"q","accounts":["missing"]}`, key, 400)
	workspaceRequest(t, a, previewPath, `{"account":"xt7-default","id":"anything"}`, key, 409)
	body := workspaceRequest(t, a, searchPath, `{"query":"Example"}`, key, 200)
	var b []batch
	if json.Unmarshal([]byte(body), &b) != nil || len(b) != 2 || len(b[0].Offers) != 1 || len(b[1].Offers) != 1 {
		t.Fatal(body)
	}
	if b[0].Offers[0].ID != "" || b[0].Offers[0].Reason != "Search only" || b[1].Offers[0].ID == "" {
		t.Fatal(body)
	}
	var count int
	if err := a.Store.db.QueryRow("SELECT count(*) FROM sources").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	rows, err := a.Search(t.Context(), url.Values{"t": {"search"}, "q": {"Example"}})
	if err != nil || len(rows) != 1 || rows[0].ID != b[1].Offers[0].ID || other.calls != 1 || p.searches.Load() != 1 {
		t.Fatal("wrong feed/account or duplicate upstream search", err)
	}
	other.err = connector.ErrLogin
	batches, err := a.findAll(t.Context(), "example mkv", nil)
	if err != nil || batches[0].Error == "" || len(batches[1].Offers) != 1 {
		t.Fatal("lost partial results", err)
	}
	p.err = errors.New("private-reference")
	other.err = nil
	body = workspaceRequest(t, a, searchPath, `{"query":"EXAMPLE"}`, key, 200)
	if !strings.Contains(body, "provider unavailable") || !strings.Contains(body, "Search only") {
		t.Fatal(body)
	}
	if p.resolves.Load() != 0 {
		t.Fatal("search triggered transfer")
	}
}

func TestWorkspacePreviewAndAdmission(t *testing.T) {
	a, p, _ := workspaceFixture(t)
	key := a.Config.APIKey
	b, err := a.findAll(t.Context(), "Example", []string{ownerID})
	if err != nil {
		t.Fatal(err)
	}
	id := b[0].Offers[0].ID
	p.cost = nil
	if _, err = a.previewOffer(t.Context(), ownerID, id); err == nil {
		t.Fatal("unknown cost accepted")
	}
	p.cost = new(int64)
	body := workspaceRequest(t, a, previewPath, `{"account":"twojlimit-default","id":"`+id+`"}`, key, 200)
	var offer preview
	if json.Unmarshal([]byte(body), &offer) != nil || offer.Cost != 0 {
		t.Fatal("invalid free quote")
	}
	for _, change := range []func(*preview){
		func(p *preview) { p.Account = "xt7-default" },
		func(p *preview) { p.ID = strings.Repeat("a", 64) },
		func(p *preview) { p.Cost = 123 },
		func(p *preview) { p.Expires = time.Now().Unix() - 1; p.Signature = a.signPreview(*p) },
	} {
		changed := offer
		change(&changed)
		if _, err = a.enqueue(t.Context(), changed); err == nil {
			t.Fatal("invalid preview admitted")
		}
	}
	if jobs, err := a.Store.Jobs(); err != nil || len(jobs) != 0 || p.resolves.Load() != 0 {
		t.Fatal("preview or invalid request created a job")
	}
	var res map[string]string
	if json.Unmarshal([]byte(workspaceRequest(t, a, queuePath, body, key, 200)), &res) != nil {
		t.Fatal("invalid queue response")
	}
	job := res["job_id"]
	ticket, err := a.Ticket(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Sab(t.Context(), url.Values{"mode": {"addfile"}}, ticket); err != nil {
		t.Fatal(err)
	}
	if jobs, err := a.Store.Jobs(); err != nil || len(jobs) != 1 || jobs[0].ID != job {
		t.Fatal("duplicate admission")
	}
	reopenStore(t, a)
	*p.cost = 90
	a.Queue.Process(t.Context(), job)
	j, err := a.Store.Job(job)
	if err != nil || !j.needsApproval() || p.resolves.Load() != 0 {
		t.Fatal("increased price escaped ceiling", err, j.Status, j.Error)
	}
	if !strings.Contains(workspaceRequest(t, a, queuePath, "", key, 200), job) {
		t.Fatal("job missing")
	}
}

func TestWorkspaceWithoutOwner(t *testing.T) {
	a, p, other := workspaceFixture(t)
	rows, err := a.findAll(t.Context(), "Example", []string{ownerID})
	if err != nil {
		t.Fatal(err)
	}
	id := rows[0].Offers[0].ID
	ticket, err := a.Ticket(id)
	if err != nil {
		t.Fatal(err)
	}
	job, err := a.Queue.Add(t.Context(), id, false, "")
	if err != nil {
		t.Fatal(err)
	}
	reg := new(connector.Registry)
	if err = reg.Add("xt7-default", "XT7", other); err != nil {
		t.Fatal(err)
	}
	q, err := NewQueue(a.Store, nil, nil, t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	a = NewApp(Config{Accounts: reg, APIKey: a.Config.APIKey}, a.Store, nil, q)
	if _, err := a.Sab(t.Context(), url.Values{"mode": {"addfile"}}, ticket); err != ErrDisabled {
		t.Fatal(err)
	}
	if q.Process(t.Context(), job) {
		t.Fatal("started old job")
	}
	if rows, err := a.Search(t.Context(), url.Values{"q": {"q"}}); err != nil || len(rows) != 0 || other.calls != 0 {
		t.Fatal("unattended discovery")
	}
	if _, _, err := a.newznab(t.Context(), url.Values{"t": {"get"}, "id": {id}}, false); err == nil {
		t.Fatal("issued old ticket")
	}
	workspaceRequest(t, a, balancePath, "", a.Config.APIKey, 409)
	if !strings.Contains(workspaceRequest(t, a, queuePath, "", a.Config.APIKey, 200), "Paused") || p.resolves.Load() != 0 {
		t.Fatal("old work reassigned")
	}
}

func TestWorkspaceConfirmedTransfer(t *testing.T) {
	a, p, _ := workspaceFixture(t)
	rows, err := a.findAll(t.Context(), "Example", []string{ownerID})
	if err != nil || len(rows) != 1 || len(rows[0].Offers) != 1 {
		t.Fatal(rows, err)
	}
	quote, err := a.previewOffer(t.Context(), ownerID, rows[0].Offers[0].ID)
	if err != nil || quote.Cost != 32 || p.resolves.Load() != 0 {
		t.Fatal("bad preview", err)
	}
	id, err := a.enqueue(t.Context(), quote)
	if err != nil {
		t.Fatal(err)
	}
	a.Queue.Process(t.Context(), id)
	j, err := a.Store.Job(id)
	if err != nil || j.Status != "Completed" || p.resolves.Load() != 1 {
		t.Fatal("transfer", j.Status, j.Error, err)
	}
}

func TestWorkspaceEpisodeSearch(t *testing.T) {
	a, p, _ := workspaceFixture(t)
	p.rows = nil
	for i, name := range []string{"Ranczo.S1E1.mkv", "Ranczo.Duttonów.S01E01.mkv", "Ranczo.S01E02.mkv", "Ranczo.E01.mkv", "Ranczo.S02E01.mkv", "Ranczo.S01E01.part01.rar"} {
		p.rows = append(p.rows, SearchRow{Filename: name, URL: "https://files.example.test/" + string(rune('a'+i)), Size: 1024})
	}
	for query, n := range map[string]int{"Ranczo S01E01": 2, "Ranczo S01E01 1080p": 0, "Ranczo E01": 4, "Ranczo": 6, "Ranczo Duttonow S01E01": 1} {
		b, err := a.findAll(t.Context(), query, []string{ownerID})
		if err != nil || len(b) != 1 || len(b[0].Offers) != n {
			t.Errorf("%s: %+v %v", query, b, err)
			continue
		}
		for _, o := range b[0].Offers {
			if strings.HasSuffix(o.Name, ".rar") && o.ID != "" {
				t.Fatal("offered a single volume")
			}
		}
	}
}

func TestWorkspaceForeignDownloaderAndManualLimits(t *testing.T) {
	a, p, _ := workspaceFixture(t)
	other := &testBackend{&fakeProvider{rows: p.rows}, p.cost}
	if err := a.Config.Accounts.Add("third-default", "Another downloader", other); err != nil {
		t.Fatal(err)
	}
	results, err := a.findAll(t.Context(), "Example", nil)
	if err != nil || len(results) != 3 || len(results[2].Offers) != 1 || results[2].Account.Delivery || results[2].Account.Balance || results[2].Offers[0].ID != "" {
		t.Fatal(results, err)
	}
	id := results[1].Offers[0].ID
	if _, err := a.previewOffer(t.Context(), "third-default", id); err != ErrDisabled {
		t.Fatal("another connector could pay", err)
	}
	quote, err := a.previewOffer(t.Context(), ownerID, id)
	if err != nil {
		t.Fatal(err)
	}
	a.Queue.maxFileBytes = 1
	if _, err := a.previewOffer(t.Context(), ownerID, id); err == nil {
		t.Fatal("size limit ignored")
	}
	if _, err := a.enqueue(t.Context(), quote); err == nil {
		t.Fatal("size limit lost between preview and submit")
	}
	a.Queue.maxFileBytes = 0
	part, err := a.Store.SaveSource(Source{Filename: "Example.part01.rar", Size: 50, URL: "https://files.example.test/archive"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.previewOffer(t.Context(), ownerID, part.ID); err == nil {
		t.Fatal("manually offered an archive volume")
	}
	if p.resolves.Load() != 0 || other.resolves.Load() != 0 {
		t.Fatal("unexpected transfer")
	}
}

func TestBrowserAndSABRace(t *testing.T) {
	a, p, _ := workspaceFixture(t)
	batches, err := a.findAll(t.Context(), "Example", []string{ownerID})
	if err != nil {
		t.Fatal(err)
	}
	id := batches[0].Offers[0].ID
	quote, err := a.previewOffer(t.Context(), ownerID, id)
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := a.Ticket(id)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	done := make(chan error, 2)
	go func() { <-start; _, err := a.enqueue(t.Context(), quote); done <- err }()
	go func() { <-start; _, err := a.Sab(t.Context(), url.Values{"mode": {"addfile"}}, ticket); done <- err }()
	close(start)
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	jobs, err := a.Store.Jobs()
	if err != nil || len(jobs) != 1 {
		t.Fatal("duplicate job", err, len(jobs))
	}
	a.Queue.Process(t.Context(), jobs[0].ID)
	if p.resolves.Load() != 1 {
		t.Fatal("expected exactly one transfer")
	}
}

func TestWorkspaceFiltersLooseSuggestions(t *testing.T) {
	a, p, _ := workspaceFixture(t)
	p.rows = []SearchRow{
		{Filename: "Intel.tutorial.mp4", URL: "https://files.example.test/1", Size: 100},
		{Filename: "Sintel.Żółty.1080p.mkv", URL: "https://files.example.test/2", Size: 200},
		{Filename: "Sin.Tel.720p.mkv", URL: "https://files.example.test/3", Size: 300},
	}
	rows, err := a.findAll(t.Context(), "zolty sintel", nil)
	if err != nil || len(rows) != 2 || len(rows[0].Offers) != 0 || len(rows[1].Offers) != 1 || rows[1].Offers[0].Size != 200 {
		t.Fatal(rows, err)
	}
	var count int
	if err := a.Store.db.QueryRow("SELECT count(*) FROM sources").Scan(&count); err != nil || count != 1 {
		t.Fatal("unrelated suggestion was persisted", count, err)
	}
	if _, err := a.findAll(t.Context(), "---", nil); err == nil {
		t.Fatal("empty normalized query accepted")
	}
}
