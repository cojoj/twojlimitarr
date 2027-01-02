package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func transferRequest(a *App, method, path, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.Header.Set("X-Api-Key", key)
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	return w
}

func reportFor(t *testing.T, a *App, query string) transferReport {
	t.Helper()
	w := transferRequest(a, "GET", "/api/v1/transfers"+query, a.Config.APIKey)
	var r transferReport
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil || r.Daily == nil || r.Timezone != "Europe/Warsaw" {
		t.Fatalf("report: %d %s", w.Code, w.Body)
	}
	for _, s := range []string{testName, "SABnzbd_nzo_", "https://", a.Config.APIKey} {
		if strings.Contains(w.Body.String(), s) {
			t.Fatal("private details in report")
		}
	}
	return r
}

type accountFixture struct {
	*fakeProvider
	calls   atomic.Int32
	balance int64
	err     error
}

func (p *accountFixture) Balance(context.Context) (int64, error) {
	p.calls.Add(1)
	return p.balance, p.err
}

func TestTransferAPIAccess(t *testing.T) {
	a, p, _ := fixture(t)
	provider := &accountFixture{fakeProvider: p}
	a.Queue.provider = provider
	a.Config.SearchKey, a.Config.DownloadKey = "search", "download"
	for _, path := range []string{"/api/v1/balance", "/api/v1/transfers", attemptsPath} {
		for _, test := range []struct {
			method, key, query string
			code               int
		}{
			{"GET", "", "", 401}, {"GET", "wrong", "", 401},
			{"GET", "", "?apikey=" + a.Config.APIKey, 401},
			{"GET", "search", "", 403}, {"GET", "download", "", 403},
			{"POST", a.Config.APIKey, "", 405}, {"PUT", a.Config.APIKey, "", 405},
		} {
			w := transferRequest(a, test.method, path+test.query, test.key)
			if w.Code != test.code || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%s %s got %d want %d", test.method, path, w.Code, test.code)
			}
		}
	}
	for _, v := range []string{"", "0", "-1", "91", "7.0", "1&days=2", "x", "%zz", "1;days=2"} {
		w := transferRequest(a, "GET", "/api/v1/transfers?days="+v, a.Config.APIKey)
		if w.Code != 400 {
			t.Fatalf("invalid days %q: %d", v, w.Code)
		}
	}
	a.Config.DownloadsEnabled = false
	a.Queue.enabled = false
	r := reportFor(t, a, "?days=90")
	if len(r.Daily) != 0 || r.Budget != nil || r.Estimated != nil || provider.calls.Load() != 0 {
		t.Fatal("expected empty offline statistics")
	}
	if _, err := a.Store.db.Exec("DROP TABLE transfer_stats"); err != nil {
		t.Fatal(err)
	}
	w := transferRequest(a, "GET", "/api/v1/transfers", a.Config.APIKey)
	if w.Code != 503 || strings.Contains(w.Body.String(), "transfer_stats") {
		t.Fatal("state failure", w.Code, w.Body)
	}
}

