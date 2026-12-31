package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestWebhookConfig(t *testing.T) {
	for _, key := range []string{"WEBHOOK_TOKEN", "WEBHOOK_URL", "TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY"} {
		t.Setenv(key, "")
		t.Setenv(key+"_FILE", "")
	}
	t.Setenv("TWOJLIMIT_USERNAME", "fixture-user")
	t.Setenv("TWOJLIMIT_PASSWORD", "fixture-password")
	t.Setenv("ADAPTER_API_KEY", strings.Repeat("x", 32))
	t.Setenv("WEBHOOK_LOW_BALANCE_GIB", "")
	if err := os.Unsetenv("WEBHOOK_LOW_BALANCE_GIB"); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadConfig(); err != nil || NewWebhooks(c) != nil {
		t.Fatal("expected disabled webhooks", err)
	}

	const endpoint = "http://receiver:5678/hook/fixture-secret?test=1"
	dir := t.TempDir()
	for key, value := range map[string]string{"WEBHOOK_URL": endpoint, "WEBHOOK_TOKEN": "fixture-token"} {
		path := filepath.Join(dir, key)
		if err := os.WriteFile(path, []byte(value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(key+"_FILE", path)
	}
	t.Setenv("WEBHOOK_LOW_BALANCE_GIB", "0.5")
	c, err := LoadConfig()
	if err != nil || c.WebhookURL != endpoint || c.WebhookToken != "fixture-token" || c.WebhookLowBalance != gib/2 || c.Limits != (TransferLimits{}) {
		t.Fatal("unexpected webhook or spending configuration", err)
	}
	t.Setenv("WEBHOOK_URL", endpoint)
	if _, err := LoadConfig(); err == nil {
		t.Fatal("accepted both URL sources")
	}
	t.Setenv("WEBHOOK_URL_FILE", "")
	t.Setenv("WEBHOOK_TOKEN_FILE", "")
	for _, tc := range []struct{ endpoint, token, threshold string }{
		{"", "", "2"}, {"", "fixture-token", "2"}, {"file:///fixture-secret", "", "1"},
		{"http://user:fixture-secret@receiver", "", "1"}, {"https://receiver/#fixture-secret", "", "1"},
		{"https://receiver:99999", "", "1"}, {"https://receiver/%xxfixture-secret", "", "1"},
		{endpoint, "fixture-password", "1"}, {endpoint, strings.Repeat("x", 32), "1"},
		{endpoint, "fixture-token\r\nInjected: yes", "1"}, {endpoint, "", "0"}, {endpoint, "", "NaN"},
	} {
		t.Setenv("WEBHOOK_URL", tc.endpoint)
		t.Setenv("WEBHOOK_TOKEN", tc.token)
		t.Setenv("WEBHOOK_LOW_BALANCE_GIB", tc.threshold)
		if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "WEBHOOK") || strings.Contains(err.Error(), "fixture") {
			t.Fatal("expected a safe webhook configuration error", err)
		}
	}
}

func TestWebhookFailedSABDownload(t *testing.T) {
	a, p, _ := fixture(t)
	received := make(chan []byte, 2)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.RequestURI() != "/hook?test=1" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Authorization") != "Bearer fixture-token" || r.Header.Get("X-Api-Key") != "" {
			t.Error("unexpected webhook request")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		received <- body
		w.WriteHeader(http.StatusAccepted)
	}))
	defer receiver.Close()
	h := NewWebhooks(Config{WebhookURL: receiver.URL + "/hook?test=1", WebhookToken: "fixture-token"})
	a.Queue.Webhooks = h
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); h.Run(ctx, p) }()
	defer func() { cancel(); <-done }()
	server := httptest.NewServer(a)
	defer server.Close()
	params := url.Values{"mode": {"addurl"}, "name": {a.resultLink(source(t, a).ID)}}
	body := apiRequest(t, server.Client(), server.URL, a.Config.APIKey, "/api", strings.NewReader(params.Encode()), "application/x-www-form-urlencoded")
	var result struct {
		IDs []string `json:"nzo_ids"`
	}
	if err := json.Unmarshal(body, &result); err != nil || len(result.IDs) != 1 {
		t.Fatal("job submission failed", err)
	}
	id := result.IDs[0]
	p.err = errors.New("secret https://provider.example/fixture-secret")
	a.Queue.Process(ctx, id)
	if j := job(t, a, id); j.Status != "Failed" {
		t.Fatal(j.Status)
	}
	for _, event := range []string{"approval.required", "download.failed"} {
		select {
		case payload := <-received:
			var fields map[string]string
			if err := json.Unmarshal(payload, &fields); err != nil || len(fields) != 4 || fields["event"] != event || fields["job_id"] != id || event == "download.failed" && fields["message"] != job(t, a, id).Error {
				t.Fatal("wrong download notification", err)
			}
			if _, err := time.Parse(time.RFC3339Nano, fields["timestamp"]); err != nil || !strings.HasSuffix(fields["timestamp"], "Z") {
				t.Fatal("missing UTC event time")
			}
			for _, secret := range []string{testName, "https://", "fixture-", a.Config.APIKey} {
				if bytes.Contains(payload, []byte(secret)) {
					t.Fatal("private data in webhook")
				}
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing notification")
		}
	}
}

