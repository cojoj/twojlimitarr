package twojlimit

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"fetchbay/internal/connector"
)

const testName = "Przykladowy.Serial.PL.S01E02.1080p.WEB-DL.mkv"

func TestTwojLimitAPIContract(t *testing.T) {
	for _, shape := range []string{"array", "object"} {
		t.Run(shape, func(t *testing.T) {
			var logins, checks, downloads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("User-Agent") != "Fetchbay/test" {
					t.Error("wrong client identity")
				}
				if r.Method != "POST" {
					t.Error("API must use POST")
				}
				r.ParseForm()
				w.Header().Set("Content-Type", "application/json")
				if r.Form.Get("device") != "fetchbay" || r.Form.Get("version") != "704" {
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
					row := map[string]any{"filename_long": testName, "filesize_bytes": fmt.Sprint(4352), "hosting": "fixture", "url_encoded": url.PathEscape("https://files.example.test/a+b")}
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
			p := New("fixture-user", "fixture-password", Options{Version: "test"})
			p.base = srv.URL + "/"
			rows, e := p.Search(context.Background(), "Przykladowy Serial PL S01E02")
			if e != nil || len(rows) != 1 || rows[0].Bytes != int64(4352) || rows[0].Ref != "https://files.example.test/a+b" {
				t.Fatal(rows, e)
			}
			if checks.Load() != 0 || downloads.Load() != 0 {
				t.Fatal("search generated download")
			}
			quote, e := p.Preview(context.Background(), connector.Hit{Name: testName, Ref: rows[0].Ref})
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
	p := New("fixture-user", "fixture-password", Options{Version: "test"})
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
	p = New("fixture-user", "fixture-password", Options{Version: "test"})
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
			p := New("fixture-user", "fixture-password", Options{Version: "test"})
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
	p := New("fixture-user", "fixture-password", Options{Version: "test"})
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
	p := New("fixture-user", "fixture-password", Options{Version: "test"})
	p.base = srv.URL + "/"
	if _, e := p.Preview(context.Background(), connector.Hit{Name: testName, Ref: "https://files.example.test/fixture"}); e == nil {
		t.Fatal("changed file accepted")
	}
	if downloads.Load() != 0 {
		t.Fatal("changed file generated paid URL")
	}
}

func TestProviderMessagesAreRedactedInEveryShape(t *testing.T) {
	p := New("user@example.test", "p/ss:word", Options{})
	p.token = "tok/en"
	for _, raw := range []string{
		`{"message":"see https:\/\/direct.example.test\/file?token=SIGNED","user":"user@example.test"}`,
		`"denied for user%40example.test with p%2fss%3aword"`,
		`"denied for USER%40EXAMPLE.TEST, see https%3a%2f%2fdirect.example.test%2fSIGNED"`,
		`["p\/ss:word","tok\/en",{"nested":"P/SS:WORD"}]`,
		`not JSON: p/ss:word tok/en`,
		`"split by a control character: p/\nss:word and tok\u0000/en"`,
	} {
		got := strings.ToLower(p.redact(json.RawMessage(raw)))
		for _, secret := range []string{"signed", "example.test", "ss:word", "ss%3aword", "tok/en"} {
			if strings.Contains(got, secret) {
				t.Errorf("%s: redacted message still contains %q: %s", raw, secret, got)
			}
		}
	}
	if got := p.redact(json.RawMessage(`{"code":7,"message":"no transfer left"}`)); got != "code: 7, message: no transfer left" {
		t.Errorf("harmless message changed: %q", got)
	}
}

func TestReservationAndExpiredSession(t *testing.T) {
	var logins, posts, reserves int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			logins++
			fmt.Fprint(w, `{"logged":true,"authtoken":"fixture"}`)
		case "/files/download":
			posts++
			fmt.Fprint(w, `{"logged":false,"file":{"url":"https://direct.twojlimit.pl/expired"}}`)
		case "/search":
			fmt.Fprint(w, `{"search":{"search_result":[]}}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	p := New("fixture", "dummy", Options{})
	p.base = srv.URL + "/"
	ctx := t.Context()
	if _, err := p.Download(ctx, "fixture", nil); err == nil {
		t.Fatal("missing reservation accepted")
	}
	if err := p.StartServer(ctx, "fixture", nil); err == nil {
		t.Fatal("missing server reservation accepted")
	}
	refuse := func() error { return context.Canceled }
	if _, err := p.Download(ctx, "fixture", refuse); err != context.Canceled {
		t.Fatal(err)
	}
	if err := p.StartServer(ctx, "fixture", refuse); err != context.Canceled {
		t.Fatal(err)
	}
	if posts != 0 {
		t.Fatal("submission after rejected reservation")
	}
	_, err := p.Download(ctx, "fixture", func() error { reserves++; return nil })
	if err != connector.ErrLogin || posts != 1 || logins != 1 || reserves != 1 {
		t.Fatal("expired transfer was replayed", err, posts, logins, reserves)
	}
	if _, err := p.Search(ctx, "new query"); err != nil || logins != 2 || posts != 1 {
		t.Fatal("session was not renewed on the next search", err, logins, posts)
	}
}
