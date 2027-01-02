package adapter

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"fetchbay/internal/connector"
	"fetchbay/internal/connectors/twojlimit"
)

func testHits(rows []SearchRow) []connector.Hit {
	hits := make([]connector.Hit, len(rows))
	for i, r := range rows {
		hits[i] = connector.Hit{Name: r.Filename, Bytes: r.Size, Ref: r.URL, Host: r.Host}
	}
	return hits
}

func (p *fakeProvider) Test(context.Context) error { return p.err }
func (*fakeProvider) AllowedHosts() []string       { return twojlimit.Hosts() }

func expireResults(r *connector.Registry) {
	// A connection test drops cached results without resetting the search budget.
	_ = r.Test(context.Background(), ownerID)
}

func testRegistry(p connector.Client) *connector.Registry {
	r := new(connector.Registry)
	if err := r.Add(ownerID, "TwójLimit", p); err != nil {
		panic(err)
	}
	return r
}

func newTestApp(c Config, s *Store, p connector.Client, cat Catalog, q *Queue) *App {
	c.Accounts = testRegistry(p)
	return NewApp(c, s, cat, q)
}

// Inject the wire transport and clock, keeping login state private to the client.
type testAPI struct {
	transferAccount
	transport  http.RoundTripper
	Webhooks   *Webhooks
	base       string
	advance    time.Duration
	firstLogin bool
}

func newTestAPI(user, password string) *testAPI {
	p := new(testAPI)
	p.Client = twojlimit.New(user, password, twojlimit.Options{
		Version: Version, Transport: p,
		Now: func() time.Time { return time.Now().Add(p.advance) },
	})
	p.Notify = func(event, message string) { p.Webhooks.authentication(event, message) }
	return p
}

func (p *testAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	if p.firstLogin && r.URL.Path == "/api/rest/login" {
		p.firstLogin = false
		return responseFor([]byte(`{"logged":true,"authtoken":"session"}`), 200, nil), nil
	}
	if p.base != "" {
		local := r.Clone(r.Context())
		local.URL, _ = url.Parse(p.base + strings.TrimPrefix(r.URL.Path, "/api/rest/"))
		return http.DefaultTransport.RoundTrip(local)
	}
	return p.transport.RoundTrip(r)
}

func (p *testAPI) expiredLogin(t *testing.T) {
	t.Helper()
	p.firstLogin = true
	p.transport = roundTrip(func(*http.Request) (*http.Response, error) {
		return responseFor([]byte(`{"account":{"transfer_left_gb":"1"}}`), 200, nil), nil
	})
	if err := p.Test(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.advance += 21 * time.Minute
}

type alternateHost struct{ *fakeProvider }

func (alternateHost) AllowedHosts() []string { return []string{"fixture.example"} }

func TestDownloadHostsFollowConnector(t *testing.T) {
	a, p, _ := fixture(t)
	q, err := NewQueue(a.Store, alternateHost{p}, nil, t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	for _, tc := range []struct {
		address string
		allowed bool
	}{
		{"https://cdn.fixture.example/file", true},
		{"https://direct.twojlimit.pl/file", false},
		{"https://fixture.example.other.test/file", false},
	} {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.address, nil)
		if err != nil {
			t.Fatal(err)
		}
		if (q.hosts.validate(tc.address) == nil) != tc.allowed || (q.client.CheckRedirect(r, nil) == nil) != tc.allowed {
			t.Fatal(tc.address)
		}
	}
}

func TestFreshConnectorRegistration(t *testing.T) {
	a, _, _ := fixture(t)
	var third discoveryOnly
	defs := []connector.Definition{{ID: "third", Label: "Third", Fields: []string{"token"}, Open: func(c connector.Credentials) connector.Client {
		if len(c) != 1 || c["token"] != "synthetic" {
			t.Fatal("wrong credential scope")
		}
		return &third
	}}}
	r, err := connector.Open(defs, func(id, field string) (string, error) {
		if id != "third" || field != "token" {
			t.Fatal(id, field)
		}
		return "synthetic", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Accounts: r, APIKey: a.Config.APIKey}
	q, err := NewQueue(a.Store, cfg.Delivery(nil), nil, t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	a = NewApp(cfg, a.Store, nil, q)
	workspaceRequest(t, a, testsPath, `{"account":"third-default"}`, cfg.APIKey, 200)
	body := workspaceRequest(t, a, searchPath, `{"query":"Example"}`, cfg.APIKey, 200)
	if !strings.Contains(body, "third-default") || !strings.Contains(body, "Search only") || third.calls != 1 || q.enabled {
		t.Fatal("new registration failed", body)
	}
	if rows, err := a.Search(t.Context(), url.Values{"q": {"Example"}}); err != nil || len(rows) != 0 || third.calls != 1 {
		t.Fatal("new connector used by Arr", err)
	}
}
