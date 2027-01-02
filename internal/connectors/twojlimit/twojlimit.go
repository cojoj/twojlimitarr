// Package twojlimit implements authenticated search, quoting and delivery.
package twojlimit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"fetchbay/internal/connector"
	"fetchbay/internal/upstream"
)

const loginCooldown = 15 * time.Minute

var errRejected = errors.New("TwojLimit rejected request")

type authEvent struct{ Event, Message string }

type Options struct {
	Version   string
	Transport http.RoundTripper
	Now       func() time.Time
}

type Client struct {
	username, password, base, token, version string
	DetailedLogs                             bool
	Notify                                   func(event, message string)
	expires, blocked                         time.Time
	authError                                error
	client                                   *http.Client
	now                                      func() time.Time
	gate                                     chan struct{}
}

func Definition(opts Options) connector.Definition {
	return connector.Definition{ID: "twojlimit", Label: "TwójLimit", Fields: []string{"username", "password"}, Open: func(c connector.Credentials) connector.Client {
		return New(c["username"], c["password"], opts)
	}}
}

func New(username, password string, opts Options) *Client {
	httpClient := upstream.NewClient()
	httpClient.Transport = opts.Transport
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Client{username: username, password: password, base: "https://www.twojlimit.pl/api/rest/", version: opts.Version, client: httpClient, gate: make(chan struct{}, 1), now: opts.Now}
}

func Hosts() []string                            { return []string{"twojlimit.pl", "twojlimit.eu"} }
func (*Client) AllowedHosts() []string           { return Hosts() }
func (p *Client) Test(ctx context.Context) error { _, err := p.Balance(ctx); return err }

var _ connector.Downloader = (*Client)(nil)
var _ connector.Searcher = (*Client)(nil)

func truth(v json.RawMessage) bool {
	return len(v) > 0 && !bytes.Equal(v, []byte("null")) && !bytes.Equal(v, []byte("false")) && !bytes.Equal(v, []byte("0")) && !bytes.Equal(v, []byte(`"0"`)) && !bytes.Equal(v, []byte(`""`))
}

func (p *Client) post(ctx context.Context, endpoint string, v url.Values) (map[string]json.RawMessage, error) {
	var out map[string]json.RawMessage
	e := upstream.RequestJSON(ctx, p.version, p.client, http.MethodPost, p.base+endpoint, v, "", &out, 8<<20)
	if e != nil {
		return nil, e
	}
	if truth(out["error"]) {
		if p.DetailedLogs {
			log.Printf("TwojLimit %s rejected the request: %s", endpoint, p.redact(out["error"]))
		} else {
			log.Printf("TwojLimit %s rejected the request", endpoint)
		}
		return out, errRejected
	}
	return out, nil
}

func loggedIn(raw json.RawMessage) bool {
	switch string(raw) {
	case "true", `"true"`, "1", `"1"`:
		return true
	}
	return false
}

func loginResult(result map[string]json.RawMessage, err error) (string, authEvent) {
	rejected := authEvent{Event: "authentication.rejected", Message: "TwojLimit login rejected. Check your credentials and account status."}
	var status *upstream.HTTPError
	if errors.As(err, &status) {
		switch status.Status {
		case http.StatusTooManyRequests:
			return "", authEvent{Event: "authentication.rate_limited", Message: "TwojLimit temporarily limited login requests."}
		case http.StatusUnauthorized, http.StatusForbidden:
			return "", rejected
		}
	}
	if err != nil && !errors.Is(err, errRejected) {
		// Transient outages and cancelled requests do not start a cooldown.
		return "", authEvent{}
	}
	switch string(result["logged"]) {
	case "false", `"false"`, "0", `"0"`:
		return "", rejected
	}
	if err == nil && loggedIn(result["logged"]) {
		var token string
		if json.Unmarshal(result["authtoken"], &token) == nil && strings.TrimSpace(token) != "" {
			return token, authEvent{}
		}
	}
	return "", authEvent{Event: "authentication.unconfirmed", Message: "TwojLimit returned an inconclusive login response."}
}

func (p *Client) call(ctx context.Context, endpoint string, v url.Values) (map[string]json.RawMessage, error) {
	return p.callWithReservation(ctx, endpoint, v, nil)
}

