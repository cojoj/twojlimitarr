package adapter

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

type discoveryLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *discoveryLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *discoveryLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type retryCatalog struct {
	*fakeCatalog
	mu      sync.Mutex
	failure error
}

func (c *retryCatalog) setError(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failure = err
}

func (c *retryCatalog) Candidates(ctx context.Context, since, now time.Time, profiles qualityProfiles) ([]Candidate, []Series, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failure != nil {
		return nil, nil, c.failure
	}
	return c.fakeCatalog.Candidates(ctx, since, now, profiles)
}

func captureDiscoveryLogs(t *testing.T) *discoveryLogBuffer {
	t.Helper()
	var out discoveryLogBuffer
	previous := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &out
}

func TestDiscoveryStartupRetryAndRecovery(t *testing.T) {
	logs := captureDiscoveryLogs(t)
	synctest.Test(t, func(t *testing.T) {
		a, p, c := fixture(t)
		catalog := &retryCatalog{fakeCatalog: c}
		catalog.setError(errors.New("http://private.test/?apikey=secret-token"))
		a.Catalog = catalog
		d := NewDiscovery(a, time.Now().Add(-time.Hour))
		a.Discovery = d
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go d.Run(ctx)
		synctest.Wait()
		if h, ok := d.Health(); ok || h["ready"] != false || h["error"] != "sonarr catalog: operation failed" {
			t.Fatalf("startup failure health: %v", h)
		}
		for _, delay := range []time.Duration{10, 20, 40, 60, 60} {
			before := strings.Count(logs.String(), "discovery refresh failed")
			time.Sleep(delay*time.Second - time.Nanosecond)
			synctest.Wait()
			if strings.Count(logs.String(), "discovery refresh failed") != before {
				t.Fatal("catalog retry ran early")
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			if strings.Count(logs.String(), "discovery refresh failed") != before+1 {
				t.Fatalf("missing retry after %s", delay*time.Second)
			}
		}
		catalog.setError(nil)
		time.Sleep(time.Minute)
		synctest.Wait()
		if h, ok := d.Health(); !ok || h["ready"] != true || h["error"] != "" {
			t.Fatalf("recovery health: %v", h)
		}
		if !strings.Contains(logs.String(), "discovery refresh recovered") || strings.Contains(logs.String(), "secret-token") || strings.Contains(logs.String(), "private.test") {
			t.Fatalf("unsafe or missing recovery log: %s", logs.String())
		}
		// After recovery, the next catalog read returns to the ordinary interval.
		catalog.setError(errors.New("upstream request failed"))
		time.Sleep(15*time.Minute - time.Nanosecond)
		synctest.Wait()
		if _, ok := d.Health(); !ok {
			t.Fatal("normal polling interval was shortened")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if !strings.Contains(logs.String(), "sonarr catalog: upstream request failed; retry in 10s") {
			t.Fatal("retry backoff did not reset after recovery")
		}
		if p.searches.Load() != 0 || p.resolves.Load() != 0 {
			t.Fatal("catalog retries contacted provider")
		}
		cancel()
		synctest.Wait()
		before := logs.String()
		time.Sleep(time.Minute)
		synctest.Wait()
		if logs.String() != before {
			t.Fatal("discovery continued after cancellation")
		}
	})
}

func TestDiscoverySearchFailureKeepsPollingInterval(t *testing.T) {
	logs := captureDiscoveryLogs(t)
	synctest.Test(t, func(t *testing.T) {
		a, p, c := fixture(t)
		c.candidates = []Candidate{{Source: Source{SeriesID: 1, Season: 1, Episode: 2}, show: c.shows[0]}}
		p.err = errors.New("provider response contains secret-token")
		d := NewDiscovery(a, time.Now().Add(-time.Hour))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go d.Run(ctx)
		synctest.Wait()
		if p.searches.Load() != 1 || !strings.Contains(logs.String(), "episode search: operation failed; retry in 15m0s") {
			t.Fatalf("search failure: %s", logs.String())
		}
		if strings.Contains(logs.String(), "secret-token") {
			t.Fatal("provider error leaked to logs")
		}
		time.Sleep(15*time.Minute - time.Nanosecond)
		synctest.Wait()
		if _, ok := d.Health(); ok || p.searches.Load() != 1 {
			t.Fatal("provider failure retried early")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if p.searches.Load() != 1 || p.resolves.Load() != 0 {
			t.Fatal("per-episode cooldown or download safety changed")
		}
		if _, ok := d.Health(); !ok {
			t.Fatal("scheduled refresh did not run")
		}
	})
}

func TestDiscoveryHTTPFailureDiagnostics(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("secret-response-body"))
	}))
	defer server.Close()
	a, _, _ := fixture(t)
	a.Catalog = NewSonarr(server.URL, "secret-api-key")
	d := NewDiscovery(a, time.Now().Add(-time.Hour))
	err := d.Refresh(context.Background(), time.Now())
	if err == nil || err.Error() != "sonarr catalog: upstream returned HTTP 401" {
		t.Fatalf("unexpected diagnostic: %v", err)
	}
	h, ok := d.Health()
	if ok || h["error"] != err.Error() {
		t.Fatalf("failure not reported in health: %v", h)
	}
}

func TestDiscoveryTransportFailureDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"refused", syscall.ECONNREFUSED, "upstream connection refused"},
		{"timeout", context.DeadlineExceeded, "upstream request timed out"},
		{"dns", &net.DNSError{Name: "secret-host", Err: "secret-details", IsNotFound: true}, "upstream DNS lookup failed"},
		{"unknown", errors.New("secret-transport-details"), "upstream request failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := fixture(t)
			catalog := NewSonarr("http://secret-host", "secret-key")
			catalog.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return nil, tc.err })
			a.Catalog = catalog
			d := NewDiscovery(a, time.Now().Add(-time.Hour))
			err := d.Refresh(context.Background(), time.Now())
			if err == nil || err.Error() != "sonarr catalog: "+tc.want {
				t.Fatalf("unexpected transport diagnostic: %v", err)
			}
		})
	}
}

func TestDiscoveryStateFailureKeepsPollingInterval(t *testing.T) {
	logs := captureDiscoveryLogs(t)
	synctest.Test(t, func(t *testing.T) {
		a, p, _ := fixture(t)
		a.Store.Close()
		d := NewDiscovery(a, time.Now().Add(-time.Hour))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go d.Run(ctx)
		synctest.Wait()
		if !strings.Contains(logs.String(), "state checks: operation failed; retry in 15m0s") {
			t.Fatalf("state failure: %s", logs.String())
		}
		time.Sleep(15*time.Minute - time.Nanosecond)
		synctest.Wait()
		if strings.Count(logs.String(), "discovery refresh failed") != 1 {
			t.Fatal("state failure retried early")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if strings.Count(logs.String(), "discovery refresh failed") != 2 || p.searches.Load() != 0 {
			t.Fatal("state failure retry interval or provider isolation changed")
		}
	})
}
