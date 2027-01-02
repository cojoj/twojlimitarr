package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"fetchbay/internal/connector"
	"fetchbay/internal/upstream"
)

type webhookEvent struct {
	Event          string    `json:"event"`
	Timestamp      time.Time `json:"timestamp"`
	Message        string    `json:"message"`
	JobID          string    `json:"job_id,omitempty"`
	BalanceBytes   *int64    `json:"balance_bytes,omitempty"`
	ThresholdBytes int64     `json:"threshold_bytes,omitempty"`
}

type Webhooks struct {
	url, token string
	client     *http.Client
	events     chan webhookEvent
	refresh    chan struct{}
	reading    chan struct{}
	threshold  int64
	lowAlert   atomic.Pointer[int64]
}

func NewWebhooks(c Config) *Webhooks {
	if c.WebhookURL == "" {
		return nil
	}
	client := upstream.NewClient()
	client.Timeout = 5 * time.Second
	h := &Webhooks{
		url: c.WebhookURL, token: c.WebhookToken, client: client,
		events: make(chan webhookEvent, 32), threshold: c.WebhookLowBalance,
	}
	if h.threshold > 0 {
		h.refresh = make(chan struct{}, 1)
		h.reading = make(chan struct{}, 1)
	}
	return h
}

// Callers may hold the queue or login lock. Never wait for the receiver.
func (h *Webhooks) notify(event webhookEvent) bool {
	if h == nil {
		return false
	}
	event.Timestamp = time.Now().UTC()
	select {
	case h.events <- event:
		return true
	default:
		log.Printf("webhook queue full, dropped %s", event.Event)
		return false
	}
}

func (h *Webhooks) reviewRequired(j Job) {
	if j.needsApproval() {
		h.notify(webhookEvent{Event: "approval.required", JobID: j.ID, Message: "A download needs administrator review."})
	}
}

func (h *Webhooks) refreshBalance() {
	if h == nil || h.refresh == nil {
		return
	}
	select {
	case h.refresh <- struct{}{}:
	default:
	}
}

func (h *Webhooks) Run(ctx context.Context, provider connector.BalanceReader) {
	if provider != nil && h.threshold > 0 {
		var poller sync.WaitGroup
		poller.Go(func() { h.pollBalance(ctx, provider) })
		defer poller.Wait()
	}
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case event := <-h.events:
			if !h.deliver(ctx, event) && event.BalanceBytes != nil {
				// A late failure must not clear a newer alert after a top-up.
				h.lowAlert.CompareAndSwap(event.BalanceBytes, nil)
			}
		}
	}
}

func (h *Webhooks) pollBalance(ctx context.Context, provider connector.BalanceReader) {
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()
	h.refreshBalance()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-h.refresh:
		}
		check, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := h.readBalance(check, provider)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Print("webhook balance check failed")
		}
	}
}

func (h *Webhooks) readBalance(ctx context.Context, provider connector.BalanceReader) (int64, error) {
	if h == nil || h.threshold == 0 {
		return provider.Balance(ctx)
	}
	// Serialize the read and handoff so preflight and polling observations
	// reach the sender in order, even while the receiver is busy.
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case h.reading <- struct{}{}:
		defer func() { <-h.reading }()
	}
	balance, err := provider.Balance(ctx)
	if err != nil {
		return 0, err
	}
	if balance > h.threshold {
		h.lowAlert.Store(nil)
	} else if h.lowAlert.CompareAndSwap(nil, &balance) {
		if !h.notify(webhookEvent{
			Event:        "balance.low",
			Message:      "TwojLimit standard transfer balance is low.",
			BalanceBytes: &balance, ThresholdBytes: h.threshold,
		}) {
			h.lowAlert.Store(nil)
		}
	}
	return balance, nil
}

func (h *Webhooks) deliver(ctx context.Context, event webhookEvent) bool {
	// Errors can contain the secret URL. Only log the event name and HTTP status.
	body, err := json.Marshal(event)
	if err != nil {
		log.Printf("webhook encoding failed for %s", event.Event)
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url, bytes.NewReader(body))
	if err != nil {
		log.Printf("invalid webhook request for %s", event.Event)
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Fetchbay/"+Version)
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("webhook delivery failed for %s", event.Event)
		}
		return false
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("webhook delivery failed for %s (HTTP %d)", event.Event, resp.StatusCode)
		return false
	}
	return true
}
