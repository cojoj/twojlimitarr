package adapter

import (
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

func TestTransferSettings(t *testing.T) {
	for _, key := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY"} {
		t.Setenv(key, strings.Repeat("fixture-", 8))
	}
	t.Setenv("DAILY_TRANSFER_LIMIT_GIB", "10.5")
	t.Setenv("MIN_TRANSFER_REMAINING_GIB", "50")
	c, err := LoadConfig()
	if err != nil || c.Limits != (TransferLimits{Daily: 10*gib + gib/2, Reserve: 50 * gib}) {
		t.Fatalf("limits %+v: %v", c.Limits, err)
	}
	t.Run("conflicting daily limits", func(t *testing.T) {
		t.Setenv("DAILY_TRANSFER_BYTES", "4096")
		if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "DAILY_TRANSFER_BYTES") {
			t.Fatal("accepted overlapping daily limits", err)
		}
	})
	for _, key := range []string{"DAILY_TRANSFER_LIMIT_GIB", "MIN_TRANSFER_REMAINING_GIB"} {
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
	if err := a.Store.reserve(now, 7, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.db.Exec("DROP TABLE transfer_attempts; PRAGMA user_version=3"); err != nil {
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
	if s.reserve(now, 4, 10) == nil || s.reserve(now, 3, 10) != nil {
		t.Fatal("lost existing UTC budget on upgrade")
	}
	if _, err := s.reserveTransfer("new-job", 1, 1, now); err != nil {
		t.Fatal("new budget unavailable after upgrade", err)
	}
}

func TestTransferPreflight(t *testing.T) {
	both := TransferLimits{Daily: gib, Reserve: 5 * gib}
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
		{"reserve only", TransferLimits{Reserve: 5 * gib}, "1073741824", "6.00", 1, 0, "minimum remaining"},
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
	now := time.Now()
	q.now = func() time.Time { return now }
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
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if p.resolves.Load() != 1 || job(t, a, id).Status != "Paused" {
		t.Fatal("unconfirmed charge was spent again")
	}
}

func TestAcceptedRequestStillCountsAfterTransferFailure(t *testing.T) {
	a, p, _ := fixture(t)
	id := addJob(t, a)
	q := a.Queue
	now := time.Now()
	q.now = func() time.Time { return now }
	q.limits.Daily = int64(len(testData))
	q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		return responseFor(nil, http.StatusForbidden, nil), nil
	})
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Failed" || p.resolves.Load() != 1 {
		t.Fatal(j)
	}
	if err := q.Action(id, "resume", false); err != nil {
		t.Fatal(err)
	}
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
			_, err := a.Store.reserveTransfer(t.Name(), 1, 4, now)
			var pause *dailyPause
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
