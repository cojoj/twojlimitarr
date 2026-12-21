package adapter

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"time"
)

func send(w http.ResponseWriter, status int, body any, kind string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", kind)
	w.WriteHeader(status)
	if b, ok := body.([]byte); ok {
		_, _ = w.Write(b)
	} else {
		_ = json.NewEncoder(w).Encode(body)
	}
}
func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" && r.Method != "POST" {
		send(w, 405, map[string]any{"error": "method not allowed"}, "application/json")
		return
	}
	if r.URL.Path == "/health" {
		health := map[string]any{"enabled": false}
		ok := true
		if a.Discovery != nil {
			health, ok = a.Discovery.Health()
		}
		status := 200
		label := "ok"
		if !ok {
			status = 503
			label = "degraded"
		}
		send(w, status, map[string]any{"status": label, "version": Version, "downloads_enabled": a.Config.DownloadsEnabled, "discovery": health}, "application/json")
		return
	}
	p := r.URL.Query()
	key := r.Header.Get("X-Api-Key")
	if key == "" {
		key = p.Get("apikey")
	}
	// Arr sends the key in the query or header; authenticate before reading uploads.
	if subtle.ConstantTimeCompare([]byte(key), []byte(a.Config.APIKey)) != 1 || a.Config.APIKey == "" {
		log.Printf("%s: request from %s rejected, wrong or missing API key", printable(r.URL.Path, 64), r.RemoteAddr)
		send(w, 401, map[string]any{"status": false, "error": "API Key Incorrect"}, "application/json")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	var e error
	var body any
	kind := "application/json"
	switch r.URL.Path {
	case "/newznab/api":
		kind = "application/xml"
		switch p.Get("t") {
		case "caps":
			body, e = a.capabilities()
		case "get":
			kind = "application/x-nzb"
			body, e = a.Ticket(p.Get("id"))
		case "search", "tvsearch", "movie":
			var rows []Source
			offset, err := number(p, "offset")
			if err != nil {
				e = err
				break
			}
			limit, err := number(p, "limit")
			if err != nil {
				e = err
				break
			}
			if limit == 0 {
				limit = 100
			}
			limit = min(limit, 100)
			rows, e = a.Search(ctx, p)
			if e == nil {
				cat := 8000
				if p.Get("t") == "movie" {
					cat = 2000
				}
				if p.Get("t") == "tvsearch" {
					cat = 5000
				}
				if requested, _ := parseCategories(p.Get("cat")); len(requested) > 0 {
					cat = requested[0]
				}
				body, e = a.Feed(rows, offset, limit, len(rows) == 0 && p.Get("q") == "" && p.Get("tvdbid") == "" && p.Get("imdbid") == "" && p.Get("tmdbid") == "", cat)
			}
		default:
			e = errors.New("unsupported Newznab operation")
		}
	case "/api":
		var upload []byte
		if r.Method == "POST" {
			r.Body = http.MaxBytesReader(w, r.Body, 1024*1024)
			upload, e = readPost(r, p)
		}
		if e == nil {
			body, e = a.Sab(ctx, p, upload)
		}
	default:
		send(w, 404, map[string]any{"error": "not found"}, "application/json")
		return
	}
	if e != nil {
		// Clients get a fixed message; the log keeps the cause. Query strings are never logged: they carry the API key.
		log.Printf("%s %s failed: %v", r.URL.Path, printable(p.Get("t")+p.Get("mode"), 32), e)
		message := publicError(e)
		if r.URL.Path == "/newznab/api" {
			body, _ = xml.Marshal(struct {
				XMLName     xml.Name `xml:"error"`
				Code        string   `xml:"code,attr"`
				Description string   `xml:"description,attr"`
			}{Code: "900", Description: message})
			kind = "application/xml"
		} else {
			body = map[string]any{"status": false, "error": message}
		}
	}
	send(w, 200, body, kind)
}
func publicError(e error) string {
	// Only fixed, local messages may cross the API boundary.
	allowed := []string{"downloads are disabled", "invalid search number", "release is unknown; search again", "invalid release identifier", "not a valid TwojLimitarr reference", "unsupported download category", "unsupported search category", "invalid search query", "ID search is unavailable; use a title query", "TVDB search requires optional Sonarr configuration", "invalid download file", "only local reference URLs are supported", "episode is unmonitored or already exists in Sonarr", "Sonarr eligibility check failed", "invalid job identifier", "unknown job", "job is archived", "job cannot be paused", "job cannot be resumed", "unsupported job action", "unsupported queue action", "unsupported SABnzbd operation", "unsupported Newznab operation", "invalid request body", "request body too large", "unsupported request body"}
	for _, v := range allowed {
		if e.Error() == v {
			return v
		}
	}
	return "adapter request failed; upstream or state unavailable"
}
func readPost(r *http.Request, p url.Values) ([]byte, error) {
	// Prowlarr sends addurl as a bodyless POST with query parameters.
	if r.ContentLength == 0 {
		return nil, nil
	}
	kind, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if e != nil {
		return nil, errors.New("unsupported request body")
	}
	switch kind {
	case "multipart/form-data":
		reader, e := r.MultipartReader()
		if e != nil {
			return nil, errors.New("invalid request body")
		}
		var upload []byte
		for {
			part, e := reader.NextPart()
			if e == io.EOF {
				break
			}
			if e != nil {
				return nil, errors.New("invalid request body")
			}
			b, e := io.ReadAll(part)
			part.Close()
			if e != nil {
				return nil, errors.New("request body too large")
			}
			name := part.FormName()
			if part.FileName() != "" {
				if (name != "name" && name != "nzbfile") || upload != nil {
					return nil, errors.New("invalid request body")
				}
				upload = b
			} else if name != "apikey" {
				p.Set(name, string(b))
			}
		}
		return upload, nil
	case "application/x-www-form-urlencoded":
		b, e := io.ReadAll(r.Body)
		if e != nil {
			return nil, errors.New("request body too large")
		}
		v, e := url.ParseQuery(string(b))
		if e != nil {
			return nil, errors.New("invalid request body")
		}
		for k := range v {
			if k != "apikey" {
				p.Set(k, v.Get(k))
			}
		}
		return nil, nil
	default:
		return nil, errors.New("unsupported request body")
	}
}
