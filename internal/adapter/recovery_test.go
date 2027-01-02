package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFailureRecoverySettings(t *testing.T) {
	for _, name := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY"} {
		t.Setenv(name, strings.Repeat("fixture-", 8))
	}
	const flag = "ARR_FAILURE_RECOVERY_ENABLED"
	t.Setenv("DAILY_TRANSFER_LIMIT_GIB", "10")
	if c, err := LoadConfig(); err != nil || c.FailureRecoveryEnabled {
		t.Fatal("expected recovery off by default", err)
	}
	t.Setenv(flag, "true")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("enabled without library")
	}
	for _, app := range []string{"SONARR", "RADARR"} {
		t.Run(app, func(t *testing.T) {
			t.Setenv(app+"_URL", "http://fixture")
			t.Setenv(app+"_API_KEY", "fixture-library")
			if c, err := LoadConfig(); err != nil || !c.FailureRecoveryEnabled {
				t.Fatal("recovery not enabled", err)
			}
			t.Setenv("DAILY_TRANSFER_LIMIT_GIB", "10")
			if err := os.Unsetenv("DAILY_TRANSFER_LIMIT_GIB"); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "ARR_FAILURE_RECOVERY_ENABLED") {
				t.Fatal("allowed recovery without transfer protection")
			}
		})
	}
}

type offlineProvider struct {
	*fakeProvider
	checked []string
	onCheck func()
}

func (p *offlineProvider) Check(_ context.Context, src Source) (FileQuote, error) {
	p.checked = append(p.checked, src.URL)
	if p.onCheck != nil {
		p.onCheck()
	}
	return FileQuote{}, errFileUnavailable
}

func recoverySlots(t *testing.T, a *App, mode, category string) []map[string]any {
	t.Helper()
	key := a.Config.DownloadKey
	if key == "" {
		key = a.Config.APIKey
	}
	w := securityRequest(a, "/api?mode="+mode+"&category="+category+"&limit=1&output=json", key, "")
	var response map[string]struct{ Slots []map[string]any }
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != 200 || response[mode].Slots == nil {
		t.Fatal("invalid SAB response", w.Code, err)
	}
	return response[mode].Slots
}

