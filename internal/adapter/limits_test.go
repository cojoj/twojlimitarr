package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDownloadBudgetAfterMidnightLogin(t *testing.T) {
	a, _ := standalone(t)
	rows, err := a.Search(t.Context(), url.Values{"q": {"fixture"}})
	if err != nil || len(rows) < 2 {
		t.Fatal("missing fixtures", err)
	}
	now := time.Date(2026, 12, 21, 23, 59, 59, 0, warsaw)
	q := a.Queue
	q.now = func() time.Time { return now }
	q.limits.Daily = gib
	p := NewTwojLimit("fixture-user", "fixture-password")
	p.token, p.expires = "session", time.Now().Add(time.Hour)
	q.provider = p
	var downloads int
	p.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/api/rest/files/check":
			if err := r.ParseForm(); err != nil {
				return nil, err
			}
			for _, src := range rows[:2] {
				if src.URL == r.Form.Get("url") {
					body = fmt.Sprintf(`{"file":{"filename":%q,"hash":"fixture","chargeuser":%d}}`, src.Filename, gib)
				}
			}
			// Force authentication between the quote and the first paid request.
			if downloads == 0 {
				p.expires = time.Time{}
			}
		case "/api/rest/login":
			now = now.Add(2 * time.Second)
			body = `{"logged":true,"authtoken":"new-session"}`
		case "/api/rest/files/download":
			downloads++
			body = `{"file":{"url":"https://direct.twojlimit.pl/fixture"}}`
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		return responseFor([]byte(body), 200, nil), nil
	})
	for i, src := range rows[:2] {
		id, err := q.Add(t.Context(), src.ID, false, "")
		if err != nil {
			t.Fatal(err)
		}
		q.Process(t.Context(), id)
		j := job(t, a, id)
		if i == 0 && j.Status != "Completed" || i == 1 && (j.Status != "Paused" || j.RetryAt == 0) {
			t.Errorf("job %d: %s %s", i, j.Status, j.Error)
		}
	}
	if downloads != 1 || now.Day() != 22 {
		t.Fatalf("%d download requests after midnight with a one-file budget", downloads)
	}
}

func TestWaitForDownloadRequestWindow(t *testing.T) {
	for _, zone := range []*time.Location{warsaw, time.UTC} {
		t.Run(zone.String(), func(t *testing.T) {
			a, p, _ := fixture(t)
			id := addJob(t, a)
			q := a.Queue
			if zone == warsaw {
				q.limits.Daily = int64(len(testData))
			} else {
				q.dailyBytes = int64(len(testData))
			}
			midnight := time.Date(2026, 10, 26, 0, 0, 0, 0, zone)
			q.Webhooks = NewWebhooks(Config{WebhookURL: "https://receiver.test", WebhookLowBalance: gib})
			now := midnight.Add(-apiTimeout)
			q.now = func() time.Time { return now }
			q.Process(t.Context(), id)
			if j := job(t, a, id); j.Status != "Paused" || j.RetryAt != midnight.Unix() || p.resolves.Load() != 0 {
				t.Fatalf("expected a wait until midnight, got %s %d", j.Status, j.RetryAt)
			}
			if len(q.Webhooks.events) != 0 || len(q.Webhooks.refresh) != 0 {
				t.Fatal("budget wait triggered a notification or balance check")
			}
			var n int
			if err := a.Store.db.QueryRow("SELECT (SELECT count(*) FROM budget)+(SELECT count(*) FROM transfer_attempts)").Scan(&n); err != nil || n != 0 {
				t.Fatal("reserved transfer while waiting", n, err)
			}
			now = midnight
			q.Process(t.Context(), id)
			if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != 1 {
				t.Fatalf("expected one download after midnight, got %s", j.Status)
			}
		})
	}
}

