package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

var errRejected = errors.New("TwojLimit rejected request")

type upstreamHTTPError struct{ status int }

func (e *upstreamHTTPError) Error() string {
	return fmt.Sprintf("upstream returned HTTP %d", e.status)
}

const apiTimeout = 30 * time.Second

func apiClient() *http.Client {
	return &http.Client{Timeout: apiTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("API redirects are not supported") }}
}
func requestJSON(ctx context.Context, client *http.Client, method, target string, form url.Values, key string, out any) error {
	return requestJSONLimit(ctx, client, method, target, form, key, out, 8<<20)
}
func requestJSONLimit(ctx context.Context, client *http.Client, method, target string, form url.Values, key string, out any, limit int64) error {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, e := http.NewRequestWithContext(ctx, method, target, body)
	if e != nil {
		return errors.New("invalid upstream request")
	}
	req.Header.Set("User-Agent", "TwojLimitarr/"+Version)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if key != "" {
		req.Header.Set("X-Api-Key", key)
	}
	return doJSON(client, req, out, limit)
}

func doJSON(client *http.Client, req *http.Request, out any, limit int64, extraStatus ...int) error {
	resp, e := client.Do(req)
	if e != nil {
		var dns *net.DNSError
		var network net.Error
		switch {
		case errors.Is(e, context.Canceled):
			return errors.New("upstream request canceled")
		case errors.Is(e, syscall.ECONNREFUSED):
			return errors.New("upstream connection refused")
		case errors.As(e, &network) && network.Timeout():
			return errors.New("upstream request timed out")
		case errors.As(e, &dns):
			return errors.New("upstream DNS lookup failed")
		}
		return errors.New("upstream request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && !slices.Contains(extraStatus, resp.StatusCode) {
		return &upstreamHTTPError{status: resp.StatusCode}
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if e != nil || int64(len(b)) > limit {
		return errors.New("invalid upstream response")
	}
	if e = json.Unmarshal(b, out); e != nil {
		return errors.New("invalid upstream JSON")
	}
	return nil
}

const loginCooldown = 15 * time.Minute

type TwojLimit struct {
	username, password, base, token string
	DetailedLogs                    bool
	Webhooks                        *Webhooks
	expires, blocked                time.Time
	client                          *http.Client
	gate                            chan struct{}
}

func NewTwojLimit(username, password string) *TwojLimit {
	return &TwojLimit{username: username, password: password, base: "https://www.twojlimit.pl/api/rest/", client: apiClient(), gate: make(chan struct{}, 1)}
}
func truth(v json.RawMessage) bool {
	return len(v) > 0 && !bytes.Equal(v, []byte("null")) && !bytes.Equal(v, []byte("false")) && !bytes.Equal(v, []byte("0")) && !bytes.Equal(v, []byte(`"0"`)) && !bytes.Equal(v, []byte(`""`))
}
func (p *TwojLimit) post(ctx context.Context, endpoint string, v url.Values) (map[string]json.RawMessage, error) {
	var out map[string]json.RawMessage
	e := requestJSON(ctx, p.client, http.MethodPost, p.base+endpoint, v, "", &out)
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

var linkPattern = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*(?::|%3a)(?:/|%2f){2}\S+`)

// With detailed logs enabled, provider messages are logged for diagnosis. Links and anything echoing the account are removed first.
// The provider's format is undocumented, so this is best effort.
func (p *TwojLimit) redact(raw json.RawMessage) string {
	s := string(raw)
	var value any
	if json.Unmarshal(raw, &value) == nil {
		s = flatten(value)
	}
	// Control characters go first, or one placed inside a credential would hide it from the match below.
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s)
	s = linkPattern.ReplaceAllString(s, "[link]")
	for _, secret := range []string{p.password, p.token, p.username} {
		if secret == "" {
			continue
		}
		escaped, _ := json.Marshal(secret)
		for _, form := range []string{secret, url.QueryEscape(secret), url.PathEscape(secret), strings.Trim(string(escaped), `"`)} {
			s = regexp.MustCompile("(?i)"+regexp.QuoteMeta(form)).ReplaceAllString(s, "[redacted]")
		}
	}
	return printable(s, 200)
}

// flatten renders a JSON value as plain text, so no escape sequence can hide a link or credential.
func flatten(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = flatten(item)
		}
		return strings.Join(parts, ", ")
	case map[string]any:
		parts := make([]string, 0, len(v))
		for _, key := range slices.Sorted(maps.Keys(v)) {
			parts = append(parts, key+": "+flatten(v[key]))
		}
		return strings.Join(parts, ", ")
	}
	return fmt.Sprint(value)
}

