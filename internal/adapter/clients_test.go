package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTwojLimitAPIContract(t *testing.T) {
	for _, shape := range []string{"array", "object"} {
		t.Run(shape, func(t *testing.T) {
			var logins, checks, downloads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("User-Agent") != "TwojLimitarr/"+Version {
					t.Error("wrong client identity")
				}
				if r.Method != "POST" {
					t.Error("API must use POST")
				}
				r.ParseForm()
				w.Header().Set("Content-Type", "application/json")
				if r.Form.Get("device") != "twojlimitarr" || r.Form.Get("version") != "704" {
					t.Error("compatibility parameters missing")
				}
				if r.URL.Path == "/login" {
					logins.Add(1)
					if r.Form.Get("login") != "fixture-user" || r.Form.Get("password") != "fixture-password" {
						t.Error("login fields missing")
					}
					fmt.Fprint(w, `{"logged":true,"authtoken":"fixture-session"}`)
					return
				}
				if r.Form.Get("authtoken") != "fixture-session" {
					t.Error("session token missing")
				}
				switch r.URL.Path {
				case "/search":
					if r.Form.Get("keyword") != "Przykladowy Serial PL S01E02" || r.Form.Get("display") != "100" || r.Form.Get("mode") != "qnap" {
						t.Error("wrong search contract")
					}
					row := map[string]any{"filename_long": testName, "filesize_bytes": fmt.Sprint(len(testData)), "hosting": "fixture", "url_encoded": url.PathEscape("https://files.example.test/a+b")}
					var rows any = []any{row}
					if shape == "object" {
						rows = map[string]any{"0": row}
					}
					json.NewEncoder(w).Encode(map[string]any{"search": map[string]any{"search_result": rows}})
				case "/files/check":
					checks.Add(1)
					if r.Form.Get("url") != "https://files.example.test/a+b" {
						t.Error("wrong source URL")
					}
					json.NewEncoder(w).Encode(map[string]any{"file": map[string]any{"filename_full": testName, "hash": "fixture-hash"}})
				case "/files/download":
					downloads.Add(1)
					if r.Form.Get("hash") != "fixture-hash" {
						t.Error("wrong file hash")
					}
					fmt.Fprint(w, `{"file":{"url":"https://direct.twojlimit.pl/fixture-signed"}}`)
				default:
					t.Error(r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()
			p := NewTwojLimit("fixture-user", "fixture-password")
			p.base = srv.URL + "/"
			rows, e := p.Search(context.Background(), "Przykladowy Serial PL S01E02")
			if e != nil || len(rows) != 1 || rows[0].Size != int64(len(testData)) || rows[0].URL != "https://files.example.test/a+b" {
				t.Fatal(rows, e)
			}
			if checks.Load() != 0 || downloads.Load() != 0 {
				t.Fatal("search generated download")
			}
			quote, e := p.Check(context.Background(), Source{Filename: testName, URL: rows[0].URL})
			if e != nil || quote.Charge != nil {
				t.Fatal("expected a file without a quote", e)
			}
			raw, e := p.Download(context.Background(), quote.Hash, func() error { return nil })
			if e != nil || raw != "https://direct.twojlimit.pl/fixture-signed" {
				t.Fatal(raw, e)
			}
			if logins.Load() != 1 || checks.Load() != 1 || downloads.Load() != 1 {
				t.Fatal("wrong API sequence")
			}
		})
	}
}
func TestProviderLoginCooldownAndRedirectSafety(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"logged":false,"error":"credential-should-not-leak"}`)
	}))
	defer srv.Close()
	p := NewTwojLimit("fixture-user", "fixture-password")
	p.base = srv.URL + "/"
	for i := 0; i < 2; i++ {
		if _, e := p.Search(context.Background(), "test"); e == nil || strings.Contains(e.Error(), "credential-should-not-leak") {
			t.Fatal(e)
		}
	}
	if calls.Load() != 1 {
		t.Fatal("login not cooled down")
	}
	var redirected atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected.Store(true) }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 307) }))
	defer redirect.Close()
	p = NewTwojLimit("fixture-user", "fixture-password")
	p.base = redirect.URL + "/"
	if _, e := p.Search(context.Background(), "test"); e == nil {
		t.Fatal("credential redirect accepted")
	}
	if redirected.Load() {
		t.Fatal("credentials followed redirect")
	}
}
func TestLoginCooldownOnlyAfterRejectedCredentials(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		cooldown bool
	}{{"outage", 503, false}, {"forbidden", 403, true}, {"rate-limited", 429, true}} {
		t.Run(tc.name, func(t *testing.T) {
			var logins atomic.Int32
			var failing atomic.Bool
			failing.Store(true)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/login" {
					fmt.Fprint(w, `{"search":{"search_result":[]}}`)
					return
				}
				logins.Add(1)
				if failing.Load() {
					w.WriteHeader(tc.status)
					return
				}
				fmt.Fprint(w, `{"logged":true,"authtoken":"fixture-session"}`)
			}))
			defer srv.Close()
			p := NewTwojLimit("fixture-user", "fixture-password")
			p.base = srv.URL + "/"
			if _, e := p.Search(context.Background(), "test"); e == nil {
				t.Fatal("failed login accepted")
			}
			failing.Store(false)
			_, e := p.Search(context.Background(), "test")
			if tc.cooldown && (e == nil || logins.Load() != 1) {
				t.Fatal("rejected login retried without cooldown", e, logins.Load())
			}
			if !tc.cooldown && (e != nil || logins.Load() != 2) {
				t.Fatal("outage locked the provider out", e, logins.Load())
			}
		})
	}
	// A client that disconnects during login must not lock out the next request.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			fmt.Fprint(w, `{"logged":true,"authtoken":"fixture-session"}`)
			return
		}
		fmt.Fprint(w, `{"search":{"search_result":[]}}`)
	}))
	defer srv.Close()
	p := NewTwojLimit("fixture-user", "fixture-password")
	p.base = srv.URL + "/"
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, e := p.Search(cancelled, "test"); e == nil {
		t.Fatal("cancelled request succeeded")
	}
	if _, e := p.Search(context.Background(), "test"); e != nil {
		t.Fatal("cancelled login caused a cooldown:", e)
	}
}
func TestChangedFilenameNeverGeneratesDownload(t *testing.T) {
	var downloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			fmt.Fprint(w, `{"logged":true,"authtoken":"fixture-session"}`)
		case "/files/check":
			fmt.Fprint(w, `{"file":{"filename":"changed.mkv","hash":"fixture"}}`)
		default:
			downloads.Add(1)
		}
	}))
	defer srv.Close()
	p := NewTwojLimit("fixture-user", "fixture-password")
	p.base = srv.URL + "/"
	if _, e := p.Check(context.Background(), Source{Filename: testName, URL: "https://files.example.test/fixture"}); e == nil {
		t.Fatal("changed file accepted")
	}
	if downloads.Load() != 0 {
		t.Fatal("changed file generated paid URL")
	}
}
func TestSonarrMonitoringAndCalendarBoundaries(t *testing.T) {
	since := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	now := since.Add(12 * time.Hour)
	monitored := true
	exists := false
	duplicate := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "fixture-sonarr-key" {
			t.Error("missing Sonarr auth")
		}
		switch r.URL.Path {
		case "/api/v3/series":
			json.NewEncoder(w).Encode([]Series{{ID: 1, TVDB: 100, Title: "Fixture", Monitored: monitored}})
		case "/api/v3/episode":
			eps := []episode{{SeriesID: 1, Season: 1, Episode: 2, Monitored: true, HasFile: &exists}}
			if duplicate {
				eps = append(eps, eps[0])
			}
			json.NewEncoder(w).Encode(eps)
		case "/api/v3/calendar":
			if r.URL.Query().Get("start") != since.Format(time.RFC3339) || r.URL.Query().Get("includeUnmonitored") != "false" {
				t.Error("calendar bounds missing")
			}
			eps := []episode{}
			for i, stamp := range []time.Time{since.Add(-time.Second), since, now, now.Add(time.Second)} {
				eps = append(eps, episode{SeriesID: 1, Season: 1, Episode: i + 1, Monitored: true, HasFile: new(false), AirDate: stamp.Format(time.RFC3339)})
			}
			eps = append(eps, episode{SeriesID: 1, Season: 1, Episode: 5, Monitored: false, AirDate: since.Format(time.RFC3339)}, episode{SeriesID: 1, Season: 1, Episode: 6, Monitored: true, HasFile: new(true), AirDate: since.Format(time.RFC3339)})
			json.NewEncoder(w).Encode(eps)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	s := NewSonarr(srv.URL, "fixture-sonarr-key")
	src := Source{SeriesID: 1, Season: 1, Episode: 2, Filename: "Fixture.S01E02.mkv"}
	a, _, _ := fixture(t)
	q := a.Queue
	q.catalog = s
	if err := q.eligible(t.Context(), src); err != nil {
		t.Fatal(err)
	}
	exists = true
	if err := q.eligible(t.Context(), src); err == nil {
		t.Fatal("existing episode accepted")
	}
	exists = false
	duplicate = true
	if err := q.eligible(t.Context(), src); err == nil {
		t.Fatal("ambiguous episode accepted")
	}
	candidates, _, e := s.Candidates(context.Background(), since, now, nil)
	if e != nil || len(candidates) != 2 || candidates[0].Episode != 2 || candidates[1].Episode != 3 {
		t.Fatal(candidates, e)
	}
	monitored = false
	duplicate = false
	if err := q.eligible(t.Context(), src); err == nil {
		t.Fatal("unmonitored series accepted")
	}
	candidates, _, e = s.Candidates(context.Background(), since, now, nil)
	if e != nil || len(candidates) != 0 {
		t.Fatal(candidates, e)
	}
}
func TestStateLeasePreventsDuplicateWorkers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, e := OpenStore(path)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if other, e := OpenStore(path); e == nil {
		other.Close()
		t.Fatal("second writer acquired live state")
	}
	s.Close()
	next, e := OpenStore(path)
	if e != nil {
		t.Fatal(e)
	}
	next.Close()
}
func TestSecretFilesAndConflict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credential")
	os.WriteFile(path, []byte("fixture-secret\n"), 0600)
	t.Setenv("TEST_CREDENTIAL", "")
	t.Setenv("TEST_CREDENTIAL_FILE", path)
	v, e := secret("TEST_CREDENTIAL")
	if e != nil || v != "fixture-secret" {
		t.Fatal("secret file not read")
	}
	t.Setenv("TEST_CREDENTIAL", "conflict")
	if _, e = secret("TEST_CREDENTIAL"); e == nil {
		t.Fatal("ambiguous credential accepted")
	}
	t.Setenv("TEST_CREDENTIAL", "")
	t.Setenv("TEST_CREDENTIAL_FILE", path+"-missing")
	if _, e = secret("TEST_CREDENTIAL"); e == nil || strings.Contains(e.Error(), path) {
		t.Fatal("missing credential did not fail safely")
	}
}
func TestMediaValidationRequiresFiniteDurationAndVideo(t *testing.T) {
	for _, scenario := range []struct {
		duration, kind string
		ok             bool
	}{{"12.5", "video", true}, {"0", "video", false}, {"NaN", "video", false}, {"+Inf", "video", false}, {"12.5", "audio", false}} {
		t.Run(scenario.duration+scenario.kind, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "ffprobe-fixture")
			script := fmt.Sprintf("#!/bin/sh\nprintf '%%s' '{\"streams\":[{\"codec_type\":\"%s\"}],\"format\":{\"duration\":\"%s\"}}'\n", scenario.kind, scenario.duration)
			if e := os.WriteFile(bin, []byte(script), 0700); e != nil {
				t.Fatal(e)
			}
			e := validateMedia(exec.CommandContext(context.Background(), bin), "fixture.mkv")
			if (e == nil) != scenario.ok {
				t.Fatal(e)
			}
		})
	}
}

func TestMediaProbeDoesNotInheritCredentials(t *testing.T) {
	for _, key := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY", "SONARR_API_KEY", "RADARR_API_KEY"} {
		t.Setenv(key, "fixture")
	}
	bin := filepath.Join(t.TempDir(), "ffprobe-fixture")
	script := `#!/bin/sh
test -z "$TWOJLIMIT_USERNAME$TWOJLIMIT_PASSWORD$ADAPTER_API_KEY$SONARR_API_KEY$RADARR_API_KEY" || exit 1
printf '%s' '{"streams":[{"codec_type":"video"}],"format":{"duration":"10"}}'
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := validateMedia(exec.CommandContext(context.Background(), bin), "fixture.mkv"); err != nil {
		t.Fatal(err)
	}
}
