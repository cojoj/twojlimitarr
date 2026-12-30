package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Reproduce the API's string IDs, string sizes and acknowledgement without an ID.
type serverFixture struct {
	a                           *App
	id                          string
	checks, starts, lists, gets int
	flag, mode, reply           string
	list                        func() string
}

func newServerFixture(t *testing.T) *serverFixture {
	t.Helper()
	a, _, _ := fixture(t)
	f := &serverFixture{a: a, id: addJob(t, a), flag: `"1"`, mode: "server", reply: `{"file":{"message":"success"}}`}
	p := NewTwojLimit("fixture-user", "fixture-password")
	a.Queue.provider = p
	a.Queue.serverDownloads = true
	a.Queue.limits = TransferLimits{Daily: int64(len(testData)), Reserve: gib}
	transport := a.Queue.client.Transport
	a.Queue.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		f.gets++
		if r.URL.Host != "direct.twojlimit.pl" {
			t.Fatal("unexpected media URL")
		}
		return transport.RoundTrip(r)
	})
	p.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" || (r.URL.Path != "/api/rest/login" && r.FormValue("authtoken") != "session") {
			t.Fatal("unexpected provider request")
		}
		var body string
		switch r.URL.Path {
		case "/api/rest/login":
			body = `{"logged":true,"authtoken":"session"}`
		case "/api/rest/files/check":
			f.checks++
			body = fmt.Sprintf(`{"file":{"filename_full":%q,"hash":"fixture","chargeuser":%d,"sdownload":%s}}`, testName, len(testData), f.flag)
		case "/api/rest/account":
			body = `{"account":{"transfer_left_gb":"10.00"}}`
		case "/api/rest/files/download":
			f.starts++
			if f.starts != 1 || r.FormValue("hash") != "fixture" || r.FormValue("mode") != f.mode {
				t.Fatal("duplicate or incorrect charge request")
			}
			if f.reply == "" {
				return nil, context.DeadlineExceeded
			}
			body = f.reply
		case "/api/rest/files/get":
			f.lists++
			if f.list == nil {
				t.Fatal("unexpected server list")
			}
			body = f.list()
			if body == "" {
				return nil, context.DeadlineExceeded
			}
		default:
			t.Fatalf("unexpected request to %s", r.URL.Path)
		}
		return responseFor([]byte(body), 200, nil), nil
	})
	return f
}

func serverRow(status string) string {
	return fmt.Sprintf(`{"id":"42","url":"https://files.example.test/fixture","filename_full":%q,"filesize_bytes":"%d","status":%s,"download_url":"https://direct.twojlimit.pl/temporary-signed-link"}`, testName, len(testData), status)
}

func serverList(rows ...string) string {
	return `{"files":[` + strings.Join(rows, ",") + `]}`
}

func (f *serverFixture) process(t *testing.T) Job {
	t.Helper()
	f.a.Queue.Process(t.Context(), f.id)
	return job(t, f.a, f.id)
}

func TestServerDownloadLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newServerFixture(t)
		f.a.Queue.now = time.Now
		statuses := []string{`"pending"`, `"initialization"`, `"10"`, "45", `"error_retry"`, `"finish"`}
		f.list = func() string {
			if f.starts == 0 || f.lists == 2 {
				return serverList()
			}
			if f.lists == 4 {
				return ""
			}
			if f.gets != 0 || len(statuses) == 0 {
				t.Fatal("invalid polling sequence")
			}
			s := statuses[0]
			statuses = statuses[1:]
			other := strings.NewReplacer("/fixture", "/other", `"42"`, `"43"`).Replace(serverRow(`"finish"`))
			return serverList(other, serverRow(s))
		}
		j := f.process(t)
		if j.Status != "Completed" || f.starts != 1 || f.gets != 1 || len(statuses) > 0 || j.Server == nil || j.Server.ID != "42" {
			t.Fatal(j.Status, j.Error)
		}
		var cost, accepted int
		if e := f.a.Store.db.QueryRow("SELECT bytes,accepted FROM transfer_attempts WHERE id=?", j.AttemptID).Scan(&cost, &accepted); e != nil || cost != len(testData) || accepted != 1 {
			t.Fatal(cost, accepted, e)
		}
		data, _ := json.Marshal(j)
		if strings.Contains(string(data), "temporary-signed-link") {
			t.Fatal("persisted signed URL")
		}
	})
}