// printable keeps untrusted text on one bounded log line.
func printable(s string, limit int) string {
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= limit {
			b.WriteString("...")
			break
		}
		if unicode.IsPrint(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func loggedIn(raw json.RawMessage) bool {
	switch string(raw) {
	case "true", `"true"`, "1", `"1"`:
		return true
	}
	return false
}

func loginResult(result map[string]json.RawMessage, err error) (string, webhookEvent) {
	rejected := webhookEvent{Event: "authentication.rejected", Message: "TwojLimit login rejected. Check your credentials and account status."}
	var status *upstreamHTTPError
	if errors.As(err, &status) {
		switch status.status {
		case http.StatusTooManyRequests:
			return "", webhookEvent{Event: "authentication.rate_limited", Message: "TwojLimit temporarily limited login requests."}
		case http.StatusUnauthorized, http.StatusForbidden:
			return "", rejected
		}
	}
	if err != nil && !errors.Is(err, errRejected) {
		// Transient outages and cancelled requests do not start a cooldown.
		return "", webhookEvent{}
	}
	switch string(result["logged"]) {
	case "false", `"false"`, "0", `"0"`:
		return "", rejected
	}
	if err == nil && loggedIn(result["logged"]) {
		var token string
		if json.Unmarshal(result["authtoken"], &token) == nil && strings.TrimSpace(token) != "" {
			return token, webhookEvent{}
		}
	}
	return "", webhookEvent{Event: "authentication.unconfirmed", Message: "TwojLimit returned an inconclusive login response."}
}

func (p *TwojLimit) call(ctx context.Context, endpoint string, v url.Values) (map[string]json.RawMessage, error) {
	return p.callWithReservation(ctx, endpoint, v, nil)
}

func (p *TwojLimit) callWithReservation(ctx context.Context, endpoint string, v url.Values, reserve func() error) (map[string]json.RawMessage, error) {
	// A background balance check must be able to time out while waiting for a search.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case p.gate <- struct{}{}:
		defer func() { <-p.gate }()
	}
	if time.Now().Before(p.blocked) {
		return nil, errors.New("TwojLimit authentication cooldown")
	}
	if p.token == "" || time.Now().After(p.expires) {
		result, e := p.post(ctx, "login", url.Values{"login": {p.username}, "password": {p.password}, "device": {"twojlimitarr"}, "version": {"704"}})
		token, event := loginResult(result, e)
		if event.Event != "" {
			p.token = ""
			p.blocked = time.Now().Add(loginCooldown)
			p.Webhooks.notify(event)
			log.Printf("%s Provider calls paused for %s", event.Message, loginCooldown)
			return nil, errors.New("TwojLimit authentication failed")
		}
		if e != nil {
			return nil, e
		}
		p.token = token
		p.expires = time.Now().Add(20 * time.Minute)
	}
	v.Set("authtoken", p.token)
	v.Set("device", "twojlimitarr")
	v.Set("version", "704")
	if reserve != nil {
		if err := reserve(); err != nil {
			return nil, err
		}
	}
	return p.post(ctx, endpoint, v)
}
func (p *TwojLimit) Search(ctx context.Context, q string) ([]SearchRow, error) {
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
		return []SearchRow{}, nil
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
	out := []SearchRow{}
	for i, r := range rows {
		if i >= 100 {
			break
		}
		var v SearchRow
		var encoded string
		if json.Unmarshal(r["filename_long"], &v.Filename) != nil || json.Unmarshal(r["url_encoded"], &encoded) != nil {
			continue
		}
		var n json.Number
		if json.Unmarshal(r["filesize_bytes"], &n) != nil {
			continue
		}
		v.Size, e = n.Int64()
		if e != nil {
			continue
		}
		v.URL, e = url.PathUnescape(encoded)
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

func (p *TwojLimit) Balance(ctx context.Context) (int64, error) {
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
	return gibBytes(remaining)
}

var errFileUnavailable = errors.New("TwojLimit file is unavailable")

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

func (p *TwojLimit) Check(ctx context.Context, s Source) (FileQuote, error) {
	result, e := p.call(ctx, "files/check", url.Values{"url": {s.URL}})
	if e != nil {
		return FileQuote{}, e
	}
	// A session or account warning overrides both an offline link and a usable quote.
	if logged, ok := result["logged"]; ok && !loggedIn(logged) {
		return FileQuote{}, errors.New("unconfirmed TwojLimit session")
	}
	var message string
	if raw, ok := result["message"]; ok && json.Unmarshal(raw, &message) != nil {
		return FileQuote{}, errors.New("invalid TwojLimit file response")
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
		return FileQuote{}, errors.New("invalid TwojLimit file response")
	}
	if len(f.Size) > 0 {
		var size json.Number
		if json.Unmarshal(f.Size, &size) != nil {
			return FileQuote{}, errors.New("invalid TwojLimit file size")
		}
		if n, err := size.Int64(); err != nil || n <= 0 || n != s.Size {
			return FileQuote{}, errors.New("TwojLimit file size changed; search again")
		}
	}
	name := f.Full
	if name == "" {
		name = f.Filename
	}
	if name != "" && name != s.Filename {
		return FileQuote{}, errors.New("TwojLimit filename changed; search again")
	}
	if truth(f.Error) {
		p.logFileError("files/check", f.Error)
		if f.Hash == "" && fileUnavailable(f.Error, f.Message, message) {
			return FileQuote{}, errFileUnavailable
		}
		return FileQuote{}, errors.New("invalid TwojLimit file error")
	}
	if !successMessage(f.Message) || message != "" && !strings.EqualFold(message, "success") {
		return FileQuote{}, errors.New("unexpected TwojLimit file status")
	}
	if f.Hash == "" || name == "" {
		return FileQuote{}, errors.New("incomplete TwojLimit file response")
	}
	quote := FileQuote{Hash: f.Hash}
	switch string(f.Server) {
	case "1", `"1"`, "true":
		quote.Server = true
	case "", "null", "0", `"0"`, "false":
	default:
		return FileQuote{}, errors.New("invalid TwojLimit download mode")
	}
	// Older responses without a usable quote still work when limits are disabled.
	if charge, err := strconv.ParseInt(string(f.Charge), 10, 64); err == nil && charge >= 0 {
		quote.Charge = &charge
	}
	return quote, nil
}

func (p *TwojLimit) Download(ctx context.Context, hash string, reserve func() error) (string, error) {
	result, e := p.callWithReservation(ctx, "files/download", url.Values{"hash": {hash}, "mode": {"qnap"}}, reserve)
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
			return "", errServerRequired
		}
		p.logFileError("files/download", f.Error)
		return "", errors.New("TwojLimit could not generate download")
	}
	return f.URL, nil
}
func (p *TwojLimit) logFileError(endpoint string, raw json.RawMessage) {
	if !p.DetailedLogs || !truth(raw) {
		return
	}
	p.gate <- struct{}{}
	defer func() { <-p.gate }()
	log.Printf("TwojLimit %s refused the file: %s", endpoint, p.redact(raw))
}

type Sonarr struct {
	base, key string
	client    *http.Client
}

func NewSonarr(base, key string) *Sonarr {
	return &Sonarr{base: strings.TrimRight(base, "/"), key: key, client: apiClient()}
}
func (s *Sonarr) get(ctx context.Context, path string, out any) error {
	return requestJSON(ctx, s.client, http.MethodGet, s.base+"/api/v3/"+path, nil, s.key, out)
}
func (s *Sonarr) Series(ctx context.Context) ([]Series, error) {
	var out []Series
	e := s.get(ctx, "series", &out)
	return out, e
}

type episode struct {
	Title     string       `json:"title"`
	ID        int          `json:"id"`
	FileID    *int         `json:"episodeFileId"`
	File      *libraryFile `json:"episodeFile"`
	SeriesID  int          `json:"seriesId"`
	Season    int          `json:"seasonNumber"`
	Episode   int          `json:"episodeNumber"`
	Monitored bool         `json:"monitored"`
	HasFile   *bool        `json:"hasFile"`
	AirDate   string       `json:"airDateUtc"`
}

func (v episode) missing() bool {
	return v.Monitored && v.HasFile != nil && !*v.HasFile && (v.FileID == nil || *v.FileID == 0) && v.File == nil
}

func (v episode) upgrade(show Series) upgradeTarget {
	if !show.Monitored || show.TVDB <= 0 || show.ProfileID <= 0 || !v.Monitored || v.ID <= 0 ||
		v.HasFile == nil || !*v.HasFile || v.FileID == nil || *v.FileID <= 0 || v.File == nil || v.File.ID != *v.FileID || v.File.Quality.Quality.ID <= 0 {
		return upgradeTarget{}
	}
	return upgradeTarget{FileID: *v.FileID, QualityID: v.File.Quality.Quality.ID, ProfileID: show.ProfileID, EpisodeID: v.ID}
}

func (s *Sonarr) episodes(ctx context.Context, id int, files bool) ([]episode, error) {
	path := "episode?seriesId=" + strconv.Itoa(id)
	if files {
		path += "&includeEpisodeFile=true"
	}
	var eps []episode
	err := s.get(ctx, path, &eps)
	return eps, err
}

// Only a full series listing can establish exclusive ownership. A sibling
// with an unknown or contradictory file reference makes replacement unsafe.
func fileUses(eps []episode) map[int]int {
	uses := make(map[int]int)
	for _, ep := range eps {
		id := 0
		if ep.FileID != nil {
			id = *ep.FileID
		}
		if ep.File != nil {
			if ep.File.ID <= 0 || ep.FileID != nil && id != ep.File.ID {
				return nil
			}
			id = ep.File.ID
		}
		if id < 0 || ep.HasFile == nil || *ep.HasFile != (id > 0) {
			return nil
		}
		if id > 0 {
			uses[id]++
		}
	}
	return uses
}

func (s *Sonarr) QualityProfiles(ctx context.Context) (qualityProfiles, error) {
	return loadProfiles(ctx, s)
}

func (s *Sonarr) UpgradeTargets(ctx context.Context, show Series, profiles qualityProfiles) (upgradeTargets, error) {
	eps, err := s.episodes(ctx, show.ID, len(profiles) > 0)
	if err != nil {
		return nil, err
	}
	uses := fileUses(eps)
	targets := make(upgradeTargets)
	seen := make(map[[2]int]bool)
	for _, v := range eps {
		key := [2]int{v.Season, v.Episode}
		if v.SeriesID != show.ID || seen[key] {
			return nil, errSonarrCheck
		}
		seen[key] = true
		u := v.upgrade(show)
		if v.missing() || uses[u.FileID] == 1 && u.belowCutoff(profiles) {
			targets[key] = u
		}
	}
	return targets, nil
}

func (s *Sonarr) EligibleEpisode(ctx context.Context, src Source, show Series) (int, bool, error) {
	if src.isUpgrade() && src.validateUpgrade(ctx, s) != nil {
		return 0, false, nil
	}
	eps, e := s.episodes(ctx, src.SeriesID, src.isUpgrade())
	if e != nil {
		return 0, false, e
	}
	var match *episode
	for _, v := range eps {
		if v.SeriesID == src.SeriesID && v.Season == src.Season && v.Episode == src.Episode {
			if match != nil {
				return 0, false, nil
			}
			match = &v
		}
	}
	if match == nil {
		return 0, false, nil
	}
	if !src.isUpgrade() {
		return match.ID, match.missing(), nil
	}
	return match.ID, match.upgrade(show) == src.Upgrade && fileUses(eps)[src.Upgrade.FileID] == 1, nil
}
func (s *Sonarr) Candidates(ctx context.Context, since, now time.Time, allowed qualityProfiles) ([]Candidate, []Series, error) {
	shows, e := s.Series(ctx)
	if e != nil {
		return nil, nil, e
	}
	lookup := map[int]Series{}
	for _, v := range shows {
		if v.Monitored {
			lookup[v.ID] = v
		}
	}
	q := url.Values{"start": {since.Format(time.RFC3339)}, "end": {now.Format(time.RFC3339)}, "includeUnmonitored": {"false"}}
	if len(allowed) > 0 {
		q.Set("includeEpisodeFile", "true")
	}
	var eps []episode
	if e = s.get(ctx, "calendar?"+q.Encode(), &eps); e != nil {
		return nil, nil, e
	}
	out := []Candidate{}
	seen := map[string]bool{}
	for _, v := range eps {
		show, ok := lookup[v.SeriesID]
		aired, e := time.Parse(time.RFC3339, v.AirDate)
		target := v.upgrade(show)
		if !ok || (!v.missing() && !target.belowCutoff(allowed)) || e != nil || aired.Before(since) || aired.After(now) {
			continue
		}
		c := Candidate{Source: Source{Upgrade: target, SeriesID: v.SeriesID, TVDB: show.TVDB, Season: v.Season, Episode: v.Episode}, show: show}
		if !seen[c.Key()] {
			out = append(out, c)
			seen[c.Key()] = true
		}
	}
	return out, shows, nil
}