func (p *Client) callWithReservation(ctx context.Context, endpoint string, v url.Values, reserve func() error) (map[string]json.RawMessage, error) {
	// A background balance check must be able to time out while waiting for a search.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case p.gate <- struct{}{}:
		defer func() { <-p.gate }()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.now().Before(p.blocked) {
		return nil, p.authError
	}
	if p.token == "" || p.now().After(p.expires) {
		result, e := p.post(ctx, "login", url.Values{"login": {p.username}, "password": {p.password}, "device": {"fetchbay"}, "version": {"704"}})
		token, event := loginResult(result, e)
		if event.Event != "" {
			p.token = ""
			p.blocked = p.now().Add(loginCooldown)
			if p.Notify != nil {
				p.Notify(event.Event, event.Message)
			}
			log.Printf("%s Provider calls paused for %s", event.Message, loginCooldown)
			p.authError = connector.ErrLogin
			if event.Event == "authentication.rate_limited" {
				p.authError = connector.ErrLimited
			}
			return nil, p.authError
		}
		if e != nil {
			return nil, e
		}
		p.token = token
		p.expires = p.now().Add(20 * time.Minute)
	}
	v.Set("authtoken", p.token)
	v.Set("device", "fetchbay")
	v.Set("version", "704")
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if reserve != nil {
		if err := reserve(); err != nil {
			return nil, err
		}
	}
	result, err := p.post(ctx, endpoint, v)
	// An expired session must never replay a potentially chargeable request.
	// A subsequent explicit operation will authenticate again.
	if raw, ok := result["logged"]; ok && !loggedIn(raw) {
		p.token = ""
		return nil, connector.ErrLogin
	}
	return result, err
}

func (p *Client) Search(ctx context.Context, q string) ([]connector.Hit, error) {
	result, e := p.call(ctx, "search", url.Values{"keyword": {q}, "display": {"100"}, "mode": {"qnap"}})
	if e != nil {
		return nil, e
	}
	var search struct {
		Rows json.RawMessage `json:"search_result"`
	}
	if json.Unmarshal(result["search"], &search) != nil {
		return nil, errors.New("invalid TwojLimit search response")
	}
	rows := []map[string]json.RawMessage{}
	if string(search.Rows) == "null" || len(search.Rows) == 0 {
		return []connector.Hit{}, nil
	}
	if search.Rows[0] == '{' {
		var m map[string]map[string]json.RawMessage
		if json.Unmarshal(search.Rows, &m) != nil {
			return nil, errors.New("invalid TwojLimit search rows")
		}
		for _, v := range m {
			rows = append(rows, v)
		}
	} else if json.Unmarshal(search.Rows, &rows) != nil {
		return nil, errors.New("invalid TwojLimit search rows")
	}
	out := []connector.Hit{}
	for i, r := range rows {
		if i >= 100 {
			break
		}
		var v connector.Hit
		var encoded string
		if json.Unmarshal(r["filename_long"], &v.Name) != nil || json.Unmarshal(r["url_encoded"], &encoded) != nil {
			continue
		}
		var n json.Number
		if json.Unmarshal(r["filesize_bytes"], &n) != nil {
			continue
		}
		v.Bytes, e = n.Int64()
		if e != nil {
			continue
		}
		v.Ref, e = url.PathUnescape(encoded)
		if e != nil {
			continue
		}
		_ = json.Unmarshal(r["hosting"], &v.Host)
		out = append(out, v)
	}
	return out, nil
}

func validAccountStatus(fields map[string]json.RawMessage) bool {
	if truth(fields["error"]) {
		return false
	}
	if logged, ok := fields["logged"]; ok && !loggedIn(logged) {
		return false
	}
	return successMessage(fields["message"])
}

func successMessage(raw json.RawMessage) bool {
	var message string
	if len(raw) != 0 && json.Unmarshal(raw, &message) != nil {
		return false
	}
	message = strings.TrimSpace(message)
	return message == "" || strings.EqualFold(message, "success")
}

func (p *Client) Balance(ctx context.Context) (int64, error) {
	result, err := p.call(ctx, "account", url.Values{})
	if err != nil {
		return 0, err
	}
	var account map[string]json.RawMessage
	var remaining string
	if !validAccountStatus(result) || json.Unmarshal(result["account"], &account) != nil ||
		!validAccountStatus(account) || json.Unmarshal(account["transfer_left_gb"], &remaining) != nil {
		return 0, errors.New("invalid TwojLimit account response")
	}
	return connector.ParseGiB(remaining)
}

var ErrFileUnavailable = errors.New("TwojLimit file is unavailable")

func fileUnavailable(raw, detail json.RawMessage, topMessage string) bool {
	const tryAnotherLink = "Błąd połączenia z hostingiem - spróbuj wyszukać inny link"
	var message string
	// Only this observed code/message pair explicitly recommends another link.
	if string(raw) == "3" {
		return json.Unmarshal(detail, &message) == nil && message == tryAnotherLink &&
			(topMessage == "" || topMessage == tryAnotherLink)
	}
	if json.Unmarshal(raw, &message) != nil || !unavailableMessage(message) {
		return false
	}
	// Either message can indicate an account or rate-limit failure instead.
	var extra string
	if len(detail) != 0 && json.Unmarshal(detail, &extra) != nil {
		return false
	}
	return (strings.TrimSpace(extra) == "" || unavailableMessage(extra)) &&
		(topMessage == "" || unavailableMessage(topMessage))
}