func TestFailureRecovery(t *testing.T) {
	for _, cat := range []string{"tv", "movies"} {
		t.Run(cat, func(t *testing.T) {
			ctx := t.Context()
			f := setupUpgrade(t, cat == "tv")
			if cat == "tv" {
				f.mode.Store("missing")
			}
			c := f.Config
			c.DownloadKey = "fixture-download"
			c.FailureRecoveryEnabled, c.HostFallbackEnabled, c.MaxQueue = true, true, 1
			f.App = newTestApp(c, f.Store, f.p, f.Catalog, f.Queue)
			f.p.rows = hostRows(f.p.rows[0].Filename)[1:]
			offline := &offlineProvider{fakeProvider: f.p}
			q := f.Queue
			q.provider = offline
			src := f.result(t)
			d := NewDiscovery(f.App, q.now())
			if err := d.Refresh(ctx, time.Now()); err != nil {
				t.Fatal(err)
			}
			if rows, err := d.Releases(); err != nil || len(rows) != 1 {
				t.Fatal("missing initial feed entry", len(rows), err)
			}

			ticket, err := f.Ticket(src.ID)
			if err != nil {
				t.Fatal(err)
			}
			grab := url.Values{"mode": {"addfile"}, "cat": {cat}}
			res, err := f.Sab(ctx, grab, ticket)
			if err != nil {
				t.Fatal(err)
			}
			id := res.(map[string]any)["nzo_ids"].([]string)[0]
			q.Process(ctx, id)
			if len(offline.checked) != 3 || f.p.resolves.Load() != 0 {
				t.Fatal("expected all three checks and no submission")
			}
			reopenStore(t, f.App)
			if rows := recoverySlots(t, f.App, "queue", cat); len(rows) != 0 {
				t.Fatal("failed item still queued", rows)
			}
			rows := recoverySlots(t, f.App, "history", cat)
			if len(rows) != 1 {
				t.Fatal("expected one failed history item", rows)
			}
			slot := rows[0]
			if slot["status"] != "Failed" || slot["nzo_id"] != id || slot["cat"] != cat ||
				slot["name"] != src.jobName() || slot["bytes"] != float64(src.Size) || slot["fail_message"] != "release unavailable on all checked hosts" {
				t.Fatal("unexpected SAB failure", slot)
			}
			if _, err := os.Stat(slot["storage"].(string)); !os.IsNotExist(err) {
				t.Fatal("failed job left a folder", err)
			}
			if report, err := q.transferReport(ctx, 1); err != nil || report.Budget.Used != 0 {
				t.Fatal("unexpected spending", err)
			}
			if err := q.Action(id, "retry", false); err == nil {
				t.Fatal("reported job could be retried")
			}
			// Arr requests file deletion on failed history cleanup. A scoped
			// key must never be able to delete data placed there afterwards.
			folder := slot["storage"].(string)
			if err := os.Mkdir(folder, 0700); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(folder, "untouched")
			if err := os.WriteFile(marker, nil, 0600); err != nil {
				t.Fatal(err)
			}
			remove := "/api?mode=history&name=delete&del_files=1&archive=0&value=" + id
			if w := securityRequest(f.App, remove+","+id, c.DownloadKey, ""); w.Code != 403 {
				t.Fatal("allowed batch deletion")
			}
			if w := securityRequest(f.App, remove, c.DownloadKey, ""); w.Code != 200 {
				t.Fatal("failed history cleanup", w.Code)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatal("history cleanup removed data", err)
			}
			reopenStore(t, f.App)
			if len(recoverySlots(t, f.App, "history", cat)) != 0 {
				t.Fatal("deleted failure visible")
			}
			if _, err := f.Sab(ctx, grab, ticket); !errors.Is(err, errRecentlyUnavailable) {
				t.Fatal("old ticket bypassed cooldown", err)
			}
			if rows, err := f.Search(ctx, f.query); err != nil || len(rows) != 0 {
				t.Fatal("cached search returned a rejected link", len(rows), err)
			}
			if rows, err := d.Releases(); err != nil || len(rows) != 0 {
				t.Fatal("RSS returned a rejected link", len(rows), err)
			}
			// A fresh release can claim the same library item immediately.
			q.provider = f.p
			replacement := f.p.rows[0]
			replacement.URL = "https://new.example.test/other"
			replacement.Filename = strings.Replace(replacement.Filename, "WEB-DL", "BluRay", 1)
			f.p.rows = append([]SearchRow{replacement}, f.p.rows...)
			expireResults(f.Config.Accounts)
			next := f.result(t)
			nextID, err := q.Add(ctx, next.ID, false, cat)
			if err != nil || nextID == id || next.URL != replacement.URL {
				t.Fatal("replacement blocked", err)
			}
			q.Process(ctx, nextID)
			if j := job(t, f.App, nextID); j.Status != "Completed" || f.p.resolves.Load() != 1 {
				t.Fatal(j.Status, j.Error)
			}
			if report, err := q.transferReport(ctx, 1); err != nil || report.Budget.Used != next.Size {
				t.Fatal("replacement charge", err)
			}
		})
	}
}

