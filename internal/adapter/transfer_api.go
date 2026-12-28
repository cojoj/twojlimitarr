package adapter

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const balancePath = "/api/v1/balance"

type balanceReading struct {
	Bytes   int64     `json:"balance_bytes"`
	Checked time.Time `json:"checked_at"`
}

type balanceCache struct {
	slots   chan struct{}
	gate    chan struct{}
	reading balanceReading
	until   time.Time
}

// Only the reporting endpoint uses this cache. Preflight checks must
// always read the provider and reconcile the spending estimate themselves.
func (a *App) readBalance(ctx context.Context) (balanceReading, bool) {
	c := &a.balance
	check, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case <-check.Done():
		return balanceReading{}, false
	case c.gate <- struct{}{}:
		defer func() { <-c.gate }()
	}
	if check.Err() != nil {
		return balanceReading{}, false
	}
	if time.Now().Before(c.until) {
		return c.reading, !c.reading.Checked.IsZero()
	}
	n, err := a.Provider.Balance(check)
	now := time.Now()
	if err != nil || n < 0 {
		// Back off on upstream failures, never on a caller disconnect.
		if ctx.Err() == nil {
			c.reading = balanceReading{}
			c.until = now.Add(10 * time.Second)
		}
		return balanceReading{}, false
	}
	c.reading = balanceReading{Bytes: n, Checked: now.UTC()}
	c.until = now.Add(time.Minute)
	return c.reading, true
}

func (a *App) serveTransfers(w http.ResponseWriter, r *http.Request) {
	const jsonType = "application/json"
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		send(w, 405, map[string]string{"error": "method not allowed"}, jsonType)
		return
	}
	if r.URL.Path == balancePath {
		reading, ok := a.readBalance(r.Context())
		if !ok {
			w.Header().Set("Retry-After", "10")
			send(w, 502, map[string]string{"error": "TwojLimit balance unavailable"}, jsonType)
			return
		}
		send(w, 200, reading, jsonType)
		return
	}
	days := 7
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err == nil && params.Has("days") {
		days, err = strconv.Atoi(params.Get("days"))
	}
	if err != nil || len(params["days"]) > 1 || days < 1 || days > 90 {
		send(w, 400, map[string]string{"error": "days must be an integer from 1 to 90"}, jsonType)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	report, err := a.Queue.transferReport(ctx, days)
	if err != nil {
		send(w, 503, map[string]string{"error": "transfer statistics unavailable"}, jsonType)
		return
	}
	send(w, 200, report, jsonType)
}
