// Package xt7 implements explicit, read-only searches using the account form.
package xt7

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"

	"fetchbay/internal/connector"
	"golang.org/x/net/html"
)

var Definition = connector.Definition{
	ID: "xt7", Label: "XT7", Fields: []string{"username", "password"},
	Open: func(c connector.Credentials) connector.Client { return newClient(c["username"], c["password"]) },
}

type client struct {
	username, password string
	http               *http.Client
	signedIn           bool
	blocked            time.Time
	reason             error
}

func newClient(user, password string) *client {
	jar, _ := cookiejar.New(nil)
	return &client{username: user, password: password, http: &http.Client{
		Jar: jar, Timeout: 15 * time.Second, CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) > 4 || r.URL.Scheme != "https" || r.URL.Host != "xt7.pl" || r.URL.User != nil || r.Method != http.MethodGet {
				return connector.ErrPage
			}
			return nil
		},
	}}
}

const searchPath = "/mojekonto/szukaj"

func (c *client) page(ctx context.Context, path string, form url.Values) (*html.Node, error) {
	method := http.MethodGet
	var body io.Reader
	if form != nil {
		method = http.MethodPost
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://xt7.pl"+path, body)
	if err != nil {
		return nil, connector.ErrPage
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("User-Agent", "Fetchbay")
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, connector.ErrUnavailable
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case 429:
		return nil, connector.ErrLimited
	case 401:
		return nil, connector.ErrLogin
	case 403:
		return nil, connector.ErrChallenge
	case 200:
	default:
		return nil, connector.ErrUnavailable
	}
	const limit = 4 << 20
	r := &io.LimitedReader{R: res.Body, N: limit + 1}
	doc, err := html.Parse(r)
	if err != nil || r.N == 0 {
		return nil, connector.ErrPage
	}
	if challenge(doc) {
		return nil, connector.ErrChallenge
	}
	return doc, nil
}

func (c *client) Test(ctx context.Context) error { _, err := c.run(ctx, ""); return err }
func (c *client) Search(ctx context.Context, q string) ([]connector.Hit, error) {
	if strings.TrimSpace(q) == "" {
		return nil, connector.ErrPage
	}
	return c.run(ctx, q)
}

// The registry serializes Test and Search for one client. An expired
// session fails this request and never causes an automatic login loop.
func (c *client) run(ctx context.Context, q string) (rows []connector.Hit, err error) {
	if time.Now().Before(c.blocked) {
		return nil, c.reason
	}
	defer func() {
		switch err {
		case connector.ErrLimited, connector.ErrChallenge, connector.ErrLogin:
			c.blocked, c.reason = time.Now().Add(15*time.Minute), err
			c.signedIn = false
		}
	}()
	if !c.signedIn {
		doc, e := c.page(ctx, "/login", nil)
		if e != nil {
			return nil, e
		}
		if !loggedIn(doc) {
			if !loginForm(doc) {
				return nil, connector.ErrPage
			}
			doc, e = c.page(ctx, "/login", url.Values{"login": {c.username}, "password": {c.password}})
			if e != nil {
				return nil, e
			}
			if !loggedIn(doc) {
				return nil, connector.ErrLogin
			}
		}
		c.signedIn = true
	}
	var form url.Values
	if q != "" {
		form = url.Values{"type": {"1"}, "search": {q}}
	}
	doc, e := c.page(ctx, searchPath, form)
	if e != nil {
		return nil, e
	}
	if !loggedIn(doc) {
		if loginForm(doc) {
			return nil, connector.ErrLogin
		}
		return nil, connector.ErrPage
	}
	if !searchForm(doc) {
		return nil, connector.ErrPage
	}
	if q == "" {
		return nil, nil
	}
	return parseResults(doc)
}