func TestReserveOnlyUpgradeRecovery(t *testing.T) {
	for _, first := range []string{"tv", "movies"} {
		t.Run(first+" first", func(t *testing.T) {
			ctx := t.Context()
			tv, movies := setupUpgrade(t, true), setupUpgrade(t, false)
			c := tv.Config
			c.RadarrURL, c.RadarrKey, c.RadarrUpgrades = movies.Config.RadarrURL, movies.Config.RadarrKey, true
			c.FailureRecoveryEnabled = true
			c.Limits = TransferLimits{Reserve: 50 * gib}
			q := tv.Queue
			a := newTestApp(c, tv.Store, tv.p, tv.Catalog, q)
			now := time.Date(2026, 12, 28, 23, 59, 59, 0, warsaw)
			q.now = func() time.Time { return now }
			order := []string{"tv", "movies"}
			if first == "movies" {
				order[0], order[1] = order[1], order[0]
			}
			for i, cat := range order {
				f := tv
				if cat == "movies" {
					f = movies
				}
				f.App = a
				f.p.rows[0].URL = "https://offline.test/" + cat
				a.Config.Accounts = testRegistry(f.p)
				src := f.result(t)
				if !src.isUpgrade() {
					t.Fatal("expected an upgrade")
				}
				id, err := q.Add(ctx, src.ID, false, cat)
				if err != nil {
					t.Fatal(err)
				}
				q.provider = &offlineProvider{fakeProvider: f.p}
				q.Process(ctx, id)
				reopenStore(t, a)
				if err := q.RetireDisabledRecovery(); err != nil {
					t.Fatal(err)
				}
				history := recoverySlots(t, a, "history", cat)
				if len(history) != 1 || history[0]["status"] != "Failed" || history[0]["nzo_id"] != id {
					t.Fatal("missing failed upgrade", history)
				}
				// The provider still shows 100 GiB after the first 30 GiB charge.
				// Midnight must not release that reservation for the other app.
				q.provider = &balanceProvider{f.p, 100 * gib, 30 * gib}
				src.URL = "https://replacement.test/" + cat
				replacement, err := a.Store.SaveSource(src)
				if err != nil {
					t.Fatal(err)
				}
				next, err := q.Add(ctx, replacement.ID, false, cat)
				if err != nil || next == id {
					t.Fatal("replacement rejected", err)
				}
				q.Process(ctx, next)
				j := job(t, a, next)
				if i == 0 {
					if j.Status != "Completed" || f.p.resolves.Load() != 1 {
						t.Fatal("large replacement blocked", j.Status, j.Error)
					}
				} else if !strings.Contains(j.Error, "minimum remaining") || j.Archived || j.RetryAt != 0 || f.p.resolves.Load() != 0 {
					t.Fatal("second replacement should stay paused without spending", j.Status, j.Error)
				}
				now = now.Add(time.Minute)
			}
			report, err := q.transferReport(ctx, 2)
			if err != nil || report.Budget != nil || report.Reserve != 50*gib || report.Estimated == nil || *report.Estimated != 70*gib {
				t.Fatal("wrong reserve or unexpected daily budget", report, err)
			}
		})
	}
}

func TestFailureRecoveryStaysPaused(t *testing.T) {
	for _, reason := range []string{"disabled", "no budget", "wrong category", "unmonitored", "prior reservation", "paid", "uncertain", "manual retry", "unmatched"} {
		t.Run(reason, func(t *testing.T) {
			ctx := t.Context()
			a, p, catalog := fixture(t)
			q := a.Queue
			q.failureRecovery = reason != "disabled"
			if reason != "no budget" {
				q.limits.Daily = gib
			}
			src := source(t, a)
			cat := "tv"
			if reason == "wrong category" {
				cat = "movies"
			}
			if reason == "unmatched" {
				src.SeriesID, src.TVDB = 0, 0
				src.Filename = "Different.Series.S01E02.mkv"
				var err error
				if src, err = a.Store.SaveSource(src); err != nil {
					t.Fatal(err)
				}
			}
			id, err := q.Add(ctx, src.ID, false, cat)
			if err != nil {
				t.Fatal(err)
			}
			offline := &offlineProvider{fakeProvider: p}
			switch reason {
			case "unmonitored":
				offline.onCheck = func() { catalog.exists.Store(true) }
			case "prior reservation":
				if _, err := a.Store.db.Exec("INSERT INTO transfer_attempts(job_id,day,bytes) VALUES(?,?,0)", id, "2025-12-31"); err != nil {
					t.Fatal(err)
				}
			case "uncertain", "paid", "manual retry":
				switch reason {
				case "uncertain":
					p.err = errFileUnavailable
				case "paid":
					q.validate = func(context.Context, string, string) error { return fail("corrupt file") }
				case "manual retry":
					q.failureRecovery = false
					q.provider = offline
				}
				q.Process(ctx, id)
				if j := job(t, a, id); j.Status != "Failed" || j.Archived {
					t.Fatal("initial failure released the job", j)
				}
				if reason != "manual retry" && p.resolves.Load() != 1 {
					t.Fatal("expected a submission")
				}
				if reason == "uncertain" {
					approveRetry(t, a, id)
				} else if err := q.Action(id, "retry", false); err != nil {
					t.Fatal(err)
				}
				q.failureRecovery = true
			}
			q.provider = offline
			q.Process(ctx, id)
			rows := recoverySlots(t, a, "queue", cat)
			if len(rows) != 1 || rows[0]["status"] != "Paused" || len(recoverySlots(t, a, "history", cat)) != 0 {
				t.Fatal("expected a manual pause", rows)
			}
			if j := job(t, a, id); j.Status != "Failed" || j.Archived {
				t.Fatal(j.Status, j.Error)
			}
		})
	}
}