func TestWebhookAuthenticationCooldown(t *testing.T) {
	p := NewTwojLimit("fixture-user", "fixture-password")
	h := NewWebhooks(Config{WebhookURL: "https://receiver.test"})
	p.Webhooks = h
	status := 503
	p.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		return responseFor([]byte(`{"logged":false,"error":"fixture-private"}`), status, nil), nil
	})
	for i, code := range []int{503, 401, 401, 200} {
		status = code
		if i == 3 {
			p.blocked = time.Time{}
		}
		_, _ = p.Search(t.Context(), "private")
		want := []int{0, 1, 1, 2}[i]
		if len(h.events) != want {
			t.Fatalf("after login %d got %d events, want %d", i, len(h.events), want)
		}
	}
	for range 2 {
		event := <-h.events
		if event.Event != "authentication.rejected" || strings.Contains(event.Message, "fixture") {
			t.Fatal("unexpected login event")
		}
	}
}

func TestWebhookLoginReasons(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"forbidden", 403, "", "authentication.rejected"},
		{"explicit refusal", 200, `{"logged":false,"error":"private"}`, "authentication.rejected"},
		{"throttled", 429, "", "authentication.rate_limited"},
		{"maintenance", 200, `{"maintenance":true}`, "authentication.unconfirmed"},
		{"unidentified error", 200, `{"error":"private"}`, "authentication.unconfirmed"},
		{"missing token", 200, `{"logged":true}`, "authentication.unconfirmed"},
		{"null token", 200, `{"logged":true,"authtoken":null}`, "authentication.unconfirmed"},
		{"outage", 503, "", ""},
		{"broken JSON", 200, `{`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewTwojLimit("private-user", "private-password")
			p.token = "private-expired-token"
			p.Webhooks = NewWebhooks(Config{WebhookURL: "https://receiver.test"})
			logins := 0
			p.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(r.URL.Path, "/login") {
					t.Fatal("invalid login allowed a provider request")
				}
				logins++
				return responseFor([]byte(tc.body), tc.status, nil), nil
			})
			for range 2 {
				if _, err := p.Search(t.Context(), "private"); err == nil {
					t.Fatal("expected login to fail")
				}
			}
			if tc.want == "" {
				if logins != 2 || len(p.Webhooks.events) != 0 {
					t.Fatal("outage started a cooldown or generated an alert")
				}
				return
			}
			if logins != 1 || len(p.Webhooks.events) != 1 {
				t.Fatal("expected a single cooldown and alert")
			}
			e := <-p.Webhooks.events
			if e.Event != tc.want || strings.Contains(e.Message, "private") || tc.want != "authentication.rejected" && strings.Contains(e.Message, "credentials") {
				t.Fatal("wrong login diagnostic", e.Event)
			}
		})
	}
}

