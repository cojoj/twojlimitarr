package adapter

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fetchbay/internal/connector"
)

func hostRows(name string) []SearchRow {
	var rows []SearchRow
	for _, host := range []string{"fourth.test", "third.test", "cdn.second.test", "first.test"} {
		rows = append(rows, SearchRow{Filename: name, Size: int64(len(testData)), URL: "https://" + host + "/fixture"})
	}
	rows[3].Host = "One"
	return rows
}

func hostApp(a *App) *App {
	c := a.Config
	c.PreferredHosts = []string{"one", "second.test", "third.test"}
	c.HostFallbackEnabled = true
	return NewApp(c, a.Store, a.Catalog, a.Queue)
}

func TestPreferredHosts(t *testing.T) {
	hosts, err := parsePreferredHosts(" One, SeCoNd.test, one ")
	if err != nil || !slices.Equal(hosts, []string{"one", "second.test"}) {
		t.Fatal(hosts, err)
	}
	for _, invalid := range []string{"a,,b", "*.test", "a..b", "https://one", "one:443", "user@one", "a/b"} {
		if _, err := parsePreferredHosts(invalid); err == nil {
			t.Fatal("invalid host accepted", invalid)
		}
	}
	a, p := standalone(t)
	p.rows = hostRows(testName)
	p.rows[0].URL = "https://notsecond.test/file"
	p.rows[1].URL = "https://second.test.invalid/file"
	query := url.Values{"q": {"fixture"}}
	before, err := a.Search(t.Context(), query)
	if err != nil || len(before) != 4 {
		t.Fatal(before, err)
	}
	a.Config.PreferredHosts = hosts
	rows, err := a.Search(t.Context(), query)
	if err != nil || len(rows) != 4 || rows[0].Host != "One" || rows[1].URL != p.rows[2].URL {
		t.Fatal(rows, err)
	}
	for _, s := range rows {
		if len(s.Mirrors) > 0 {
			t.Fatal("ranking enabled fallback")
		}
	}
	feed, err := a.Feed(rows, 0, 1, false, 0)
	if err != nil || !strings.Contains(string(feed), rows[0].ID) || strings.Contains(string(feed), rows[1].ID) || strings.Contains(string(feed), "first.test") {
		t.Fatal("pagination or private URL leak", err)
	}
	a.Config.PreferredHosts = nil
	again, _ := a.Search(t.Context(), query)
	for i, s := range before {
		if again[i].ID != s.ID {
			t.Fatal("ranking changed cached results")
		}
	}
	if p.searches.Load() != 1 {
		t.Fatal("ranking repeated the search")
	}
}