func TestMidnightDuringBudgetCommit(t *testing.T) {
	for _, zone := range []*time.Location{warsaw, time.UTC} {
		t.Run(zone.String(), func(t *testing.T) {
			a, p, _ := fixture(t)
			id := addJob(t, a)
			if err := a.Store.Mutate(id, func(j *Job) error { j.Status = "Downloading"; return nil }); err != nil {
				t.Fatal(err)
			}
			q := a.Queue
			// Enough balance for one submission, including the rounding margin.
			q.limits.Reserve = 100*gib - (gib+99)/100 - int64(len(testData))
			if zone == warsaw {
				q.limits.Daily = gib
			} else {
				q.dailyBytes = gib
			}
			now := time.Date(2026, 12, 21, 23, 59, 59, 0, zone).Add(-apiTimeout)
			q.now = func() time.Time {
				before := now
				now = now.Add(apiTimeout + 2*time.Second)
				return before
			}
			src := source(t, a)
			if _, err := q.resolve(t.Context(), id, &src, false); err == nil || p.resolves.Load() != 0 {
				t.Fatal("sent a download using yesterday's reservation")
			}
			var evidence int
			if err := a.Store.db.QueryRow("SELECT count(*) FROM retry_files").Scan(&evidence); err != nil || evidence != 0 || !a.Store.neverSubmitted(job(t, a, id)) {
				t.Fatal("cancelled reservation counted as possible charge", evidence, err)
			}
			if _, err := q.resolve(t.Context(), id, &src, false); err != nil || p.resolves.Load() != 1 {
				t.Fatal("fresh reservation failed", err)
			}
		})
	}
}

type cancelDuringCheck struct {
	*fakeProvider
	cancel context.CancelFunc
}

func (p cancelDuringCheck) Check(context.Context, Source) (FileQuote, error) {
	p.cancel()
	return FileQuote{}, context.Canceled
}

func TestRetryInterruptedBeforeReservation(t *testing.T) {
	a, p, _ := fixture(t)
	id := addJob(t, a)
	q := a.Queue
	q.limits.Daily = gib
	q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		return responseFor(nil, http.StatusForbidden, nil), nil
	})
	q.Process(t.Context(), id)
	if job(t, a, id).Status != "Failed" || p.resolves.Load() != 1 {
		t.Fatal("expected failure after acceptance")
	}
	approveRetry(t, a, id)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	q.provider = cancelDuringCheck{p, cancel}
	q.Process(ctx, id)
	if j := job(t, a, id); j.Status != "Queued" || j.Error != "" || p.resolves.Load() != 1 {
		t.Fatalf("interrupted during retry preflight: %s %s", j.Status, j.Error)
	}
}

func TestInterruptedDirectUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name, status          string
		started, server, hold bool
	}{
		{"shutdown after submission", "Queued", true, false, true},
		{"crash during download", "Downloading", true, false, true},
		{"never started", "Queued", false, false, false},
		{"submitted server job", "Downloading", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p, _ := fixture(t)
			id := addJob(t, a)
			// v0.5.0 could submit a direct request without recording an attempt.
			if err := a.Store.Mutate(id, func(j *Job) error {
				j.Status = tc.status
				if tc.started {
					j.Started = time.Now().Add(-time.Minute)
				}
				if tc.server {
					j.Server = &ServerTransfer{ID: "42", Submitted: j.Started}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := a.Store.db.Exec("ALTER TABLE releases DROP COLUMN last_seen; PRAGMA user_version=4"); err != nil {
				t.Fatal(err)
			}
			reopenStore(t, a)
			reopenStore(t, a)
			j := job(t, a, id)
			if tc.server {
				if j.Status != "Queued" || j.Server == nil || j.Server.ID != "42" {
					t.Fatal("lost server polling state", j)
				}
				return
			}
			if tc.hold {
				a.Queue.Process(t.Context(), id)
				if j.Status != "Failed" || !strings.Contains(j.Error, "check TwojLimit") || p.resolves.Load() != 0 {
					t.Fatal("interrupted direct request was not held for review", j.Status, j.Error, p.resolves.Load())
				}
				approveRetry(t, a, id)
			}
			a.Queue.Process(t.Context(), id)
			if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != 1 {
				t.Fatal("safe direct request did not complete", j.Status, p.resolves.Load())
			}
		})
	}
}

func TestDirectRestartAfterFallback(t *testing.T) {
	for _, mode := range []string{"unlimited", "UTC", "GiB"} {
		for _, stage := range []string{"preflight", "submission", "accepted"} {
			t.Run(mode+"/"+stage, func(t *testing.T) {
				a, p, _ := fixture(t)
				p.rows = hostRows(testName)
				a = hostApp(a)
				id := addJob(t, a)
				q := a.Queue
				q.Webhooks = NewWebhooks(Config{WebhookURL: "https://receiver.test"})
				switch mode {
				case "UTC":
					q.dailyBytes = gib
				case "GiB":
					q.limits.Daily = gib
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				api := NewTwojLimit("fixture-user", "fixture-password")
				api.token, api.expires = "session", time.Now().Add(time.Hour)
				q.provider = api
				posts := 0
				api.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/api/rest/files/check":
						if stage == "preflight" && ctx.Err() == nil {
							cancel()
							return nil, context.Canceled
						}
						if stage != "preflight" && r.FormValue("url") == p.rows[3].URL {
							return responseFor([]byte(`{"file":{"error":"gone"}}`), 200, nil), nil
						}
						body := fmt.Sprintf(`{"file":{"hash":"fixture","filename":%q,"chargeuser":17}}`, testName)
						return responseFor([]byte(body), 200, nil), nil
					case "/api/rest/files/download":
						posts++
						if stage == "submission" {
							cancel()
							return nil, context.Canceled
						}
						return responseFor([]byte(`{"file":{"url":"https://direct.twojlimit.pl/fixture"}}`), 200, nil), nil
					default:
						t.Fatal(r.URL.Path)
						return nil, nil
					}
				})
				if stage == "accepted" {
					q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
						cancel()
						return nil, context.Canceled
					})
				}
				q.Process(ctx, id)
				if ctx.Err() == nil {
					t.Fatal("interruption was not reached")
				}
				// Keep the real shutdown state for UTC. Simulate a crash in the other modes.
				if mode != "UTC" {
					if err := a.Store.Mutate(id, func(j *Job) error {
						j.Status, j.Error, j.RecoveryPending = "Downloading", "", false
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				for range 2 {
					reopenStore(t, a)
					if err := a.Store.NotifyRecovered(q.Webhooks); err != nil {
						t.Fatal(err)
					}
				}
				q.Process(t.Context(), id)
				j := job(t, a, id)
				if posts != 1 {
					t.Fatalf("got %d paid requests across restart", posts)
				}
				if stage == "preflight" {
					if j.Status != "Completed" || len(q.Webhooks.events) != 0 {
						t.Fatal("unsubmitted job did not recover", j.Status, j.Error)
					}
				} else if j.Status != "Failed" || !strings.Contains(j.Error, "check TwojLimit") {
					t.Fatal("submitted job was not held for review", j.Status, j.Error)
				} else if len(q.Webhooks.events) != 2 || (<-q.Webhooks.events).Event != "approval.required" {
					t.Fatal("expected one approval and one failure alert across two restarts")
				} else if event := <-q.Webhooks.events; event.Event != "download.failed" || event.JobID != id || !strings.Contains(event.Message, "Check TwojLimit") {
					t.Fatal("wrong recovery alert", event)
				}
			})
		}
	}
}

func TestCombinedReservationRollback(t *testing.T) {
	a, p, _ := fixture(t)
	id := addJob(t, a)
	q := a.Queue
	q.dailyBytes = int64(len(testData))
	q.limits.Reserve = gib
	if _, err := a.Store.db.Exec("CREATE TRIGGER simulate_error BEFORE INSERT ON transfer_attempts BEGIN SELECT RAISE(ABORT,'write failure'); END;"); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Failed" || p.resolves.Load() != 0 {
		t.Fatal("failed write allowed download")
	}
	if _, err := a.Store.db.Exec("DROP TRIGGER simulate_error"); err != nil {
		t.Fatal(err)
	}
	if err := q.Action(id, "resume", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Completed" || p.resolves.Load() != 1 {
		t.Fatalf("UTC budget consumed before request: %s", j.Error)
	}
}