func TestWebhookBalance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := NewTwojLimit("fixture-user", "fixture-password")
		p.token, p.expires = "fixture-session", time.Now().Add(24*time.Hour)
		balances := []string{"invalid", "1", "0", "invalid", "0.5", "1.01", "0.5"}
		checks := 0
		p.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/api/rest/account" || checks >= len(balances) {
				t.Error("unexpected provider request")
				return nil, errors.New("unexpected request")
			}
			balance := balances[checks]
			checks++
			return responseFor([]byte(`{"account":{"transfer_left_gb":"`+balance+`"}}`), 200, nil), nil
		})
		h := NewWebhooks(Config{WebhookURL: "https://receiver.test", WebhookLowBalance: gib})
		var sent []webhookEvent
		h.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Authorization") != "" {
				t.Error("unexpected authentication header")
			}
			var event webhookEvent
			if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
				t.Error(err)
			}
			sent = append(sent, event)
			if len(sent) == 1 {
				return responseFor(nil, 503, nil), nil
			}
			return responseFor(nil, 204, nil), nil
		})
		go h.Run(ctx, p)
		synctest.Wait()
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		for range balances[2:] {
			h.refreshBalance()
			synctest.Wait()
		}
		cancel()
		synctest.Wait()
		if checks != len(balances) || len(sent) != 3 {
			t.Fatalf("got %d balance checks and %d notifications", checks, len(sent))
		}
		for i, want := range []int64{gib, 0, gib / 2} {
			e := sent[i]
			if e.Event != "balance.low" || e.BalanceBytes == nil || *e.BalanceBytes != want || e.ThresholdBytes != gib || e.Timestamp.IsZero() {
				t.Fatal("incorrect balance notification", e)
			}
		}
	})
}

type webhookBalances struct {
	*fakeProvider
	readings chan int64
	t        *testing.T
}

func (p *webhookBalances) Balance(context.Context) (int64, error) {
	select {
	case v := <-p.readings:
		return v, nil
	default:
		p.t.Error("unexpected balance check")
		return 0, errors.New("unexpected balance check")
	}
}

func TestWebhookReserveReadings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		readings []int64
		status   string
		want     []int64
	}{
		{"top-up then spend", []int64{9 * gib, 10*gib + int64(len(testData)), 10 * gib}, "Completed", []int64{9 * gib, 10 * gib}},
		{"reserve denial", []int64{12 * gib, 8 * gib}, "Failed", []int64{8 * gib}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, stub, _ := fixture(t)
				id := addJob(t, a)
				p := &webhookBalances{stub, make(chan int64, len(tc.readings)), t}
				for _, v := range tc.readings {
					p.readings <- v
				}
				h := NewWebhooks(Config{WebhookURL: "https://receiver.test", WebhookLowBalance: 10 * gib})
				q := a.Queue
				q.provider, q.Webhooks, q.limits.Reserve = p, h, 9*gib
				var balances []int64
				failures := 0
				h.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
					var event webhookEvent
					if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
						return nil, err
					}
					switch event.Event {
					case "balance.low":
						balances = append(balances, *event.BalanceBytes)
					case "download.failed":
						failures++
					}
					return responseFor(nil, 204, nil), nil
				})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go h.Run(ctx, p)
				synctest.Wait()
				q.Process(ctx, id)
				synctest.Wait()
				cancel()
				synctest.Wait()
				if got := job(t, a, id).Status; got != tc.status || len(p.readings) != 0 || !slices.Equal(balances, tc.want) {
					t.Fatalf("status %s, remaining readings %d, alerts %v", got, len(p.readings), balances)
				}
				if tc.status == "Failed" && (failures != 1 || p.resolves.Load() != 0) || tc.status == "Completed" && (failures != 0 || p.resolves.Load() != 1) {
					t.Fatal("notification changed spending or hid a job failure")
				}
			})
		})
	}
}

func TestWebhookTopUpDuringDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := &webhookBalances{&fakeProvider{}, make(chan int64, 1), t}
		h := NewWebhooks(Config{WebhookURL: "https://receiver.test", WebhookLowBalance: gib})
		release := make(chan struct{})
		var attempts atomic.Int32
		h.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				<-release
				return responseFor(nil, 503, nil), nil
			}
			return responseFor(nil, 204, nil), nil
		})
		p.readings <- 0
		go h.Run(ctx, p)
		synctest.Wait()
		for _, balance := range []int64{2 * gib, 0} {
			p.readings <- balance
			h.refreshBalance()
			synctest.Wait()
		}
		close(release)
		synctest.Wait()
		p.readings <- 0
		h.refreshBalance()
		synctest.Wait()
		if attempts.Load() != 2 {
			t.Fatal("late failure affected the newer alert", attempts.Load())
		}
	})
}

func TestWebhookBusyProvider(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewTwojLimit("fixture-user", "fixture-password")
		p.token, p.expires = "session", time.Now().Add(time.Hour)
		release := make(chan struct{})
		p.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(r.URL.Path, "/search") {
				t.Error("expired poll reached the provider")
				return nil, context.Canceled
			}
			<-release
			return responseFor([]byte(`{"search":{"search_result":[]}}`), 200, nil), nil
		})
		go p.Search(t.Context(), "fixture")
		synctest.Wait()
		h := NewWebhooks(Config{WebhookURL: "https://receiver.test", WebhookLowBalance: gib})
		var sent atomic.Int32
		h.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
			sent.Add(1)
			return responseFor(nil, 204, nil), nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); h.Run(ctx, p) }()
		synctest.Wait()
		for range 33 {
			h.notify(webhookEvent{Event: "download.failed"})
			synctest.Wait()
		}
		if sent.Load() != 33 {
			t.Error("a busy provider stalled unrelated deliveries")
		}
		time.Sleep(11 * time.Second)
		synctest.Wait()
		if len(h.reading) != 0 {
			t.Error("balance check exceeded its deadline waiting for the provider")
		}
		h.refreshBalance()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Error("shutdown waited for an unrelated search")
		}
		close(release)
	})
}

func TestWebhookDeliveryFailures(t *testing.T) {
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/fixture-secret" {
			http.Redirect(w, r, "/fixture-target", http.StatusTemporaryRedirect)
			return
		}
		http.Error(w, "fixture-body", 503)
	}))
	h := NewWebhooks(Config{WebhookURL: server.URL + "/fixture-secret", WebhookToken: "fixture-token"})
	event := webhookEvent{Event: "balance.low"}
	if h.deliver(t.Context(), event) || requests.Load() != 1 {
		t.Error("followed redirect or accepted redirect as success")
	}
	h.url = server.URL + "/fixture-error"
	if h.deliver(t.Context(), event) {
		t.Error("accepted HTTP failure")
	}
	server.Close()
	if h.deliver(t.Context(), event) || strings.Contains(logs.String(), "fixture") || !strings.Contains(logs.String(), "503") {
		t.Fatal("missing or unsafe diagnostics")
	}
}

func TestWebhookReceiverStalled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		h := NewWebhooks(Config{WebhookURL: "https://receiver.test"})
		var attempts atomic.Int32
		h.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			attempts.Add(1)
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		go h.Run(ctx, nil)
		event := webhookEvent{Event: "download.failed"}
		h.notify(event)
		synctest.Wait()
		for range cap(h.events) + 1 {
			h.notify(event)
		}
		if attempts.Load() != 1 {
			t.Fatal("producer waited on receiver")
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if attempts.Load() != 2 {
			t.Fatal("delivery did not time out")
		}
		cancel()
		synctest.Wait()
		if attempts.Load() != 2 {
			t.Fatal("queued work restarted after shutdown")
		}
	})
}
