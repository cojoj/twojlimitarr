// Package upstream provides bounded JSON requests with sanitized transport errors.
package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"
)

type HTTPError struct{ Status int }

func (e *HTTPError) Error() string {
	return fmt.Sprintf("upstream returned HTTP %d", e.Status)
}

const Timeout = 30 * time.Second

func NewClient() *http.Client {
	return &http.Client{Timeout: Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("API redirects are not supported") }}
}
func RequestJSON(ctx context.Context, version string, client *http.Client, method, target string, form url.Values, key string, out any, limit int64) error {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, e := http.NewRequestWithContext(ctx, method, target, body)
	if e != nil {
		return errors.New("invalid upstream request")
	}
	req.Header.Set("User-Agent", "Fetchbay/"+version)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if key != "" {
		req.Header.Set("X-Api-Key", key)
	}
	return DoJSON(client, req, out, limit)
}

func DoJSON(client *http.Client, req *http.Request, out any, limit int64, extraStatus ...int) error {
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
		return &HTTPError{Status: resp.StatusCode}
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