func TestHostGroupingAndAdmission(t *testing.T) {
	a, p := standalone(t)
	p.rows = hostRows(testName)
	extra := p.rows[3]
	extra.URL = "https://other.test/link"
	p.rows = append(p.rows, extra)
	extra.Host = ""
	extra.Size++
	p.rows = append(p.rows, extra)
	extra.Filename = "Another.mkv"
	p.rows = append(p.rows, extra)
	query := url.Values{"q": {"fixture"}}
	raw, err := a.Search(t.Context(), query)
	if err != nil || len(raw) != len(p.rows) {
		t.Fatal("default search dropped results", err)
	}
	a = hostApp(a)
	rows, err := a.Search(t.Context(), query)
	if err != nil || len(rows) != 3 {
		t.Fatal(rows, err)
	}
	s := rows[0]
	if s.Host != "One" || len(s.Mirrors) != 2 || s.Mirrors[0].URL != p.rows[2].URL || s.Mirrors[1].URL != p.rows[1].URL {
		t.Fatal(s)
	}
	for _, v := range rows[1:] {
		if len(v.Mirrors) != 0 {
			t.Fatal("merged different files")
		}
	}
	id, err := a.Queue.Add(t.Context(), s.ID, false, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range raw {
		if v.URL == p.rows[2].URL || (v.URL == s.URL && v.Filename == s.Filename && v.Size == s.Size) {
			if other, err := a.Queue.Add(t.Context(), v.ID, false, ""); err != nil || other != id {
				t.Fatal("duplicate mirror job", err)
			}
		}
	}
}

func TestHostFallbackDomains(t *testing.T) {
	a, p := standalone(t)
	a = hostApp(a)
	p.rows = nil
	for _, host := range []string{"a.first.test", "b.first.test", "c.first.test", "second.test"} {
		p.rows = append(p.rows, SearchRow{Filename: testName, Size: 100, URL: "https://" + host + "/file"})
	}
	query := url.Values{"q": {"fixture"}}
	a.Config.PreferredHosts = []string{"first.test", "second.test"}
	rows, err := a.Search(t.Context(), query)
	if err != nil || len(rows) != 1 || len(rows[0].Mirrors) != 1 || rows[0].Mirrors[0].URL != p.rows[3].URL {
		t.Fatal("one provider occupied the backup slots", rows, err)
	}
	a.Config.PreferredHosts = []string{"a.first.test", "first.test", "second.test"}
	rows, err = a.Search(t.Context(), query)
	if err != nil || len(rows) != 1 || rows[0].URL != p.rows[0].URL || len(rows[0].Mirrors) != 2 || rows[0].Mirrors[1].URL != p.rows[3].URL {
		t.Fatal("explicit subdomain was merged into its parent", rows, err)
	}
	a.Config.PreferredHosts = []string{"first.test", "second.test", "a.first.test"}
	rows, err = a.Search(t.Context(), query)
	if err != nil || len(rows) != 1 || len(rows[0].Mirrors) != 2 || rows[0].Mirrors[0].URL != p.rows[3].URL || rows[0].Mirrors[1].URL != p.rows[0].URL {
		t.Fatal("more specific configured domain lost its priority", rows, err)
	}
}

func TestExplicitWWWHost(t *testing.T) {
	a, p := standalone(t)
	a = hostApp(a)
	root := hostRows(testName)[3]
	www := root
	www.URL = "https://www.first.test/fixture"
	p.rows = []SearchRow{root, www}
	for _, hosts := range [][]string{{"first.test"}, {"www.first.test"}, {"www.first.test", "first.test"}, {"first.test", "www.first.test"}} {
		a.Config.PreferredHosts = hosts
		rows, err := a.Search(t.Context(), url.Values{"q": {"fixture"}})
		if err != nil || len(rows) != 1 || len(rows[0].Mirrors) != len(hosts)-1 {
			t.Fatal(hosts, rows, err)
		}
		if len(hosts) == 2 && (rows[0].primary().domain() != hosts[0] || rows[0].Mirrors[0].domain() != hosts[1]) {
			t.Fatal("explicit host order lost", hosts, rows)
		}
	}
}

type aliasHostProvider struct{ *fakeProvider }

func (p aliasHostProvider) Search(_ context.Context, query string) ([]connector.Hit, error) {
	p.searches.Add(1)
	if query == "Alias" {
		return testHits([]SearchRow{{Filename: "Alias.S01E02.mkv", Size: 100, URL: "https://other.test/good"}}), nil
	}
	var rows []SearchRow
	for i := 1; i <= 100; i++ {
		rows = append(rows, SearchRow{Filename: fmt.Sprintf("Show.S02E%02d.mkv", i), Size: 100, URL: fmt.Sprintf("https://first.test/%d", i)})
	}
	return testHits(rows), nil
}

func TestHostRankingAfterAliasFilter(t *testing.T) {
	a, p, c := fixture(t)
	c.shows[0].Title = "Show"
	c.shows[0].AlternateTitles = []seriesTitle{{Title: "Alias", Season: 1}}
	a.Config.Accounts = testRegistry(aliasHostProvider{p})
	a.Config.PreferredHosts = []string{"first.test"}
	for _, title := range []string{"Alias", "Show", "Alias"} {
		rows, err := a.Search(t.Context(), url.Values{"t": {"tvsearch"}, "q": {title}})
		if err != nil || len(rows) == 0 {
			t.Fatal(title, len(rows), err)
		}
		if title == "Alias" && (len(rows) != 1 || rows[0].Season != 1) {
			t.Fatal("alias lost its only eligible episode")
		}
		if title == "Show" && (len(rows) != 100 || rows[0].Season != 2) {
			t.Fatal("alias narrowed the shared cache")
		}
	}
	if p.searches.Load() != 2 {
		t.Fatal("expected both title searches to reuse cached rows")
	}
}

type movieHostProvider struct{ *fakeProvider }

func (p movieHostProvider) Search(_ context.Context, query string) ([]connector.Hit, error) {
	rows := hostRows("Fixture.Movie.2026.1080p.mkv")
	if query == "Original 2026" {
		return testHits(rows[3:]), nil
	}
	batch := rows[2:3:3]
	for i := 1; i < 100; i++ {
		batch = append(batch, SearchRow{Filename: fmt.Sprintf("Fixture.Movie.2026.1080p.release%d.mkv", i), Size: 100, URL: fmt.Sprintf("https://unlisted.test/%d", i)})
	}
	return testHits(batch), nil
}

func TestRadarrHostsAcrossTitleQueries(t *testing.T) {
	a, p := standalone(t)
	a.Config.Accounts = testRegistry(movieHostProvider{p})
	a, _ = withRadarr(t, hostApp(a))
	rows, err := a.Search(t.Context(), url.Values{"tmdbid": {"123"}})
	if err != nil || len(rows) != 100 {
		t.Fatal(len(rows), err)
	}
	if s := rows[0]; s.Host != "One" || len(s.Mirrors) != 1 || s.MovieID != 42 || s.TMDB != 123 {
		t.Fatal(s)
	}
}

func TestHostDiscovery(t *testing.T) {
	a, p, c := fixture(t)
	a = hostApp(a)
	p.rows = hostRows(testName)
	c.candidates = []Candidate{{Source: Source{SeriesID: 1, Season: 1, Episode: 2}, show: c.shows[0]}}
	now := time.Now()
	a.Discovery = NewDiscovery(a, now.Add(-time.Hour))
	if err := a.Discovery.Refresh(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	rows, err := a.Search(t.Context(), url.Values{})
	if err != nil || len(rows) != 1 || rows[0].Host != "One" || len(rows[0].Mirrors) != 2 || rows[0].Published.IsZero() {
		t.Fatal(rows, err)
	}
	if rows[0].ID != source(t, a).ID {
		t.Fatal("different interactive and discovery links")
	}
}

func TestHostDiscoveryLatestSnapshot(t *testing.T) {
	a, p, c := fixture(t)
	a = hostApp(a)
	c.candidates = []Candidate{{Source: Source{SeriesID: 1, Season: 1, Episode: 2}, show: c.shows[0]}}
	now := time.Now().Truncate(time.Second)
	all := hostRows(testName)
	var links []string
	for i, primary := range []int{3, 2, 3} {
		at := now.Add(time.Duration(i) * 2 * time.Hour)
		p.rows = []SearchRow{all[primary], all[0]}
		a.Discovery = NewDiscovery(a, now.Add(-time.Hour))
		if err := a.Discovery.Refresh(t.Context(), at); err != nil {
			t.Fatal(err)
		}
		selected := source(t, a)
		links = append(links, a.resultLink(selected.ID))
		if i == 0 {
			// A populated v0.5.0 database only has first_seen.
			if _, err := a.Store.db.Exec("ALTER TABLE releases DROP COLUMN last_seen; PRAGMA user_version=4"); err != nil {
				t.Fatal(err)
			}
		}
		reopenStore(t, a)
		a = newTestApp(a.Config, a.Store, p, c, a.Queue)
		a.Discovery = NewDiscovery(a, now.Add(-time.Hour))
		if err := a.Discovery.Refresh(t.Context(), at.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		rows, err := a.Search(t.Context(), url.Values{})
		if err != nil || len(rows) != 1 || rows[0].ID != selected.ID || rows[0].URL != all[primary].URL || !rows[0].Published.Equal(now) {
			t.Fatalf("snapshot %d after restart: %v %v", i, rows, err)
		}
		for _, link := range links {
			if _, err := a.referenceURL(link); err != nil {
				t.Fatal("lost signed result after refresh", err)
			}
		}
	}
}

func TestHostDiscoveryChanges(t *testing.T) {
	for _, scenario := range []string{"disable fallback", "prune old snapshot"} {
		t.Run(scenario, func(t *testing.T) {
			a, p, c := fixture(t)
			a = hostApp(a)
			c.candidates = []Candidate{{Source: Source{SeriesID: 1, Season: 1, Episode: 2}, show: c.shows[0]}}
			now := time.Now().Truncate(time.Second)
			first := now.AddDate(0, 0, -35)
			all := hostRows(testName)
			refresh := func(at time.Time, mirror int) []Source {
				t.Helper()
				p.rows = []SearchRow{all[3], all[mirror]}
				a = newTestApp(a.Config, a.Store, p, c, a.Queue)
				a.Discovery = NewDiscovery(a, first.Add(-time.Hour))
				if err := a.Discovery.Refresh(t.Context(), at); err != nil {
					t.Fatal(err)
				}
				// Historical fixtures still need a healthy feed at read time.
				a.Discovery.lastSuccess = time.Now()
				rows, err := a.Search(t.Context(), url.Values{})
				if err != nil || len(rows) == 0 {
					t.Fatal(len(rows), err)
				}
				return rows
			}
			old := refresh(first, 2)[0]
			if _, err := a.Store.db.Exec("UPDATE sources SET seen=?", first.Unix()); err != nil {
				t.Fatal(err)
			}
			current := refresh(now.AddDate(0, 0, -10), 1)[0]
			if old.ID == current.ID || !current.Published.Equal(first) {
				t.Fatal("expected a changed mirror set with the original date")
			}
			if scenario == "disable fallback" {
				link := a.resultLink(old.ID)
				a.Config.HostFallbackEnabled = false
				rows := refresh(now, 1)
				if len(rows) != 2 || rows[0].URL == rows[1].URL || len(rows[0].Mirrors)+len(rows[1].Mirrors) != 0 {
					t.Fatal("expected one individual entry per URL", rows)
				}
				if _, err := a.referenceURL(link); err != nil {
					t.Fatal("previously issued result lost", err)
				}
				return
			}
			if err := a.Store.prune(now.AddDate(0, 0, -30)); err != nil {
				t.Fatal(err)
			}
			if _, err := a.Store.Source(old.ID); err == nil {
				t.Fatal("stale mirror URLs retained")
			}
			reopenStore(t, a)
			rows := refresh(now, 1)
			if len(rows) != 1 || rows[0].ID != current.ID || !rows[0].Published.Equal(first) {
				t.Fatal("cleanup changed the active release", rows)
			}
		})
	}
}

func TestRecoveryConflictingFileCheck(t *testing.T) {
	const gone = `{"file":{"error":"gone"}}`
	quote := fmt.Sprintf(`{"file":{"hash":"chosen","filename_full":%q,"chargeuser":17}}`, testName)
	for _, tc := range []struct{ name, reply string }{
		{"rate limit", `{"message":"rate limit exceeded","file":{"error":"gone"}}`},
		{"logged out", `{"logged":false,"file":{"error":"gone"}}`},
		{"expired", `{"logged":"0","message":"login expired","file":{"error":"gone"}}`},
		{"unknown login", `{"logged":"unknown","file":{"error":"gone"}}`},
		{"null login", `{"logged":null,"file":{"error":"gone"}}`},
		{"malformed message", `{"message":{"error":1},"file":{"error":"gone"}}`},
		{"host warning", `{"message":"temporarily restricted","file":{"error":3,"message":"Błąd połączenia z hostingiem - spróbuj wyszukać inny link"}}`},
		{"logged out with quote", `{"logged":0,` + quote[1:]},
		{"warning with quote", `{"message":"rate limit exceeded",` + quote[1:]},
	} {
		for _, scenario := range []struct {
			name    string
			replies []string
			checks  int
		}{
			{"primary", []string{tc.reply, quote}, 1},
			{"last mirror", []string{gone, tc.reply}, 2},
			{"single", []string{tc.reply}, 1},
		} {
			t.Run(tc.name+"/"+scenario.name, func(t *testing.T) {
				f := recoveryFixture(t, true)
				f.App = hostApp(f.App)
				f.p.rows = hostRows(testName)[:len(scenario.replies)]
				id, err := f.Queue.Add(t.Context(), f.result(t).ID, false, "tv")
				if err != nil {
					t.Fatal(err)
				}
				api := newTestAPI("fixture-user", "fixture-password")
				api.firstLogin = true
				f.Queue.provider = api
				checks := 0
				api.transport = roundTrip(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path != "/api/rest/files/check" || checks >= len(scenario.replies) {
						t.Fatalf("unexpected request %s after %d checks", r.URL.Path, checks)
					}
					checks++
					return responseFor([]byte(scenario.replies[checks-1]), 200, nil), nil
				})
				f.Queue.Process(t.Context(), id)
				if checks != scenario.checks {
					t.Fatal("wrong number of checks", checks)
				}
				var reservations int
				if err := f.Store.db.QueryRow("SELECT count(*) FROM transfer_attempts").Scan(&reservations); err != nil || reservations != 0 {
					t.Fatal("unexpected transfer reservation", reservations, err)
				}
				rows := recoverySlots(t, f.App, "queue", "tv")
				if len(rows) != 1 || rows[0]["status"] != "Paused" || rows[0]["nzo_id"] != id || len(recoverySlots(t, f.App, "history", "tv")) != 0 {
					t.Fatal("ambiguous response should stay paused without Arr recovery", rows)
				}
			})
		}
	}
}

func TestHostFallback(t *testing.T) {
	const gone = `{"file":{"error":"gone"}}`
	const hostFailure = `{"file":{"error":3,"message":"Błąd połączenia z hostingiem - spróbuj wyszukać inny link"}}`
	quote := fmt.Sprintf(`{"file":{"hash":"chosen","filename_full":%q,"chargeuser":17}}`, testName)
	withSize := func(raw string) string {
		return strings.Replace(quote, `"hash"`, `"filesize_bytes":`+raw+`,"hash"`, 1)
	}
	for _, tc := range []struct {
		name, first, second string
		checks, posts       int
		complete            bool
	}{
		{"available", quote, "", 1, 1, true},
		{"confirmed quote", strings.Replace(quote, `"hash"`, `"message":"Success","hash"`, 1), "", 1, 1, true},
		{"denied quote", strings.Replace(quote, `"hash"`, `"message":"denied","hash"`, 1), quote, 1, 0, false},
		{"offline with quote", strings.Replace(quote, `"hash"`, `"message":"File offline","hash"`, 1), quote, 1, 0, false},
		{"invalid file session", strings.Replace(quote, `"hash"`, `"logged":false,"hash"`, 1), quote, 1, 0, false},
		{"offline during logout", `{"file":{"logged":false,"error":"gone"}}`, quote, 1, 0, false},
		{"mirror", gone, quote, 2, 1, true},
		{"confirmed offline", `{"logged":true,"message":"File offline","file":{"error":"gone"}}`, `{"logged":"1","message":"success",` + quote[1:], 2, 1, true},
		{"empty message", `{"logged":1,"message":" ","file":{"error":"gone"}}`, `{"logged":"true","message":null,` + quote[1:], 2, 1, true},
		{"repeated host message", `{"message":"Błąd połączenia z hostingiem - spróbuj wyszukać inny link",` + hostFailure[1:], quote, 2, 1, true},
		{"matching detail", `{"file":{"error":"gone","message":"File offline"}}`, quote, 2, 1, true},
		{"conflicting detail", `{"file":{"error":"gone","message":"rate limit exceeded"}}`, quote, 1, 0, false},
		{"unknown detail", `{"file":{"error":"file unavailable","message":"temporarily restricted"}}`, quote, 1, 0, false},
		{"malformed detail", `{"file":{"error":"gone","message":42}}`, quote, 1, 0, false},
		{"conflicting final mirror", gone, gone, 3, 0, false},
		{"host connection failure", hostFailure, quote, 2, 1, true},
		{"code without message", `{"file":{"error":3}}`, quote, 1, 0, false},
		{"unrelated message", `{"file":{"error":3,"message":"authentication failed"}}`, quote, 1, 0, false},
		{"different code", strings.Replace(hostFailure, ":3", ":4", 1), quote, 1, 0, false},
		{"string code", strings.Replace(hostFailure, ":3", `:"3"`, 1), quote, 1, 0, false},
		{"conflicting host hash", strings.Replace(hostFailure, ":3", `:3,"hash":"partial"`, 1), quote, 1, 0, false},
		{"third", gone, `{"file":{"error":" File Not Found "}}`, 3, 1, true},
		{"exhausted", gone, gone, 3, 0, false},
		{"disabled", gone, "", 1, 0, false},
		{"partial", gone, "", 1, 0, false},
		{"account", `{"error":"rejected"}`, "", 1, 0, false},
		{"nested account", `{"file":{"error":"authentication failed"}}`, quote, 1, 0, false},
		{"throttled mirror", gone, `{"file":{"error":"rate limit exceeded"}}`, 2, 0, false},
		{"unknown code", `{"file":{"error":404}}`, quote, 1, 0, false},
		{"unknown string code", `{"file":{"error":"1001"}}`, quote, 1, 0, false},
		{"generic failure", `{"file":{"error":true}}`, quote, 1, 0, false},
		{"unrelated text", `{"file":{"error":"login page gone"}}`, quote, 1, 0, false},
		{"transport", "", "", 1, 0, false},
		{"invalid error", `{"file":{"error":{}}}`, "", 1, 0, false},
		{"ambiguous error", `{"file":{"error":"false"}}`, "", 1, 0, false},
		{"conflicting response", `{"file":{"error":1,"hash":"partial"}}`, "", 1, 0, false},
		{"missing hash", `{"file":{}}`, "", 1, 0, false},
		{"changed filename", strings.Replace(quote, testName, "another.mkv", 1), "", 1, 0, false},
		{"changed primary size", withSize("1"), quote, 1, 0, false},
		{"changed mirror size", gone, withSize(fmt.Sprint(len(testData) + 1)), 2, 0, false},
		{"changed mirror size string", gone, withSize(`"1"`), 2, 0, false},
		{"invalid mirror size", gone, withSize(`"unknown"`), 2, 0, false},
		{"null mirror size", gone, withSize("null"), 2, 0, false},
		{"fractional mirror size", gone, withSize("1.5"), 2, 0, false},
		{"matching size", gone, withSize(fmt.Sprint(len(testData))), 2, 1, true},
		{"matching size string", gone, withSize(fmt.Sprintf(`"%d"`, len(testData))), 2, 1, true},
		{"mirror outage", gone, "", 2, 0, false},
		{"too expensive", gone, strings.Replace(quote, "17", "18", 1), 2, 0, false},
		{"uncertain", gone, quote, 2, 1, false},
		{"lost eligibility", gone, quote, 2, 0, false},
		{"server", gone, strings.Replace(quote, `"chargeuser"`, `"sdownload":1,"chargeuser"`, 1), 2, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p, c := fixture(t)
			p.rows = hostRows(testName)
			a = hostApp(a)
			q := a.Queue
			q.limits.Daily = 17
			q.failureRecovery = true
			id, err := q.Add(t.Context(), source(t, a).ID, false, "tv")
			if err != nil {
				t.Fatal(err)
			}
			q.Webhooks = NewWebhooks(Config{WebhookURL: "https://receiver.test", WebhookLowBalance: gib})
			q.hostFallback = tc.name != "disabled"
			q.serverDownloads = tc.name == "server"
			if tc.name == "partial" {
				dir, err := q.Folder(id)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(filepath.Join(dir, testName+".part"), testData[:10], 0600); err != nil {
					t.Fatal(err)
				}
			}
			api := newTestAPI("fixture-user", "fixture-password")
			api.firstLogin = true
			q.provider = api
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var checked []string
			posts := 0
			api.transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				var body string
				switch r.URL.Path {
				case "/api/rest/files/check":
					checked = append(checked, r.FormValue("url"))
					switch len(checked) {
					case 1:
						body = tc.first
					case 2:
						body = tc.second
					case 3:
						body = quote
						if tc.name == "conflicting final mirror" {
							body = `{"file":{"error":"file offline","message":"login expired"}}`
						}
					default:
						t.Fatal("too many attempts")
					}
					if tc.name == "exhausted" || len(checked) > tc.checks {
						body = gone
					}
					if tc.name == "lost eligibility" && len(checked) == 2 {
						c.exists.Store(true)
					}
				case "/api/rest/files/download":
					posts++
					if r.FormValue("hash") != "chosen" {
						t.Fatal("wrong hash")
					}
					if q.serverDownloads {
						if r.FormValue("mode") != "server" {
							t.Fatal("wrong mode")
						}
						body = `{"file":{"message":"success"}}`
					} else if tc.name != "uncertain" {
						body = `{"file":{"url":"https://direct.twojlimit.pl/fixture"}}`
					}
				case "/api/rest/files/get":
					body = serverList()
					if posts > 0 {
						if ctx.Err() == nil {
							cancel()
							return nil, context.Canceled
						}
						body = serverList(strings.Replace(serverRow(`"finish"`), "files.example.test", "cdn.second.test", 1))
					}
				default:
					t.Fatal(r.URL.Path)
				}
				if body == "" {
					return nil, context.DeadlineExceeded
				}
				return responseFor([]byte(body), 200, nil), nil
			})
			q.Process(ctx, id)
			if q.serverDownloads {
				if j := job(t, a, id); j.Status != "Queued" || j.Server == nil {
					t.Fatal("server job did not survive interruption", j)
				}
				reopenStore(t, a)
				q.hostFallback = false
				q.Process(t.Context(), id)
			}
			j := job(t, a, id)
			if (j.Status == "Completed") != tc.complete || posts != tc.posts || len(checked) != tc.checks {
				t.Fatal(j.Status, j.Error, posts, checked)
			}
			if j.Archived != (tc.name == "exhausted") {
				t.Fatal("only explicit unavailability across all hosts should reach Arr", j.Status, j.Error)
			}
			if (len(q.Webhooks.refresh) > 0) != (posts > 0) {
				t.Fatal("balance refresh should follow a submission")
			}
			if tc.name == "uncertain" && (len(q.Webhooks.events) != 2 || (<-q.Webhooks.events).Event != "approval.required") {
				t.Fatal("missing uncertain transfer alert")
			}
			if tc.complete && len(q.Webhooks.events) != 0 || !tc.complete && len(q.Webhooks.events) != 1 {
				t.Fatal("expected one notification per final failure", len(q.Webhooks.events))
			}
			for i, raw := range checked {
				if raw != p.rows[3-i].URL {
					t.Fatal("wrong order", checked)
				}
			}
			var attempts, charge int
			if err := a.Store.db.QueryRow("SELECT count(*),coalesce(sum(bytes),0) FROM transfer_attempts").Scan(&attempts, &charge); err != nil || attempts != posts || charge != 17*posts {
				t.Fatal(attempts, charge, err)
			}
			if posts > 0 {
				chosen, err := a.Store.Source(j.SourceID)
				if err != nil || chosen.URL != checked[len(checked)-1] || j.EpisodeKey != "episode:tvdb:100:1:2" {
					t.Fatal("wrong persisted choice", chosen, err)
				}
			}
			if tc.name == "uncertain" {
				approveRetry(t, a, id)
				q.Process(t.Context(), id)
				if posts != 1 || len(checked) != 3 || checked[2] != checked[1] {
					t.Fatal("retry changed hosts", posts, checked)
				}
			}
		})
	}
}
