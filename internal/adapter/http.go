package adapter

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	errInvalidBody     clientError = "invalid request body"
	errBodyTooLarge    clientError = "request body too large"
	errUnsupportedBody clientError = "unsupported request body"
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
	if servePage(w, r) {
		return
	}
	workspace := workspacePath(r.URL.Path)
	p := r.URL.Query()
	transferAPI := r.URL.Path == balancePath || r.URL.Path == "/api/v1/transfers" || r.URL.Path == attemptsPath
	approvalAPI := r.URL.Path == approvalsPath || strings.HasPrefix(r.URL.Path, approvalsPath+"/")
	importAPI := r.URL.Path == importsPath || strings.HasPrefix(r.URL.Path, importsPath+"/")
	key := r.Header.Get("X-Api-Key")
	if key == "" && !workspace && !transferAPI && !approvalAPI && !importAPI {
		key = p.Get("apikey")
	}
	if r.URL.Path == "/health" && key == "" {
		a.health(w, false)
		return
	}
	if a.failures.blocked(r.RemoteAddr, false) {
		limited(w)
		return
	}
	// Slow balance refreshes and their waiters must leave Arr requests available.
	slots := a.requests
	if r.URL.Path == balancePath {
		slots = a.balance.slots
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		limited(w)
		return
	}
	role := a.Config.authenticate(key)
	// Signed URLs grant only get for a specific source. Never widen them
	// to other routes or renew their expiry on conversion to an NZB.
	signed := r.URL.Path == "/newznab/api" && (p.Has("sig") || p.Has("expires"))
	if (signed && !a.validLink(p)) || (!signed && role == anonymous) {
		if a.failures.blocked(r.RemoteAddr, true) {
			limited(w)
			return
		}
		log.Print("request rejected, wrong or missing API key or expired reference")
		send(w, 401, map[string]any{"status": false, "error": "API Key Incorrect or invalid reference"}, "application/json")
		return
	}
	if workspace {
		if role != adminAccess {
			forbidden(w)
			return
		}
		a.serveWorkspace(w, r)
		return
	}
	if r.URL.Path == "/health" || transferAPI || approvalAPI || importAPI {
		if role != adminAccess {
			forbidden(w)
			return
		}
		if importAPI {
			a.serveImports(w, r)
			return
		}
		if approvalAPI {
			a.serveApprovals(w, r)
			return
		}
		if transferAPI {
			a.serveTransfers(w, r)
			return
		}
		a.health(w, true)
		return
	}
	if r.URL.Path == "/api" && role != adminAccess && role != downloadAccess {
		forbidden(w)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	var e error
	var body any
	kind := "application/json"
	switch r.URL.Path {
	case "/newznab/api":
		body, kind, e = a.newznab(ctx, p, signed)
	case "/api":
		var upload []byte
		if r.Method == "POST" {
			r.Body = http.MaxBytesReader(w, r.Body, 1024*1024)
			upload, e = readPost(r, p)
		}
		if e == nil {
			if !a.allowSab(role, r, p) {
				forbidden(w)
				return
			}
			body, e = a.Sab(ctx, p, upload)
		}
	default:
		send(w, 404, map[string]any{"error": "not found"}, "application/json")
		return
	}
	if e != nil {
		// Log only fixed messages. Query parameters may contain credentials.
		message := publicError(e)
		log.Printf("%s request failed: %s", r.URL.Path, message)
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

// Use only fixed messages. Wrapped errors can include credentials or signed URLs.
type clientError string

func (e clientError) Error() string { return string(e) }

func publicError(err error) string {
	if err == errReview || err == errNoQuote {
		return err.Error()
	}
	if message, ok := err.(clientError); ok {
		return message.Error()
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
		return nil, errUnsupportedBody
	}
	switch kind {
	case "multipart/form-data":
		reader, e := r.MultipartReader()
		if e != nil {
			return nil, errInvalidBody
		}
		var upload []byte
		for {
			part, e := reader.NextPart()
			if e == io.EOF {
				break
			}
			if e != nil {
				return nil, errInvalidBody
			}
			b, e := io.ReadAll(part)
			part.Close()
			if e != nil {
				return nil, errBodyTooLarge
			}
			name := part.FormName()
			if part.FileName() != "" {
				if (name != "name" && name != "nzbfile") || upload != nil {
					return nil, errInvalidBody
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
			return nil, errBodyTooLarge
		}
		v, e := url.ParseQuery(string(b))
		if e != nil {
			return nil, errInvalidBody
		}
		for k := range v {
			if k != "apikey" {
				p.Set(k, v.Get(k))
			}
		}
		return nil, nil
	default:
		return nil, errUnsupportedBody
	}
}

func (a *App) health(w http.ResponseWriter, detailed bool) {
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
	if !detailed {
		send(w, status, map[string]string{"status": label}, "application/json")
		return
	}
	send(w, status, map[string]any{"status": label, "version": Version, "downloads_enabled": a.Config.DownloadsEnabled, "discovery": health}, "application/json")
}