func TestAutomationTransferSettings(t *testing.T) {
	for _, key := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY"} {
		t.Setenv(key, strings.Repeat("fixture-", 8))
	}
	for _, app := range []string{"SONARR", "RADARR"} {
		t.Setenv(app+"_URL", "http://fixture")
		t.Setenv(app+"_API_KEY", app+"-fixture")
	}
	for _, flag := range []string{"SONARR_QUALITY_UPGRADES_ENABLED", "RADARR_QUALITY_UPGRADES_ENABLED", "ARR_FAILURE_RECOVERY_ENABLED"} {
		t.Run(flag, func(t *testing.T) {
			t.Setenv(flag, "true")
			t.Run("file sizes and approval threshold", func(t *testing.T) {
				t.Setenv("DAILY_TRANSFER_BYTES", "4096")
				t.Setenv("TRANSFER_APPROVAL_THRESHOLD_GIB", "10")
				if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), flag) || !strings.Contains(err.Error(), "MIN_TRANSFER_REMAINING_GIB") {
					t.Fatal("expected a quoted transfer protection requirement", err)
				}
			})
			t.Setenv("MIN_TRANSFER_REMAINING_GIB", "50")
			c, err := LoadConfig()
			if err != nil || c.Limits != (TransferLimits{Reserve: 50 * gib}) || c.DailyBytes != 0 {
				t.Fatal("reserve alone should enable automation without daily caps", c.Limits, err)
			}
		})
	}
}

func TestTransferSettings(t *testing.T) {
	t.Setenv("TMDB_ACCESS_TOKEN", "")
	t.Setenv("TMDB_ACCESS_TOKEN_FILE", "")
	for _, key := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY"} {
		t.Setenv(key, strings.Repeat("fixture-", 8))
	}
	t.Setenv("DAILY_TRANSFER_LIMIT_GIB", "10.5")
	t.Setenv("MIN_TRANSFER_REMAINING_GIB", "50")
	t.Setenv("TRANSFER_APPROVAL_THRESHOLD_GIB", "3.25")
	c, err := LoadConfig()
	if err != nil || c.Limits != (TransferLimits{Daily: 10*gib + gib/2, Reserve: 50 * gib}) || c.ApprovalThreshold != 3*gib+gib/4 {
		t.Fatalf("limits %+v: %v", c.Limits, err)
	}
	t.Run("conflicting daily limits", func(t *testing.T) {
		t.Setenv("DAILY_TRANSFER_BYTES", "4096")
		if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "DAILY_TRANSFER_BYTES") {
			t.Fatal("accepted overlapping daily limits", err)
		}
	})
	for _, key := range []string{"DAILY_TRANSFER_LIMIT_GIB", "MIN_TRANSFER_REMAINING_GIB", "TRANSFER_APPROVAL_THRESHOLD_GIB"} {
		for _, bad := range []string{"", "0", "-1", "1e4", "NaN", "8589934592", "1.0000000001", "2.", "0.5x"} {
			t.Run(key+"/"+bad, func(t *testing.T) {
				t.Setenv(key, bad)
				if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), key) {
					t.Fatalf("invalid setting %q: %v", bad, err)
				}
			})
		}
	}
}