func TestServerDownloadGuards(t *testing.T) {
	const original = `"url":"https://files.example.test/fixture",`
	finished := serverList(serverRow(`"finish"`))
	for _, test := range []struct {
		name, reply string
		starts      int
	}{
		{"duplicate", serverList(serverRow(`"finish"`), serverRow(`"finish"`)), 0},
		{"wrong size", strings.Replace(serverList(serverRow(`"finish"`)), fmt.Sprint(len(testData)), "10", 1), 0},
		{"wrong name", strings.Replace(serverList(serverRow(`"finish"`)), testName, "another.mkv", 1), 0},
		{"invalid list", `{"files":null}`, 0},
		{"expired session", `{"logged":false,"files":[]}`, 0},
		{"account warning", `{"message":"login expired","files":[]}`, 0},
		{"malformed warning", `{"message":42,"files":[]}`, 0},
		{"missing source", strings.Replace(finished, original, "", 1), 0},
		{"blank source", strings.Replace(finished, original, `"url":" ",`, 1), 0},
		{"invalid source", strings.Replace(finished, original, `"url":"unknown",`, 1), 0},
		{"null row", `{"files":[null]}`, 0},
		{"server error", serverList(serverRow(`"error_download"`)), 1},
		{"unknown state", serverList(serverRow(`"mystery"`)), 1},
		{"unsafe URL", strings.Replace(serverList(serverRow(`"finish"`)), "direct.twojlimit.pl", "elsewhere.example.test", 1), 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newServerFixture(t)
			f.list = func() string {
				if test.starts == 1 && f.starts == 0 {
					return serverList()
				}
				if test.starts == 0 && f.starts > 0 {
					return finished
				}
				return test.reply
			}
			if j := f.process(t); j.Status != "Failed" || f.starts != test.starts || f.gets != 0 {
				t.Fatal(j.Status, j.Error, f.starts)
			}
		})
	}
}

func TestServerDistinctSource(t *testing.T) {
	f := newServerFixture(t)
	f.list = func() string {
		row := serverRow(`"finish"`)
		other := strings.NewReplacer("/fixture", "/other", `"42"`, `"43"`).Replace(row)
		if f.starts == 0 {
			return serverList(other)
		}
		return serverList(other, row)
	}
	if j := f.process(t); j.Status != "Completed" || f.starts != 1 || f.gets != 1 {
		t.Fatal(j.Status, j.Error, f.starts)
	}
}

func TestServerDownloadLimitsAndReuse(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		daily, reserve, bytes int64
		existing, success     bool
	}{
		{"too large", 1, 0, 0, false, false},
		{"reserve", 0, 10 * gib, 0, false, false},
		{"legacy limit", 0, 0, 1, false, false},
		{"reuse already paid", 1, 10 * gib, 0, true, true},
		{"reuse still honors bytes", 0, 0, 1, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newServerFixture(t)
			f.a.Queue.limits = TransferLimits{Daily: tc.daily, Reserve: tc.reserve}
			f.a.Queue.dailyBytes = tc.bytes
			f.list = func() string {
				if tc.existing {
					return serverList(serverRow(`"finish"`))
				}
				return serverList()
			}
			j := f.process(t)
			if (j.Status == "Completed") != tc.success || f.starts != 0 || j.AttemptID != 0 {
				t.Fatal(j.Status, j.Error, f.starts)
			}
		})
	}
}

func TestServerDownloadPauseAndRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newServerFixture(t)
		a := f.a
		q := a.Queue
		q.Webhooks = NewWebhooks(Config{WebhookURL: "https://receiver.test"})
		q.now = time.Now
		f.list = func() string {
			if f.starts == 0 {
				return serverList()
			}
			return serverList(serverRow(`"pending"`))
		}
		done := make(chan struct{})
		go func() { q.Process(t.Context(), f.id); close(done) }()
		synctest.Wait()
		if err := q.Action(f.id, "pause", false); err != nil {
			t.Fatal(err)
		}
		<-done
		if j := job(t, a, f.id); j.Status != "Paused" || j.Server == nil || j.Server.ID != "42" {
			t.Fatal(j.Status)
		}
		if err := q.Action(f.id, "resume", false); err != nil {
			t.Fatal(err)
		}
		if err := a.Store.Mutate(f.id, func(j *Job) error { j.Status = "Downloading"; return nil }); err != nil {
			t.Fatal(err)
		}
		var seq int
		var name, path string
		if err := a.Store.db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
			t.Fatal(err)
		}
		a.Store.Close()
		store, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		a.Store, q.store = store, store
		if err := store.NotifyRecovered(q.Webhooks); err != nil || len(q.Webhooks.events) != 0 {
			t.Fatal("resumable server download triggered an alert", err)
		}
		f.list = func() string { return serverList(serverRow(`"finish"`)) }
		if j := f.process(t); j.Status != "Completed" || f.starts != 1 || f.checks != 1 || f.gets != 1 {
			t.Fatal(j.Status, j.Error)
		}
	})
}

func TestServerUnknownAcceptanceNeverReposts(t *testing.T) {
	for _, limits := range []TransferLimits{{}, {Daily: gib}} {
		f := newServerFixture(t)
		f.a.Queue.limits = limits
		f.list = func() string { return serverList() }
		f.reply = ""
		if j := f.process(t); j.Status != "Failed" || j.Server == nil || !strings.Contains(j.Error, "uncertain") {
			t.Fatal(j.Status, j.Error)
		}
		f.list = func() string { return serverList(serverRow(`"finish"`)) }
		if e := f.a.Queue.Action(f.id, "retry", false); e != nil {
			t.Fatal(e)
		}
		if j := f.process(t); j.Status != "Completed" || f.starts != 1 || f.checks != 1 {
			t.Fatal(j.Status, j.Error)
		}
	}
}

func TestServerPollingStopsWithoutAnotherCharge(t *testing.T) {
	for _, scenario := range []string{"expired", "changed ID", "offline", "timeout", "imported"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newServerFixture(t)
				f.a.Queue.now = time.Now
				f.list = func() string {
					if f.starts == 0 {
						return serverList()
					}
					if f.lists == 2 {
						return serverList(serverRow(`"pending"`))
					}
					switch scenario {
					case "expired":
						return serverList()
					case "changed ID":
						return strings.Replace(serverList(serverRow(`"finish"`)), `"42"`, `"43"`, 1)
					case "offline":
						return ""
					case "timeout":
						return serverList(serverRow(`"pending"`))
					default:
						f.a.Catalog.(*fakeCatalog).exists.Store(true)
						return serverList(serverRow(`"finish"`))
					}
				}
				j := f.process(t)
				if j.Status != "Failed" || f.gets != 0 || f.starts != 1 || j.Server == nil || j.Server.ID != "42" {
					t.Fatal(j.Status, j.Error)
				}
				f.a.Queue.serverDownloads = false
				if e := f.a.Queue.Action(f.id, "retry", false); e != nil {
					t.Fatal(e)
				}
				if j = f.process(t); j.Status != "Failed" || f.starts != 1 || f.checks != 1 {
					t.Fatal("disabled polling caused resubmission")
				}
			})
		})
	}
}

func TestServerDownloadDirectCompatibility(t *testing.T) {
	for _, flag := range []string{"0", `"0"`, "false", "null"} {
		f := newServerFixture(t)
		f.flag = flag
		f.mode = "qnap"
		f.reply = `{"file":{"url":"https://direct.twojlimit.pl/fixture"}}`
		if j := f.process(t); j.Status != "Completed" || j.Server != nil || f.lists != 0 {
			t.Fatal(j.Status, j.Error)
		}
	}
	f := newServerFixture(t)
	f.a.Queue.serverDownloads = false
	f.mode = "qnap"
	f.reply = `{"file":{"error":1001,"message":"private response"}}`
	j := f.process(t)
	if j.Status != "Failed" || !strings.Contains(j.Error, "SERVER_DOWNLOADS_ENABLED") || strings.Contains(j.Error, "private") || f.starts != 1 || f.lists != 0 {
		t.Fatal(j.Status, j.Error)
	}
}
