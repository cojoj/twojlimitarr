package xt7

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"fetchbay/internal/connector"
)

const login = `<form action="login"><input type="password" name="password"><button class="btn-1 g-recaptcha" type="submit">Login</button></form><small>Strona chroniona przez reCAPTCHA.</small>`
const signed = `<a href="wyloguj">Wyloguj</a><form method="post" action="mojekonto/szukaj"><input name="search"></form>`
const found = signed + `<table class="list"><tbody>
<tr><td><input name="search[]" value="private"></td><td>Example</td><td><label class="cell">Przykład &amp; Film.mkv</label></td><td>1,25 GB</td>
<td><form action="mojekonto/sciagaj"><input type="hidden" name="content" value="secret"></form></td>
<tr><td></td><td>Mirror</td><td><label class="cell">Other.mp4</label></td><td>512 MB</td><td></td></tbody></table>`

type transport func(*http.Request) (*http.Response, error)

func (tr transport) RoundTrip(r *http.Request) (*http.Response, error) { return tr(r) }
func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func TestSearchForm(t *testing.T) {
	c := newClient("user", "fixture")
	calls := 0
	c.http.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "xt7.pl" || r.URL.Scheme != "https" {
			t.Fatal("unexpected target")
		}
		if r.URL.Path == "/login" {
			if r.Method == "GET" {
				return response(200, login), nil
			}
			if r.FormValue("login") != "user" || r.FormValue("password") != "fixture" {
				t.Fatal("wrong credentials")
			}
			v := response(200, signed)
			v.Header.Set("Set-Cookie", "fixture=test; Path=/; Secure")
			return v, nil
		}
		if r.URL.Path != searchPath || r.Header.Get("Cookie") != "fixture=test" {
			t.Fatal("wrong account route")
		}
		if r.Method == "GET" {
			return response(200, signed), nil
		}
		if r.FormValue("search") != "Przykład" || r.FormValue("type") != "1" || len(r.PostForm) != 2 {
			t.Fatal("unexpected form")
		}
		return response(200, found), nil
	})
	if err := c.Test(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows, err := c.Search(t.Context(), "Przykład")
	if err != nil || calls != 4 || len(rows) != 2 || rows[0].Bytes != 1342177280 || rows[0].Name != "Przykład & Film.mkv" || rows[0].Host != "Example" || !rows[0].Approximate || rows[0].Ref != "" {
		t.Fatal(rows, err, calls)
	}
	if _, ok := any(c).(connector.Downloader); ok {
		t.Fatal("XT7 must be search only")
	}
}

func TestResponseStates(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       error
	}{
		{"empty", signed + `<div>Brak wyników dla "xyz".</div>`, 200, nil},
		{"expired", login, 200, connector.ErrLogin},
		{"challenge", `<div class="g-recaptcha"></div>`, 200, connector.ErrChallenge},
		{"rate limit", "", 429, connector.ErrLimited},
		{"changed", signed + "<table></table>", 200, connector.ErrPage},
		{"invalid size", signed + `<table class="list"><tr><td></td><td>host</td><td><label class="cell">a</label></td><td>NaN GB</td></tr></table>`, 200, connector.ErrPage},
		{"unavailable", "", 503, connector.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient("user", "fixture")
			c.signedIn = true
			calls := 0
			c.http.Transport = transport(func(*http.Request) (*http.Response, error) { calls++; return response(tc.status, tc.body), nil })
			rows, err := c.Search(t.Context(), "xyz")
			if len(rows) != 0 || !errors.Is(err, tc.want) {
				t.Fatal(rows, err)
			}
			if tc.want == connector.ErrLogin || tc.want == connector.ErrChallenge || tc.want == connector.ErrLimited {
				if err = c.Test(t.Context()); err != tc.want || calls != 1 {
					t.Fatal("unexpected retry", err)
				}
			}
		})
	}
}

func TestRedirectAndCancel(t *testing.T) {
	c := newClient("user", "fixture")
	c.http.Transport = transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "xt7.pl" {
			t.Fatal("cross-origin redirect followed")
		}
		res := response(302, "")
		res.Header.Set("Location", "https://example.test/")
		return res, nil
	})
	if err := c.Test(t.Context()); err == nil {
		t.Fatal("accepted redirect")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Search(ctx, "query"); err != context.Canceled {
		t.Fatal(err)
	}
}