func TestTransferMigrationFromSchemaThree(t *testing.T) {
	a, _, _ := fixture(t)
	link := a.resultLink(source(t, a).ID)
	now := time.Now()
	if err := reserveUTC(a.Store.db, now, 7, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.db.Exec("DROP TABLE transfer_attempts; ALTER TABLE releases DROP COLUMN last_seen; PRAGMA user_version=3"); err != nil {
		t.Fatal(err)
	}
	path := strings.TrimSuffix(a.Store.lockFile.Name(), ".lock")
	a.Store.Close()
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a.Store = s
	if _, err := a.referenceURL(link); err != nil {
		t.Fatal("lost signed link on upgrade", err)
	}
	if reserveUTC(s.db, now, 4, 10) == nil || reserveUTC(s.db, now, 3, 10) != nil {
		t.Fatal("lost existing UTC budget on upgrade")
	}
	if _, err := reserveTransfer(s.db, "new-job", 1, 1, now); err != nil {
		t.Fatal("new budget unavailable after upgrade", err)
	}
}

func TestTransferPreflight(t *testing.T) {
	both := TransferLimits{Daily: gib, Reserve: 5 * gib}
	reserve := TransferLimits{Reserve: 50 * gib}
	for _, tc := range []struct {
		name                string
		limits              TransferLimits
		quote, balance      string
		accounts, downloads int32
		reason              string
	}{
		{"disabled", TransferLimits{}, "", "", 0, 1, ""},
		{"daily only", TransferLimits{Daily: gib}, "1073741824", "", 0, 1, ""},
		{"one byte over", both, "1073741825", "", 0, 0, "entire daily"},
		{"reserve only", reserve, "1073741824", "51.00", 1, 0, "minimum remaining"},
		{"reserve large quote", reserve, fmt.Sprint(15 * gib), "65.02", 1, 1, ""},
		{"reserve missing quote", reserve, "", "100", 0, 0, "valid transfer cost"},
		{"reserve account offline", reserve, "1", "", 1, 0, "verify"},
		{"reserve free", reserve, "0", "", 0, 1, ""},
		{"with margin", both, "1073741824", "6.02", 1, 1, ""},
		{"invalid balance", both, "1", "NaN", 1, 0, "verify"},
		{"account offline", both, "1", "", 1, 0, "verify"},
		{"missing", both, "", "", 0, 0, "valid transfer cost"},
		{"negative", both, "-1", "", 0, 0, "valid transfer cost"},
		{"null", both, "null", "", 0, 0, "valid transfer cost"},
		{"overflow", both, "9223372036854775808", "", 0, 0, "valid transfer cost"},
		{"free", both, "0", "", 0, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := fixture(t)
			id := addJob(t, a)
			var accounts, downloads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || (r.URL.Path != "/login" && r.FormValue("authtoken") != "session") {
					t.Error("invalid provider request")
				}
				switch r.URL.Path {
				case "/login":
					fmt.Fprint(w, `{"logged":true,"authtoken":"session"}`)
				case "/files/check":
					f := map[string]any{"filename": testName, "hash": "fixture"}
					if tc.quote != "" {
						f["chargeuser"] = json.RawMessage(tc.quote)
					}
					json.NewEncoder(w).Encode(map[string]any{"file": f})
				case "/account":
					accounts.Add(1)
					if tc.balance == "" {
						w.WriteHeader(503)
						return
					}
					fmt.Fprintf(w, `{"account":{"transfer_left_gb":%q,"premium_left_gb":"100","bonus_left_gb":"100"}}`, tc.balance)
				case "/files/download":
					downloads.Add(1)
					if r.FormValue("hash") != "fixture" {
						t.Error("lost quote hash")
					}
					fmt.Fprint(w, `{"file":{"url":"https://direct.twojlimit.pl/fixture"}}`)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
			}))
			defer server.Close()
			p := NewTwojLimit("fixture-user", "fixture-password")
			p.base = server.URL + "/"
			a.Queue.provider, a.Queue.limits = p, tc.limits
			a.Queue.Process(t.Context(), id)
			j := job(t, a, id)
			if accounts.Load() != tc.accounts || downloads.Load() != tc.downloads || (j.Status == "Completed") != (tc.downloads == 1) || !strings.Contains(j.Error, tc.reason) {
				t.Fatalf("accounts=%d downloads=%d status=%s error=%q", accounts.Load(), downloads.Load(), j.Status, j.Error)
			}
		})
	}
}

