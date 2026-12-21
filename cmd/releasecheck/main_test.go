package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type fixture struct {
	refs      http.HandlerFunc
	manifest  http.HandlerFunc
	login     http.HandlerFunc
	anonymous http.HandlerFunc
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
}

func paged(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `<https://api.github.com/repositories/1/git/matching-refs/tags/v1.2.3?per_page=100&page=2>; rel="next"`)
		fmt.Fprint(w, body)
	}
}

func stall(w http.ResponseWriter, r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(2 * time.Second):
	}
}

// serve starts a stand-in for GitHub and the registry. Unset parts answer that nothing exists.
func serve(t *testing.T, f fixture) check {
	t.Helper()
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	c := check{
		client:   &http.Client{Timeout: 300 * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		api:      server.URL,
		registry: server.URL,
		realm:    server.URL + "/token",
		service:  "registry.test",
		repo:     "owner/app",
		version:  "1.2.3",
		name:     "owner/app",
		tag:      "1.2.3",
		user:     "fixture-actor",
		token:    "fixture-token",
	}
	if f.refs == nil {
		f.refs = reply(200, `[]`)
	}
	if f.manifest == nil {
		f.manifest = reply(404, `{"errors":[{"code":"MANIFEST_UNKNOWN","message":"manifest unknown"}]}`)
	}
	if f.login == nil {
		f.login = reply(200, `{"token":"registry-token"}`)
	}
	if f.anonymous == nil {
		f.anonymous = reply(401, `{"errors":[{"code":"UNAUTHORIZED"}]}`)
	}
	mux.HandleFunc("/repos/owner/app/git/matching-refs/tags/v1.2.3", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			w.WriteHeader(401)
			return
		}
		f.refs(w, r)
	})
	mux.HandleFunc("/v2/owner/app/manifests/1.2.3", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer registry-token" {
			f.anonymous(w, r)
			return
		}
		f.manifest(w, r)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		user, password, _ := r.BasicAuth()
		query := r.URL.Query()
		if user != "fixture-actor" || password != "fixture-token" || query.Get("service") != "registry.test" || query.Get("scope") != "repository:owner/app:pull" {
			reply(403, `{"errors":[{"code":"DENIED"}]}`)(w, r)
			return
		}
		f.login(w, r)
	})
	return c
}

func TestTagIsAbsentOnlyWhenGitHubSaysSo(t *testing.T) {
	for name, tc := range map[string]struct {
		refs   http.HandlerFunc
		exists bool
		fails  bool
	}{
		"no matching tag":        {refs: reply(200, `[]`)},
		"exact tag":              {refs: reply(200, `[{"ref":"refs/tags/v1.2.3-beta.1"},{"ref":"refs/tags/v1.2.3"}]`), exists: true},
		"longer tag only":        {refs: reply(200, `[{"ref":"refs/tags/v1.2.3-beta.1"}]`)},
		"not found":              {refs: reply(404, `{"message":"Not Found"}`), fails: true},
		"forbidden":              {refs: reply(403, `{"message":"Forbidden"}`), fails: true},
		"rate limited":           {refs: reply(429, `[]`), fails: true},
		"server error":           {refs: reply(500, `[]`), fails: true},
		"redirect":               {refs: func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", 301) }, fails: true},
		"object instead of list": {refs: reply(200, `{"ref":"refs/tags/v1.2.3"}`), fails: true},
		"null":                   {refs: reply(200, `null`), fails: true},
		"empty body":             {refs: reply(200, ``), fails: true},
		"entry without ref":      {refs: reply(200, `[{}]`), fails: true},
		"entry of wrong type":    {refs: reply(200, `["refs/tags/v1.2.3"]`), fails: true},
		"ref of wrong type":      {refs: reply(200, `[{"ref":7}]`), fails: true},
		"two documents":          {refs: reply(200, `[] []`), fails: true},
		"trailing text":          {refs: reply(200, `[] trailing`), fails: true},
		"no answer in time":      {refs: stall, fails: true},
		"more pages, no match":   {refs: paged(`[{"ref":"refs/tags/v1.2.3-beta.1"}]`), fails: true},
		"more pages, exact tag":  {refs: paged(`[{"ref":"refs/tags/v1.2.3"}]`), exists: true},
		"padded past the limit":  {refs: reply(200, `[]`+strings.Repeat(" ", 1<<20)+`[]`), fails: true},
		"larger than the limit":  {refs: reply(200, `[]`+strings.Repeat(" ", 1<<20)), fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			exists, e := serve(t, fixture{refs: tc.refs}).tagExists(context.Background())
			if (e != nil) != tc.fails || exists != tc.exists {
				t.Fatalf("exists=%t error=%v", exists, e)
			}
		})
	}
}