func TestTransferAPIBalance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p, _ := fixture(t)
		provider := &accountFixture{fakeProvider: p, balance: 23 * gib}
		a.Queue.provider = provider
		a.Queue.limits.Reserve = gib
		get := func() *httptest.ResponseRecorder {
			return transferRequest(a, "GET", "/api/v1/balance", a.Config.APIKey)
		}
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				w := get()
				var b balanceReading
				if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &b) != nil || b.Bytes != 23*gib || !b.Checked.Equal(time.Now()) {
					t.Error("invalid balance response", w.Code, w.Body)
				}
			})
		}
		wg.Wait()
		if provider.calls.Load() != 1 || reportFor(t, a, "").Estimated != nil {
			t.Fatal("reporting modified reserve or repeated provider calls")
		}

		// The cached value would allow a paid download. A fresh check must reject it.
		provider.balance = 0
		id := addJob(t, a)
		a.Queue.Process(t.Context(), id)
		r := reportFor(t, a, "")
		if p.resolves.Load() != 0 || provider.calls.Load() != 2 || r.Estimated == nil || *r.Estimated != 0 || r.Reserve != gib {
			t.Fatal("reserve used cached balance")
		}
		time.Sleep(time.Minute)
		provider.err = errors.New("private upstream error")
		for range 2 {
			w := get()
			if w.Code != 502 || strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), "balance_bytes") || w.Header().Get("Retry-After") != "10" {
				t.Fatal("expected sanitized provider error", w.Code, w.Body)
			}
		}
		if provider.calls.Load() != 3 {
			t.Fatal("repeated failed request")
		}
		time.Sleep(10 * time.Second)
		provider.err = nil
		w := get()
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"balance_bytes":0`) {
			t.Fatal("zero balance", w.Code, w.Body)
		}
	})
}

func TestTransferAPIStandardBalanceOnly(t *testing.T) {
	a, _, _ := fixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			fmt.Fprint(w, `{"logged":true,"authtoken":"fixture"}`)
		case "/account":
			fmt.Fprint(w, `{"account":{"transfer_left_gb":"1.25","bonus_left_gb":"50","premium_left_gb":"10","email":"private"}}`)
		default:
			t.Error("unexpected provider path", r.URL.Path)
		}
	}))
	defer server.Close()
	p := newTestAPI("fixture", "fixture")
	p.base = server.URL + "/"
	a.Queue.provider = p
	w := transferRequest(a, "GET", "/api/v1/balance", a.Config.APIKey)
	var got map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got) != 2 || got["balance_bytes"] != float64(5*gib/4) || got["checked_at"] == nil {
		t.Fatal(w.Code, w.Body)
	}
}

type slowAccount struct {
	*fakeProvider
	started, release chan struct{}
	calls            atomic.Int32
}

func (p *slowAccount) Balance(ctx context.Context) (int64, error) {
	if p.calls.Add(1) == 1 {
		close(p.started)
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-p.release:
		}
	}
	return gib, nil
}

func TestBalanceBurstLeavesQueueAvailable(t *testing.T) {
	a, p, _ := fixture(t)
	provider := &slowAccount{fakeProvider: p, started: make(chan struct{}), release: make(chan struct{})}
	a.Queue.provider = provider
	const slots = 32
	done := make(chan int, slots+1)
	for range slots + 1 {
		go func() { done <- transferRequest(a, "GET", "/api/v1/balance", a.Config.APIKey).Code }()
	}
	<-provider.started
	// One excess caller is rejected while all admitted reads await the provider.
	if status := <-done; status != 429 {
		t.Errorf("excess poll returned %d", status)
	}
	for _, path := range []string{"/api?mode=queue&output=json", "/api/v1/transfers", "/health"} {
		if w := transferRequest(a, "GET", path, a.Config.APIKey); w.Code != 200 {
			t.Errorf("%s unavailable during polling: %d", path, w.Code)
		}
	}
	close(provider.release)
	for range slots {
		if status := <-done; status != 200 {
			t.Errorf("balance returned %d", status)
		}
	}
	if provider.calls.Load() != 1 {
		t.Fatal("balance poll burst repeated the provider request")
	}
}

func TestBalanceCancelledRefresh(t *testing.T) {
	a, p, _ := fixture(t)
	provider := &slowAccount{fakeProvider: p, started: make(chan struct{}), release: make(chan struct{})}
	a.Queue.provider = provider
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "GET", "/api/v1/balance", nil)
	req.Header.Set("X-Api-Key", a.Config.APIKey)
	done := make(chan struct{})
	go func() { defer close(done); a.ServeHTTP(httptest.NewRecorder(), req) }()
	<-provider.started
	cancel()
	<-done
	for range 2 {
		w := transferRequest(a, "GET", "/api/v1/balance", a.Config.APIKey)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"balance_bytes":1073741824`) {
			t.Fatal("cancelled refresh affected another client", w.Code, w.Body)
		}
	}
	if provider.calls.Load() != 2 {
		t.Fatal("expected cancelled call and one successful refresh")
	}
}

func TestBalanceCancelledWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, p, _ := fixture(t)
		provider := &slowAccount{fakeProvider: p, started: make(chan struct{}), release: make(chan struct{})}
		a.Queue.provider = provider
		first := make(chan int, 1)
		go func() { first <- transferRequest(a, "GET", balancePath, a.Config.APIKey).Code }()
		<-provider.started
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, "GET", balancePath, nil)
		req.Header.Set("X-Api-Key", a.Config.APIKey)
		done := make(chan struct{})
		go func() { defer close(done); a.ServeHTTP(httptest.NewRecorder(), req) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Error("disconnected waiter still blocked on balance refresh")
		}
		close(provider.release)
		if <-first != 200 || transferRequest(a, "GET", balancePath, a.Config.APIKey).Code != 200 || provider.calls.Load() != 1 {
			t.Error("waiter disrupted the shared refresh")
		}
	})
}