func unavailableMessage(message string) bool {
	switch strings.ToLower(strings.TrimSpace(message)) {
	case "gone", "file not found", "file unavailable", "file is unavailable", "file offline":
		return true
	}
	return false
}

func (p *Client) Preview(ctx context.Context, s connector.Hit) (connector.Quote, error) {
	result, e := p.call(ctx, "files/check", url.Values{"url": {s.Ref}})
	if e != nil {
		return connector.Quote{}, e
	}
	var message string
	if raw, ok := result["message"]; ok && json.Unmarshal(raw, &message) != nil {
		return connector.Quote{}, errors.New("invalid TwojLimit file response")
	}
	message = strings.TrimSpace(message)
	var f struct {
		Error    json.RawMessage `json:"error"`
		Message  json.RawMessage `json:"message"`
		Logged   json.RawMessage `json:"logged"`
		Hash     string          `json:"hash"`
		Filename string          `json:"filename"`
		Full     string          `json:"filename_full"`
		Size     json.RawMessage `json:"filesize_bytes"`
		Charge   json.RawMessage `json:"chargeuser"`
		Server   json.RawMessage `json:"sdownload"`
	}
	if json.Unmarshal(result["file"], &f) != nil || len(f.Logged) > 0 && !loggedIn(f.Logged) {
		return connector.Quote{}, errors.New("invalid TwojLimit file response")
	}
	if len(f.Size) > 0 {
		var size json.Number
		if json.Unmarshal(f.Size, &size) != nil {
			return connector.Quote{}, errors.New("invalid TwojLimit file size")
		}
		if n, err := size.Int64(); err != nil || n <= 0 || n != s.Bytes {
			return connector.Quote{}, errors.New("TwojLimit file size changed; search again")
		}
	}
	name := f.Full
	if name == "" {
		name = f.Filename
	}
	if name != "" && name != s.Name {
		return connector.Quote{}, errors.New("TwojLimit filename changed; search again")
	}
	if truth(f.Error) {
		p.logFileError("files/check", f.Error)
		if f.Hash == "" && fileUnavailable(f.Error, f.Message, message) {
			return connector.Quote{}, ErrFileUnavailable
		}
		return connector.Quote{}, errors.New("invalid TwojLimit file error")
	}
	if !successMessage(f.Message) || message != "" && !strings.EqualFold(message, "success") {
		return connector.Quote{}, errors.New("unexpected TwojLimit file status")
	}
	if f.Hash == "" || name == "" {
		return connector.Quote{}, errors.New("incomplete TwojLimit file response")
	}
	quote := connector.Quote{Hash: f.Hash}
	switch string(f.Server) {
	case "1", `"1"`, "true":
		quote.Server = true
	case "", "null", "0", `"0"`, "false":
	default:
		return connector.Quote{}, errors.New("invalid TwojLimit download mode")
	}
	// Older responses without a usable quote still work when limits are disabled.
	if charge, err := strconv.ParseInt(string(f.Charge), 10, 64); err == nil && charge >= 0 {
		quote.Charge = &charge
	}
	return quote, nil
}

func (p *Client) submit(ctx context.Context, hash, mode string, reserve func() error) (map[string]json.RawMessage, error) {
	if reserve == nil || strings.TrimSpace(hash) == "" {
		return nil, errors.New("missing transfer reservation or file reference")
	}
	return p.callWithReservation(ctx, "files/download", url.Values{"mode": {mode}, "hash": {hash}}, reserve)
}

func (p *Client) Download(ctx context.Context, hash string, reserve func() error) (string, error) {
	result, e := p.submit(ctx, hash, "qnap", reserve)
	if e != nil {
		return "", e
	}
	var f struct {
		Error   json.RawMessage `json:"error"`
		Message json.RawMessage `json:"message"`
		Logged  json.RawMessage `json:"logged"`
		URL     string          `json:"url"`
	}
	if json.Unmarshal(result["file"], &f) != nil || truth(f.Error) || strings.TrimSpace(f.URL) == "" ||
		!validAccountStatus(result) || !successMessage(f.Message) || len(f.Logged) > 0 && !loggedIn(f.Logged) {
		if string(f.Error) == "1001" || string(f.Error) == `"1001"` {
			return "", ErrServerRequired
		}
		p.logFileError("files/download", f.Error)
		return "", errors.New("TwojLimit could not generate download")
	}
	return f.URL, nil
}

func (p *Client) logFileError(endpoint string, raw json.RawMessage) {
	if !p.DetailedLogs || !truth(raw) {
		return
	}
	p.gate <- struct{}{}
	defer func() { <-p.gate }()
	log.Printf("TwojLimit %s refused the file: %s", endpoint, p.redact(raw))
}
