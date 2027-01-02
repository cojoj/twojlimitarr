package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthProbe(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		code    int
		body    string
		healthy bool
	}{
		{"healthy", 200, `{"status":"ok"}`, true},
		{"degraded", 503, `{"status":"degraded"}`, false},
		{"wrong-status", 200, `{"status":"degraded"}`, false},
		{"invalid-response", 200, `not json`, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(scenario.code)
				fmt.Fprint(w, scenario.body)
			}))
			defer server.Close()
			if err := probeHealth(server.URL); (err == nil) != scenario.healthy {
				t.Fatalf("health result: %v", err)
			}
		})
	}
}
func TestHealthCheckUsesListenPortWithoutCredentials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Error(r.URL.Path)
		}
		fmt.Fprint(w, `{"status":"ok"}`)
	}))
	defer server.Close()
	t.Setenv("LISTEN_ADDR", server.Listener.Addr().String())
	if err := healthCheck(); err != nil {
		t.Fatal(err)
	}
}
