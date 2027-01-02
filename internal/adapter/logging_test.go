package adapter

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"
)

func TestLogsExplainFailuresWithoutSecrets(t *testing.T) {
	logs := captureDiscoveryLogs(t)
	a, _, _ := fixture(t)

	// The provider's own reason is logged, minus anything that echoes the account.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"logged":false,"error":"no transfer left for fixture-user / fixture p@ss or fixture+p%40ss at https://direct.twojlimit.pl/signed-secret?t=1\nforged line"}`)
	}))
	defer srv.Close()
	provider := newTestAPI("fixture-user", "fixture p@ss")
	provider.DetailedLogs = true
	provider.base = srv.URL + "/"
	if _, e := provider.Search(context.Background(), "test"); e == nil {
		t.Fatal("rejected login accepted")
	}

	// API failures name the operation and cause, never the query string.
	server := httptest.NewServer(a)
	defer server.Close()
	for _, path := range []string{"/newznab/api?t=unsupported&apikey=" + a.Config.APIKey, "/api?mode=queue&apikey=wrong-key-attempt", "/api%0Aforged-path"} {
		resp, e := http.Get(server.URL + path)
		if e != nil {
			t.Fatal(e)
		}
		resp.Body.Close()
	}

	// A failed transfer is explained with fixed wording; raw client errors can quote the signed URL.
	id := addJob(t, a)
	attempts := 0
	a.Queue.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		attempts++
		if attempts == 1 {
			return nil, fmt.Errorf("failed to parse Location header %q", "https://direct.twojlimit.pl/signed-secret")
		}
		return nil, &url.Error{Op: "Get", URL: "https://direct.twojlimit.pl/signed-secret", Err: syscall.ECONNRESET}
	})}
	a.Queue.Process(context.Background(), id)

	out := logs.String()
	for _, want := range []string{"no transfer left", "login rejected", "unsupported Newznab operation", "wrong or missing API key", "queued", "transport error", "connection reset", id + " failed"} {
		if !strings.Contains(out, want) {
			t.Errorf("log does not mention %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{"fixture p@ss", "p%40ss", "fixture-user", a.Config.APIKey, "wrong-key-attempt", "signed-secret", "apikey=", "\nforged line", "\nforged-path"} {
		if strings.Contains(out, secret) {
			t.Errorf("log leaks %q:\n%s", secret, out)
		}
	}
}
