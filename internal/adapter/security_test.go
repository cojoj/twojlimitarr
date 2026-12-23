package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func securityRequest(a *App, target, key, form string) *httptest.ResponseRecorder {
	method := http.MethodGet
	if form != "" {
		method = http.MethodPost
	}
	r := httptest.NewRequest(method, target, strings.NewReader(form))
	r.Header.Set("X-Api-Key", key)
	if form != "" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	return w
}
func TestScopedCredentials(t *testing.T) {
	a, _, _ := fixture(t)
	a.Config.SearchKey = "search"
	a.Config.DownloadKey = "download"
	for _, tc := range []struct {
		path, key string
		status    int
	}{
		{"/health", "", 200}, {"/health", "search", 403}, {"/health", "download", 403}, {"/health", a.Config.APIKey, 200},
		{"/newznab/api?t=caps", "search", 200}, {"/newznab/api?t=caps", "download", 200},
		{"/api?mode=queue", "search", 403}, {"/api?mode=history", "search", 403}, {"/api?mode=addurl", "search", 403},
		{"/api?mode=queue", "download", 200}, {"/api?mode=queue", "", 401},
	} {
		w := securityRequest(a, tc.path, tc.key, "")
		if w.Code != tc.status {
			t.Fatalf("%s: expected %d, got %d", tc.path, tc.status, w.Code)
		}
	}
	if got := securityRequest(a, "/health", "", "").Body.String(); strings.TrimSpace(got) != "{\"status\":\"ok\"}" {
		t.Fatal(got)
	}
	if !strings.Contains(securityRequest(a, "/health", a.Config.APIKey, "").Body.String(), "downloads_enabled") {
		t.Fatal("missing diagnostic data")
	}
	id := addJob(t, a)
	form := "mode=queue&name=delete&del_files=1&value=" + id
	if w := securityRequest(a, "/api?del_files=0", "download", form); w.Code != 403 || job(t, a, id).Archived {
		t.Fatal("form allowed file deletion")
	}
	a.Config.AllowDownloadDelete = true
	if w := securityRequest(a, "/api", "download", form); w.Code != 200 || !job(t, a, id).Archived {
		t.Fatal("opt-in deletion failed")
	}
}
func TestReadOnlyQueue(t *testing.T) {
	a, _, _ := fixture(t)
	id := addJob(t, a)
	a.Queue.Process(context.Background(), id)
	dir, err := a.Queue.Folder(id)
	if err != nil {
		t.Fatal(err)
	}
	a.Queue.enabled = false
	for _, action := range []string{"pause", "resume", "retry", "delete"} {
		if err := a.Queue.Action(id, action, true); !errors.Is(err, ErrDisabled) {
			t.Errorf("%s returned %v", action, err)
		}
	}
	if _, err = os.Stat(filepath.Join(dir, testName)); err != nil || job(t, a, id).Archived {
		t.Fatal("read-only state changed", err)
	}
}
func TestSignedLinkPermissionsAndExpiry(t *testing.T) {
	a, _, _ := fixture(t)
	s := source(t, a)
	data, e := a.Feed([]Source{s}, 0, 1, false, 0)
	if e != nil || bytes.Contains(data, []byte(a.Config.APIKey)) || bytes.Contains(data, []byte("apikey")) || bytes.Contains(data, []byte(s.URL)) {
		t.Fatal("feed disclosed credentials or source")
	}
	var feed rss
	if err := xml.Unmarshal(data, &feed); err != nil {
		t.Fatal(err)
	}
	item := feed.Channel.Items[0]
	if item.Link != item.Enclosure.URL {
		t.Fatal("inconsistent links")
	}
	u, _ := url.Parse(item.Link)
	p := u.Query()
	w := securityRequest(a, item.Link, "", "")
	if id, e := a.ReadTicket(w.Body.Bytes()); e != nil || id != s.ID {
		t.Fatal("signed get failed", e)
	}
	var v ticket
	var ref signedReference
	if xml.Unmarshal(w.Body.Bytes(), &v) != nil || json.Unmarshal([]byte(v.Meta[0].Text), &ref) != nil || strconv.FormatInt(ref.Expires, 10) != p.Get("expires") || ref.Signature == p.Get("sig") {
		t.Fatal("incorrect ticket scope or lifetime")
	}
	if w = securityRequest(a, "/api?mode=queue&"+u.RawQuery, "", ""); w.Code != 401 {
		t.Fatal("link granted queue access")
	}
	for field, value := range map[string]string{"id": strings.Repeat("a", 64), "sig": ref.Signature, "t": "search", "expires": "4000000000"} {
		q := u.Query()
		q.Set(field, value)
		if w = securityRequest(a, u.Path+"?"+q.Encode(), "", ""); w.Code != 401 {
			t.Errorf("accepted changed %s", field)
		}
	}
	expired := time.Now().Add(-time.Minute).Unix()
	p.Set("expires", strconv.FormatInt(expired, 10))
	p.Set("sig", a.signature("get", s.ID, expired))
	u.RawQuery = p.Encode()
	if _, e = a.referenceURL(u.String()); e == nil {
		t.Fatal("expired addurl accepted")
	}
	if w = securityRequest(a, u.String(), "", ""); w.Code != 401 {
		t.Fatal("expired link accepted")
	}
	b, e := a.ticketUntil(s.ID, expired)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = a.ReadTicket(b); e == nil {
		t.Fatal("expired addfile accepted")
	}
	other, _, _ := fixture(t)
	source(t, other)
	if _, e = other.referenceURL(item.Link); e == nil {
		t.Fatal("shared admin key should not grant cross-instance access")
	}
}
func TestTransferLimitsAndLogs(t *testing.T) {
	a, p, _ := fixture(t)
	var out bytes.Buffer
	old := log.Writer()
	log.SetOutput(&out)
	defer log.SetOutput(old)
	s := source(t, a)
	a.Queue.maxFileBytes = s.Size - 1
	if _, e := a.Queue.Add(context.Background(), s.ID, false, ""); e == nil {
		t.Fatal("oversized file accepted")
	}
	a.Queue.maxFileBytes = s.Size
	a.Queue.maxQueue = 1
	id := addJob(t, a)
	other, e := a.Store.SaveSource(Source{Filename: "other.mkv", URL: "https://example.test/other", Size: 1})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = a.Queue.Add(context.Background(), other.ID, false, ""); e == nil {
		t.Fatal("queue full")
	}
	if got := addJob(t, a); got != id {
		t.Fatal("duplicate did not reuse job")
	}
	a.Queue.dailyBytes = s.Size
	free := a.Queue.freeSpace
	a.Queue.freeSpace = func() (uint64, error) { return 0, nil }
	a.Queue.Process(context.Background(), id)
	if p.resolves.Load() != 0 || job(t, a, id).Error != "insufficient free download space" {
		t.Fatal("resolution before disk check")
	}
	a.Queue.freeSpace = free
	if e = a.Queue.Action(id, "retry", false); e != nil {
		t.Fatal(e)
	}
	a.Queue.Process(context.Background(), id)
	if job(t, a, id).Status != "Completed" {
		t.Fatal("disk failure consumed daily budget")
	}
	second, e := a.Queue.Add(context.Background(), other.ID, false, "")
	if e != nil {
		t.Fatal(e)
	}
	a.Queue.Process(context.Background(), second)
	if p.resolves.Load() != 1 || job(t, a, second).Error != "daily transfer limit reached" {
		t.Fatal("budget not enforced")
	}
	if strings.Contains(out.String(), strings.TrimSuffix(testName, ".mkv")) {
		t.Fatal("private filename logged")
	}
}
func TestSecurityStateAcrossRestart(t *testing.T) {
	a, _, _ := fixture(t)
	id := addJob(t, a)
	link := a.resultLink(source(t, a).ID)
	day := time.Date(2026, 1, 1, 23, 59, 59, 0, time.UTC)
	if err := reserveUTC(a.Store.db, day, 7, 10); err != nil {
		t.Fatal(err)
	}
	path := strings.TrimSuffix(a.Store.lockFile.Name(), ".lock")
	a.Store.Close()
	store, e := OpenStore(path)
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	a.Store = store
	if _, e = a.referenceURL(link); e != nil {
		t.Fatal("link lost on restart", e)
	}
	if reserveUTC(store.db, day, 4, 10) == nil || reserveUTC(store.db, day, 3, 10) != nil || reserveUTC(store.db, day.Add(time.Second), 10, 10) != nil {
		t.Fatal("daily ledger incorrect")
	}
	cutoff := time.Now().Add(time.Hour)
	if e = store.prune(cutoff); e != nil {
		t.Fatal(e)
	}
	if _, e = a.referenceURL(link); e != nil {
		t.Fatal("pruning lost a live job source")
	}
	if e = store.Mutate(id, func(j *Job) error { j.Archived = true; return nil }); e != nil {
		t.Fatal(e)
	}
	if e = store.prune(cutoff); e != nil {
		t.Fatal(e)
	}
	if _, e = store.Job(id); e == nil {
		t.Fatal("archived job retained")
	}
	if _, e = a.referenceURL(link); e == nil {
		t.Fatal("unreferenced source retained")
	}
}
func TestRequestBounds(t *testing.T) {
	a, p, _ := fixture(t)
	for i := 0; i < 20; i++ {
		if securityRequest(a, "/api", "wrong", "").Code != 401 {
			t.Fatal("early lockout")
		}
	}
	if securityRequest(a, "/api", "wrong", "").Code != 429 || securityRequest(a, "/health", "", "").Code != 200 {
		t.Fatal("failure limit")
	}
	for i := 0; i < 61; i++ {
		_, err := a.Search(context.Background(), url.Values{"q": {fmt.Sprint(i)}})
		if (i == 60) != (err != nil) {
			t.Fatal(i, err)
		}
	}
	if p.searches.Load() != 60 {
		t.Fatal("upstream search limit")
	}
}
func TestSecurityConfig(t *testing.T) {
	for _, key := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY", "SEARCH_API_KEY", "DOWNLOAD_API_KEY"} {
		t.Setenv(key+"_FILE", "")
		t.Setenv(key, strings.Repeat(key, 4))
	}
	for _, key := range []string{"TMDB_ACCESS_TOKEN", "TMDB_ACCESS_TOKEN_FILE", "SONARR_URL", "SONARR_API_KEY", "SONARR_API_KEY_FILE", "RADARR_URL", "RADARR_API_KEY", "RADARR_API_KEY_FILE", "RSS_ENABLED", "RETENTION_DAYS", "DETAILED_LOGS", "ALLOW_DOWNLOAD_DELETE", "MAX_FILE_BYTES", "MAX_QUEUE_SIZE", "MAX_CONCURRENT_DOWNLOADS", "DAILY_TRANSFER_BYTES"} {
		t.Setenv(key, "")
	}
	if c, e := LoadConfig(); e != nil || c.SearchKey == "" || c.DownloadKey == "" || c.DetailedLogs || c.AllowDownloadDelete || c.MaxConcurrentDownloads != 1 || c.Retention != 30*24*time.Hour {
		t.Fatal("unsafe defaults", e)
	}
	t.Run("concurrent downloads", func(t *testing.T) {
		for _, invalid := range []string{"0", "-1", "3", "two"} {
			t.Setenv("MAX_CONCURRENT_DOWNLOADS", invalid)
			if _, err := LoadConfig(); err == nil {
				t.Fatalf("allowed concurrency %q", invalid)
			}
		}
		t.Setenv("MAX_CONCURRENT_DOWNLOADS", "2")
		c, err := LoadConfig()
		if err != nil || c.MaxConcurrentDownloads != 2 {
			t.Fatal("two downloads should be allowed", err)
		}
	})
	for k, v := range map[string]string{"SEARCH_API_KEY": os.Getenv("ADAPTER_API_KEY"), "DOWNLOAD_API_KEY": "short", "DAILY_TRANSFER_BYTES": "-1", "MAX_FILE_BYTES": "ten", "MAX_QUEUE_SIZE": "-3", "RETENTION_DAYS": "36501", "ALLOW_DOWNLOAD_DELETE": "maybe"} {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, v)
			if _, err := LoadConfig(); err == nil {
				t.Fatal("invalid setting accepted")
			}
		})
	}
}
