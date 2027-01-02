package adapter

import (
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func recoveryFixture(t *testing.T, tv bool) *upgradeFixture {
	t.Helper()
	f := setupUpgrade(t, tv)
	f.mode.Store("missing")
	c := f.Config
	c.SonarrUpgrades, c.RadarrUpgrades = false, false
	c.FailureRecoveryEnabled = true
	f.App = newTestApp(c, f.Store, f.p, f.Catalog, f.Queue)
	f.Queue.provider = &offlineProvider{fakeProvider: f.p}
	return f
}

func TestRecoveryReleaseIdentity(t *testing.T) {
	for _, category := range []string{"tv", "movies"} {
		t.Run(category, func(t *testing.T) {
			f := recoveryFixture(t, category == "tv")
			src := f.result(t)
			other := src
			other.Filename = strings.Replace(src.Filename, "1080p", "720p", 1)
			other.URL = "https://other.example.test/other"
			other, err := f.Store.SaveSource(other)
			if err != nil {
				t.Fatal(err)
			}
			var group sync.WaitGroup
			ids := make(chan string, 8)
			for range cap(ids) {
				group.Go(func() {
					id, err := f.Queue.Add(t.Context(), src.ID, false, category)
					if err != nil {
						t.Error(err)
					}
					ids <- id
				})
			}
			group.Wait()
			close(ids)
			id := <-ids
			for repeat := range ids {
				if repeat != id {
					t.Fatal("identical grabs received different IDs")
				}
			}
			reopenStore(t, f.App)
			for _, grab := range []struct{ source, cat string }{
				{other.ID, category}, {src.ID, ""}, {src.ID, "other"},
			} {
				if got, err := f.Queue.Add(t.Context(), grab.source, false, grab.cat); got != "" || !errors.Is(err, errGrabConflict) {
					t.Fatal("conflicting grab inherited an ID", got, err)
				}
			}
			f.Queue.Process(t.Context(), id)
			history := recoverySlots(t, f.App, "history", category)
			if len(history) != 1 || history[0]["nzo_id"] != id || history[0]["name"] != src.jobName() {
				t.Fatal("wrong failure attribution", history)
			}
			if got, err := f.Queue.Add(t.Context(), other.ID, false, category); err != nil || got == id {
				t.Fatal("could not grab replacement independently", err)
			}
		})
	}
}

func TestRecoveryRequiresExplicitGrab(t *testing.T) {
	for _, category := range []string{"*", "", "legacy"} {
		t.Run(category, func(t *testing.T) {
			f := recoveryFixture(t, false)
			rows, err := f.Search(t.Context(), url.Values{"t": {"search"}, "q": {"Fixture Movie 2026"}})
			if err != nil || len(rows) != 1 || rows[0].MovieID != 0 {
				t.Fatal("expected a generic movie", err)
			}
			ticket, err := f.Ticket(rows[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			grab := url.Values{"mode": {"addfile"}}
			switch category {
			case "legacy":
				f.Queue.failureRecovery = false
				grab.Set("cat", "movies")
			case "*":
				grab.Set("cat", "*")
			}
			response, err := f.Sab(t.Context(), grab, ticket)
			if err != nil {
				t.Fatal(err)
			}
			id := response.(map[string]any)["nzo_ids"].([]string)[0]
			reopenStore(t, f.App)
			f.Queue.failureRecovery = true
			if j := job(t, f.App, id); j.DownloadCategory() != "movies" || j.SourceID != f.result(t).ID {
				t.Fatal("expected a library match with a movies directory")
			}
			grab.Set("cat", "movies")
			if _, err := f.Sab(t.Context(), grab, ticket); !errors.Is(err, errGrabConflict) {
				t.Fatal("Radarr inherited an unowned job", err)
			}
			f.Queue.Process(t.Context(), id)
			if len(recoverySlots(t, f.App, "history", "movies")) != 0 {
				t.Fatal("inferred or legacy category triggered recovery")
			}
			if err := f.Queue.Action(id, "retry", false); err != nil {
				t.Fatal("manual retry lost", err)
			}
		})
	}
}

func TestRecoveryOptOutSurvivesRestart(t *testing.T) {
	for _, reason := range []string{"disabled", "downloads disabled", "no cap", "Sonarr removed", "Radarr removed", "unchanged"} {
		t.Run(reason, func(t *testing.T) {
			tv := reason != "Radarr removed"
			f := recoveryFixture(t, tv)
			src := f.result(t)
			cat := categoryDirectory(src.CategoryID())
			id, err := f.Queue.Add(t.Context(), src.ID, false, cat)
			if err != nil {
				t.Fatal(err)
			}
			f.Queue.Process(t.Context(), id)
			if !job(t, f.App, id).Archived {
				t.Fatal("offline job still active")
			}
			original, catalog := f.Config, f.Catalog
			restart := func(c Config, library Catalog) {
				t.Helper()
				reopenStore(t, f.App)
				q, err := NewQueue(f.Store, f.p, library, f.Queue.directory, "", c.DownloadsEnabled)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { q.Close() })
				f.App = newTestApp(c, f.Store, f.p, library, q)
				if err := q.RetireDisabledRecovery(); err != nil {
					t.Fatal(err)
				}
			}
			c, library := original, catalog
			switch reason {
			case "disabled":
				c.FailureRecoveryEnabled = false
				c.Limits.Daily = 0
			case "downloads disabled":
				c.DownloadsEnabled = false
			case "no cap":
				c.Limits.Daily = 0
			case "Sonarr removed":
				c.SonarrURL, c.SonarrKey, library = "", "", nil
			case "Radarr removed":
				c.RadarrURL, c.RadarrKey = "", ""
			}
			restart(c, library)
			check := func() {
				t.Helper()
				rows := recoverySlots(t, f.App, "history", cat)
				if reason == "unchanged" {
					if len(rows) != 1 || rows[0]["nzo_id"] != id {
						t.Fatal("normal restart lost the failure")
					}
				} else if len(rows) != 0 {
					t.Fatal("stale failure could trigger a replacement", rows)
				}
				if !job(t, f.App, id).Archived || len(recoverySlots(t, f.App, "queue", cat)) != 0 {
					t.Fatal("restart revived terminal job")
				}
			}
			check()
			restart(original, catalog)
			check()
		})
	}
}

func TestRecoveryEquivalentLinks(t *testing.T) {
	f := recoveryFixture(t, true)
	ctx := t.Context()
	const path = "/Media%2Fclip?sig=Case&x=1"
	const variant = "https://FILES.EXAMPLE.TEST:443" + path
	f.p.rows[0].URL = variant
	alias := f.result(t)
	ticket, err := f.Ticket(alias.ID)
	if err != nil {
		t.Fatal(err)
	}
	d := NewDiscovery(f.App, f.Queue.now())
	if err := d.Refresh(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if feed, err := d.Releases(); err != nil || len(feed) != 1 || feed[0].URL != variant {
		t.Fatal("original provider URL changed", err)
	}
	src := alias
	src.URL = "https://files.example.test" + path
	src.Mirrors = []mirror{{URL: "HTTP://mirror.test:80/link"}}
	src, err = f.Store.SaveSource(src)
	if err != nil {
		t.Fatal(err)
	}
	f.Queue.hostFallback = true
	id, err := f.Queue.Add(ctx, src.ID, false, "tv")
	if err != nil {
		t.Fatal(err)
	}
	f.Queue.Process(ctx, id)
	if checked := f.Queue.provider.(*offlineProvider).checked; len(checked) != 2 || checked[0] != src.URL || checked[1] != src.Mirrors[0].URL {
		t.Fatal("cooldown comparison changed provider requests", checked)
	}
	reopenStore(t, f.App)
	for range 2 {
		if rows, err := f.Search(ctx, f.query); err != nil || len(rows) != 0 {
			t.Fatal("equivalent link appeared in search", rows, err)
		}
		expireResults(f.Config.Accounts)
	}
	if feed, err := d.Releases(); err != nil || len(feed) != 0 {
		t.Fatal("equivalent link appeared in RSS", err)
	}
	if _, err := f.Sab(ctx, url.Values{"mode": {"addfile"}, "cat": {"tv"}}, ticket); !errors.Is(err, errRecentlyUnavailable) {
		t.Fatal("old ticket bypassed cooldown", err)
	}
	other := alias
	other.URL = "https://new.example.test/other"
	other.Mirrors = []mirror{{URL: "http://MIRROR.test/link"}}
	other, err = f.Store.SaveSource(other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Queue.Add(ctx, other.ID, false, "tv"); !errors.Is(err, errRecentlyUnavailable) {
		t.Fatal("mirror bypassed cooldown", err)
	}
	for _, distinct := range []string{
		"https://files.example.test:8443" + path,
		strings.Replace(variant, "Media", "media", 1),
		strings.Replace(variant, "%2F", "/", 1),
		strings.Replace(variant, "Case", "case", 1),
		strings.Replace(variant, "sig=Case&x=1", "x=1&sig=Case", 1),
	} {
		f.p.rows[0].URL = distinct
		expireResults(f.Config.Accounts)
		if got := f.result(t); got.URL != distinct {
			t.Fatal("distinct URL changed", got.URL)
		}
	}
	now := f.Queue.now()
	f.Queue.now = func() time.Time { return now.Add(time.Hour) }
	if _, err := f.Queue.Add(ctx, alias.ID, false, "tv"); err != nil {
		t.Fatal("cooldown did not expire", err)
	}
}