func TestFailureRecoveryRecentHistory(t *testing.T) {
	a, p, _ := seasonFixture(t)
	a.Config.DownloadKey = "fixture-download"
	q := a.Queue
	q.failureRecovery, q.limits.Daily = true, gib
	episodes := seasonResults(t, a)[1:]
	older, err := q.Add(t.Context(), episodes[0].ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), older)
	if j := job(t, a, older); j.Status != "Completed" {
		t.Fatal(j.Status, j.Error)
	}
	q.provider = &offlineProvider{fakeProvider: p}
	id, err := q.Add(t.Context(), episodes[1].ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if page := recoverySlots(t, a, "history", "tv"); len(page) != 1 || page[0]["nzo_id"] != id {
		t.Fatal("recent failure outside Arr's history window", page)
	}
	remove := "/api?mode=history&name=delete&del_files=1&value=" + older
	if w := securityRequest(a, remove, a.Config.DownloadKey, ""); w.Code != 403 || job(t, a, older).Archived {
		t.Fatal("granted file deletion on a completed download")
	}
}

func TestFailureRecoveryExcludesSeasonPacks(t *testing.T) {
	a, p, _ := seasonFixture(t)
	a.Queue.failureRecovery, a.Queue.limits.Daily = true, gib
	id := seasonJob(t, a)
	a.Queue.provider = &offlineProvider{fakeProvider: p}
	a.Queue.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Failed" || j.Archived || p.resolves.Load() != 0 {
		t.Fatal("unexpected pack recovery", j.Status, j.Error)
	}
}

func TestFailureRecoveryCooldownAndBudget(t *testing.T) {
	ctx := t.Context()
	a, p, _ := fixture(t)
	c := a.Config
	c.FailureRecoveryEnabled = true
	c.Limits.Daily = int64(len(testData)) - 1
	q := a.Queue
	a = newTestApp(c, a.Store, p, a.Catalog, q)
	src := source(t, a)
	id, err := q.Add(ctx, src.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	q.provider = &offlineProvider{fakeProvider: p}
	q.Process(ctx, id)
	if len(recoverySlots(t, a, "history", "tv")) != 1 || len(recoverySlots(t, a, "history", "movies")) != 0 {
		t.Fatal("single host failure missing or visible in another category")
	}
	next := src
	next.URL = "https://other.example.test/next"
	next, err = a.Store.SaveSource(next)
	if err != nil {
		t.Fatal(err)
	}
	withMirror := next
	withMirror.Mirrors = []mirror{src.primary()}
	withMirror, err = a.Store.SaveSource(withMirror)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Add(ctx, withMirror.ID, false, "tv"); !errors.Is(err, errRecentlyUnavailable) {
		t.Fatal("stale mirror accepted", err)
	}
	now := q.now()
	q.now = func() time.Time { return now.Add(time.Hour) }
	if source(t, a).ID != src.ID {
		t.Fatal("cooldown did not expire")
	}
	q.provider = p
	alt, err := q.Add(ctx, next.ID, false, "tv")
	if err != nil || alt == id {
		t.Fatal("failed job retained the title", err)
	}
	q.Process(ctx, alt)
	if j := job(t, a, alt); j.Status != "Failed" || j.Archived || p.resolves.Load() != 0 {
		t.Fatal("replacement bypassed budget", j.Status, j.Error)
	}
}