func TestDailyPauseAcrossWarsawMidnight(t *testing.T) {
	a, p := standalone(t)
	rows, err := a.Search(t.Context(), url.Values{"q": {"fixture"}})
	if err != nil || len(rows) < 4 {
		t.Fatal(err)
	}
	// Warsaw changes to summer time during this 23-hour calendar day.
	now := time.Date(2026, 3, 28, 23, 0, 0, 0, time.UTC)
	q := a.Queue
	q.now = func() time.Time { return now }
	q.limits.Daily = int64(len(testData)) + 1
	var ids []string
	for i, src := range rows[:4] {
		if i == 3 {
			src.Size = 1
			q.validate = nil
			q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
				return responseFor(testData[:1], 200, nil), nil
			})
			src, err = a.Store.SaveSource(src)
			if err != nil {
				t.Fatal(err)
			}
		}
		id, err := q.Add(t.Context(), src.ID, false, "")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		q.Process(t.Context(), id)
		if i == 0 {
			if err := q.Action(id, "delete", true); err != nil {
				t.Fatal(err)
			}
		}
	}
	if p.resolves.Load() != 2 || job(t, a, ids[3]).Status != "Completed" {
		t.Fatal("smaller job could not use remaining byte")
	}
	q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		return responseFor(testData, 200, nil), nil
	})
	v, err := a.Sab(t.Context(), url.Values{"mode": {"queue"}}, nil)
	b, _ := json.Marshal(v)
	if err != nil || !strings.Contains(string(b), "daily transfer limit reached") {
		t.Fatalf("missing pause reason: %s %v", b, err)
	}
	if err := q.Action(ids[2], "pause", false); err != nil {
		t.Fatal(err)
	}
	now = now.Add(23*time.Hour - time.Second)
	q.Process(t.Context(), ids[1])
	if p.resolves.Load() != 2 || job(t, a, ids[1]).Status != "Paused" {
		t.Fatal("premature retry")
	}
	now = now.Add(time.Second)
	q.Process(t.Context(), ids[2])
	q.Process(t.Context(), ids[1])
	if p.resolves.Load() != 3 || job(t, a, ids[1]).Status != "Completed" || job(t, a, ids[2]).Status != "Paused" {
		t.Fatal("midnight retry or manual pause lost")
	}
}

func TestUncertainTransferSurvivesRestart(t *testing.T) {
	a, p, _ := fixture(t)
	id := addJob(t, a)
	q := a.Queue
	q.limits.Daily = int64(len(testData))
	p.err = errors.New("upstream request timed out")
	q.Process(t.Context(), id)
	if !strings.Contains(job(t, a, id).Error, "uncertain") {
		t.Fatal("missing uncertainty warning")
	}
	// Simulate a crash before the queue could persist the failure.
	if err := a.Store.Mutate(id, func(j *Job) error { j.Status = "Downloading"; j.Error = ""; return nil }); err != nil {
		t.Fatal(err)
	}
	var seq int
	var name, path string
	if err := a.Store.db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	a.Store.Close()
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a.Store, q.store = s, s
	p.err = nil
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Failed" || !strings.Contains(j.Error, "uncertain") {
		t.Fatal(j)
	}
	approveRetry(t, a, id)
	q.Process(t.Context(), id)
	if p.resolves.Load() != 1 || job(t, a, id).Status != "Paused" {
		t.Fatal("unconfirmed charge was spent again")
	}
}

func TestAcceptedRequestStillCountsAfterTransferFailure(t *testing.T) {
	a, p, _ := fixture(t)
	id := addJob(t, a)
	q := a.Queue
	q.limits.Daily = int64(len(testData))
	q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		return responseFor(nil, http.StatusForbidden, nil), nil
	})
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Failed" || p.resolves.Load() != 1 {
		t.Fatal(j)
	}
	approveRetry(t, a, id)
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Paused" || j.RetryAt == 0 || p.resolves.Load() != 1 {
		t.Fatal("retry exceeded the daily budget", j)
	}
}

func TestConcurrentReservations(t *testing.T) {
	a, _, _ := fixture(t)
	var allowed, blocked atomic.Int32
	now := time.Now()
	for i := range 10 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			_, err := reserveTransfer(a.Store.db, t.Name(), 1, 4, now)
			var pause *budgetPause
			if err == nil {
				allowed.Add(1)
			} else if errors.As(err, &pause) {
				blocked.Add(1)
			} else {
				t.Error(err)
			}
		})
	}
	t.Cleanup(func() {
		if allowed.Load() != 4 || blocked.Load() != 6 {
			t.Errorf("allowed=%d blocked=%d", allowed.Load(), blocked.Load())
		}
	})
}

func TestTransferMigrationFromSchemaFive(t *testing.T) {
	a, p, _ := fixture(t)
	id := addJob(t, a)
	if _, err := a.Store.db.Exec("DROP TABLE transfer_balance; PRAGMA user_version=5"); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, a)
	a.Queue.limits.Reserve = gib
	a.Queue.Process(t.Context(), id)
	if job(t, a, id).Status != "Completed" || p.resolves.Load() != 1 {
		t.Fatal("queued job could not use the reserve after upgrading schema 5")
	}
}