func TestImageIsAbsentOnlyWhenTheRegistrySaysSo(t *testing.T) {
	for name, tc := range map[string]struct {
		fixture fixture
		exists  bool
		fails   bool
	}{
		"published":                    {fixture: fixture{manifest: reply(200, `{"schemaVersion":2}`)}, exists: true},
		"unknown manifest":             {fixture: fixture{manifest: reply(404, `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`)}},
		"unknown repository":           {fixture: fixture{manifest: reply(404, `{"errors":[{"code":"NAME_UNKNOWN"}]}`)}},
		"both absence codes":           {fixture: fixture{manifest: reply(404, `{"errors":[{"code":"NAME_UNKNOWN"},{"code":"MANIFEST_UNKNOWN"}]}`)}},
		"not found without codes":      {fixture: fixture{manifest: reply(404, `{"errors":[]}`)}, fails: true},
		"not found without body":       {fixture: fixture{manifest: reply(404, ``)}, fails: true},
		"not found as a web page":      {fixture: fixture{manifest: reply(404, `<html>not found</html>`)}, fails: true},
		"not found with mixed codes":   {fixture: fixture{manifest: reply(404, `{"errors":[{"code":"MANIFEST_UNKNOWN"},{"code":"DENIED"}]}`)}, fails: true},
		"not found, two documents":     {fixture: fixture{manifest: reply(404, `{"errors":[{"code":"MANIFEST_UNKNOWN"}]} {}`)}, fails: true},
		"absence code, wrong status":   {fixture: fixture{manifest: reply(403, `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`)}, fails: true},
		"denied":                       {fixture: fixture{manifest: reply(403, `{"errors":[{"code":"DENIED"}]}`)}, fails: true},
		"still unauthorized":           {fixture: fixture{manifest: reply(401, `{"errors":[{"code":"UNAUTHORIZED"}]}`)}, fails: true},
		"rate limited":                 {fixture: fixture{manifest: reply(429, `{"errors":[{"code":"TOOMANYREQUESTS"}]}`)}, fails: true},
		"server error":                 {fixture: fixture{manifest: reply(500, ``)}, fails: true},
		"redirect":                     {fixture: fixture{manifest: func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", 307) }}, fails: true},
		"no answer in time":            {fixture: fixture{manifest: stall}, fails: true},
		"login denied":                 {fixture: fixture{login: reply(403, `{"errors":[{"code":"DENIED"}]}`)}, fails: true},
		"login server error":           {fixture: fixture{login: reply(500, ``)}, fails: true},
		"login without token":          {fixture: fixture{login: reply(200, `{}`)}, fails: true},
		"login with broken body":       {fixture: fixture{login: reply(200, `{"token":"registry-token"} {}`)}, fails: true},
		"login stalls":                 {fixture: fixture{login: stall}, fails: true},
		"absent only to anonymous":     {fixture: fixture{anonymous: reply(404, `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`), login: reply(403, `{"errors":[{"code":"DENIED"}]}`)}, fails: true},
		"not found, padded past limit": {fixture: fixture{manifest: reply(404, `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`+strings.Repeat(" ", 1<<20)+`{}`)}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			exists, e := serve(t, tc.fixture).imageExists(context.Background())
			if (e != nil) != tc.fails || exists != tc.exists {
				t.Fatalf("exists=%t error=%v", exists, e)
			}
		})
	}
}

func TestCredentialsNeverFollowARegistryChallenge(t *testing.T) {
	asked := false
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = true
		fmt.Fprint(w, `{"token":"registry-token"}`)
	}))
	defer elsewhere.Close()
	challenge := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+elsewhere.URL+`/token",service="registry.test",scope="repository:owner/app:pull"`)
		reply(401, `{"errors":[{"code":"UNAUTHORIZED"}]}`)(w, r)
	}
	for name, f := range map[string]fixture{
		"challenge after login":     {manifest: challenge},
		"login redirects elsewhere": {login: func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, elsewhere.URL+"/token", 307) }},
		"image redirects elsewhere": {manifest: func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, elsewhere.URL+"/v2", 307) }},
	} {
		if exists, e := serve(t, f).imageExists(context.Background()); e == nil || exists {
			t.Errorf("%s: exists=%t error=%v", name, exists, e)
		}
	}
	if asked {
		t.Fatal("a request was sent to an address the registry named")
	}
}

func TestReleaseContinuesOnlyWhenBothAreAbsent(t *testing.T) {
	for name, tc := range map[string]struct {
		fixture fixture
		message string
	}{
		"both absent":       {},
		"tag exists":        {fixture: fixture{refs: reply(200, `[{"ref":"refs/tags/v1.2.3"}]`)}, message: "already has a tag"},
		"image exists":      {fixture: fixture{manifest: reply(200, `{}`)}, message: "already has an image"},
		"tag unknown":       {fixture: fixture{refs: reply(503, ``)}, message: "could not confirm that the tag is absent: GitHub answered HTTP 503"},
		"image unknown":     {fixture: fixture{manifest: reply(403, `{"errors":[{"code":"DENIED","message":"secret detail"}]}`)}, message: "could not confirm that the image is absent: registry answered HTTP 403 (DENIED)"},
		"login refused":     {fixture: fixture{login: reply(403, `{"errors":[{"code":"DENIED"}]}`)}, message: "registry login answered HTTP 403 (DENIED)"},
		"unreadable answer": {fixture: fixture{manifest: reply(404, `fixture-token`)}, message: "registry answered HTTP 404 without an error code"},
	} {
		t.Run(name, func(t *testing.T) {
			e := serve(t, tc.fixture).confirmAbsent(context.Background())
			if tc.message == "" {
				if e != nil {
					t.Fatal(e)
				}
				return
			}
			if e == nil || !strings.Contains(e.Error(), tc.message) {
				t.Fatalf("error=%v, want %q", e, tc.message)
			}
			for _, private := range []string{"fixture-token", "registry-token", "secret detail"} {
				if strings.Contains(e.Error(), private) {
					t.Fatalf("error leaks %q: %v", private, e)
				}
			}
		})
	}
}

func TestConfigurationTiesTheImageToTheRepositoryAndVersion(t *testing.T) {
	valid := map[string]string{"IMAGE": "ghcr.io/owner/app:1.2.3-beta.1", "VERSION": "1.2.3-beta.1", "GH_REPO": "Owner/App", "GITHUB_ACTOR": "actor", "GH_TOKEN": "token"}
	configureWith := func(change map[string]string) (check, error) {
		return configure(func(key string) string {
			if value, ok := change[key]; ok {
				return value
			}
			return valid[key]
		})
	}
	c, e := configureWith(nil)
	if e != nil || c.registry != "https://ghcr.io" || c.realm != "https://ghcr.io/token" || c.service != "ghcr.io" || c.name != "owner/app" || c.tag != "1.2.3-beta.1" || c.api != "https://api.github.com" {
		t.Fatalf("%+v %v", c, e)
	}
	for _, change := range []map[string]string{
		{"IMAGE": "registry.example/owner/app:1.2.3-beta.1"},
		{"IMAGE": "ghcr.io/owner/other:1.2.3-beta.1"},
		{"IMAGE": "ghcr.io/owner/app:1.2.4"},
		{"IMAGE": "ghcr.io/Owner/App:1.2.3-beta.1"},
		{"IMAGE": ""},
		{"VERSION": "1.2.3/../x"},
		{"VERSION": "v1.2.3"},
		{"VERSION": ""},
		{"GH_REPO": "owner/app/extra"},
		{"GH_REPO": "owner"},
		{"GH_REPO": "owner/.."},
		{"GH_REPO": "../app"},
		{"GH_TOKEN": ""},
		{"GITHUB_ACTOR": ""},
	} {
		if _, e := configureWith(change); e == nil {
			t.Errorf("accepted %v", change)
		}
	}
}
