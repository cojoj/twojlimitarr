package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type packReviewSlot struct {
	ID       string `json:"nzo_id"`
	Revision uint64 `json:"review_revision"`
	Max      int64  `json:"max_transfer_bytes"`
	Files    []struct {
		Max int64 `json:"max_transfer_bytes"`
	} `json:"season_files"`
}

func (f *variantFixture) reviewSlot(t *testing.T, id string) packReviewSlot {
	t.Helper()
	r := httptest.NewRequest("GET", "/api?mode=queue", nil)
	r.Header.Set("X-Api-Key", f.Config.APIKey)
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	var view struct {
		Queue struct {
			Slots []packReviewSlot
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	for _, slot := range view.Queue.Slots {
		if slot.ID == id && slot.Revision > 0 {
			return slot
		}
	}
	t.Fatalf("no pending review for %s", id)
	return packReviewSlot{}
}

func (f *variantFixture) reviewRevision(t *testing.T, id string) uint64 {
	t.Helper()
	return f.reviewSlot(t, id).Revision
}

func (f *variantFixture) postAction(t *testing.T, id, key, action string) bool {
	t.Helper()
	r := httptest.NewRequest("POST", "/api?mode=queue&value="+id+"&name="+action, nil)
	r.Header.Set("X-Api-Key", key)
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	if w.Code == http.StatusForbidden {
		return false
	}
	var result struct{ Status bool }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatal(w.Code, w.Body.String())
	}
	return result.Status
}

func (f *variantFixture) approvePack(t *testing.T, id string) uint64 {
	t.Helper()
	revision := f.reviewRevision(t, id)
	if !f.postAction(t, id, f.Config.APIKey, fmt.Sprintf("approve&review_revision=%d", revision)) {
		t.Fatal("valid review rejected")
	}
	return revision
}

func TestSeasonVariantDirectPause(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			f := setupVariants(t)
			q := f.Queue
			id := seasonJob(t, f.App)
			first := f.approvePack(t, id)
			client := f.Config.DownloadKey
			prior := q.client.Transport
			q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if !f.postAction(t, id, client, "pause") {
					t.Fatal("pause failed")
				}
				if f.postAction(t, id, client, "resume") {
					t.Fatal("immediate resume accepted")
				}
				return nil, context.Canceled
			})
			q.Process(t.Context(), id)
			q.client.Transport = prior
			if restart {
				reopenStore(t, f.App)
			}
			if j := job(t, f.App, id); j.Status != "Paused" || j.AttemptID == 0 || j.Error == "" {
				t.Fatal(j)
			}
			if f.reviewRevision(t, id) == first || f.postAction(t, id, client, "resume") || f.postAction(t, id, f.Config.APIKey, "resume") || q.Action(id, "retry", false) == nil || q.Process(t.Context(), id) {
				t.Fatal("unfinished paid episode resumed without new approval")
			}
			if f.p.resolves.Load() != 1 {
				t.Fatal("unexpected repeat purchase")
			}
			f.approvePack(t, id)
			q.Process(t.Context(), id)
			if j := job(t, f.App, id); j.Status != "Completed" || f.p.resolves.Load() != 4 {
				t.Fatal(j)
			}
		})
	}
}

type uncertainPackProvider struct{ *fakeProvider }

func (p uncertainPackProvider) Download(ctx context.Context, h string, reserve func() error) (string, error) {
	raw, err := p.fakeProvider.Download(ctx, h, reserve)
	if err == nil && p.resolves.Load() == 1 {
		return "", errors.New("connection dropped after submission")
	}
	return raw, err
}

func TestSeasonVariantStaleApproval(t *testing.T) {
	f := setupVariants(t)
	q := f.Queue
	q.provider = uncertainPackProvider{f.p}
	id := seasonJob(t, f.App)
	if f.postAction(t, id, f.Config.APIKey, "approve") {
		t.Fatal("approval without revision")
	}
	old := f.approvePack(t, id)
	q.Process(t.Context(), id)
	if j := job(t, f.App, id); j.Status != "Failed" || j.AttemptID == 0 {
		t.Fatal(j)
	}
	current := f.reviewRevision(t, id)
	reopenStore(t, f.App)
	for _, action := range []string{"approve", fmt.Sprintf("approve&review_revision=%d", old)} {
		if f.postAction(t, id, f.Config.APIKey, action) || q.Process(t.Context(), id) || f.p.resolves.Load() != 1 {
			t.Fatal("retried uncertain purchase")
		}
	}
	if current == old || current != f.approvePack(t, id) {
		t.Fatal("review changed on restart or stale request")
	}
	q.Process(t.Context(), id)
	if j := job(t, f.App, id); j.Status != "Completed" || f.p.resolves.Load() != 4 {
		t.Fatal(j)
	}
}

func TestSeasonVariantSafePauses(t *testing.T) {
	for _, at := range []string{"before purchase", "verified file", "server copy"} {
		t.Run(at, func(t *testing.T) {
			f := setupVariants(t)
			q := f.Queue
			var account *mirrorAccount
			if at == "server copy" {
				account = &mirrorAccount{fakeProvider: f.p, server: true}
				for i, r := range f.p.rows {
					file := finishedMirror(r.URL, fmt.Sprint(i+1))
					file.Name = r.Filename
					account.files = append(account.files, file)
				}
				q.provider, q.serverDownloads = account, true
			}
			id := seasonJob(t, f.App)
			f.approvePack(t, id)
			pause := func() {
				if err := q.Action(id, "pause", false); err != nil {
					t.Fatal(err)
				}
			}
			switch at {
			case "before purchase":
				pause()
			case "verified file":
				validate := q.validate
				q.validate = func(context.Context, string, string) error { pause(); return context.Canceled }
				q.Process(t.Context(), id)
				q.validate = validate
			case "server copy":
				prior := q.client.Transport
				q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) { pause(); return nil, context.Canceled })
				q.Process(t.Context(), id)
				q.client.Transport = prior
			}
			reopenStore(t, f.App)
			if !f.postAction(t, id, f.Config.DownloadKey, "resume") {
				t.Fatal("safe resume blocked")
			}
			q.Process(t.Context(), id)
			if j := job(t, f.App, id); j.Status != "Completed" {
				t.Fatal(j)
			}
			if account == nil && f.p.resolves.Load() != 3 || account != nil && (account.posts != 0 || f.p.resolves.Load() != 0) {
				t.Fatal("unexpected purchases")
			}
		})
	}
}

func TestSeasonVariantRemapBeforePublication(t *testing.T) {
	f := setupVariants(t)
	q := f.Queue
	id := seasonJob(t, f.App)
	f.approvePack(t, id)
	prior := q.client.Transport
	q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if f.p.resolves.Load() == 3 {
			f.fault = "id"
		}
		return prior.RoundTrip(req)
	})
	q.Process(t.Context(), id)
	if j := job(t, f.App, id); j.Status != "Failed" || j.Volume != 3 || f.p.resolves.Load() != 3 {
		t.Fatal(j)
	}
	folder, err := q.Folder(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Fatal("published incorrect mapping")
	}
	f.fault = ""
	reopenStore(t, f.App)
	f.approvePack(t, id)
	q.Process(t.Context(), id)
	if j := job(t, f.App, id); j.Status != "Completed" || f.p.resolves.Load() != 3 {
		t.Fatal(j)
	}
	if files, err := os.ReadDir(folder); err != nil || len(files) != 3 {
		t.Fatal("staged files lost", err)
	}
}

func TestSeasonVariantRecoveryAfterRename(t *testing.T) {
	f := setupVariants(t)
	id := seasonJob(t, f.App)
	f.approvePack(t, id)
	// Fail both completion writes after the directory rename.
	if _, err := f.Store.db.Exec(`CREATE TRIGGER stop_completion BEFORE UPDATE ON jobs
		WHEN NEW.status='Completed' BEGIN SELECT RAISE(FAIL,'interrupted'); END`); err != nil {
		t.Fatal(err)
	}
	f.Queue.Process(t.Context(), id)
	if j := job(t, f.App, id); j.Status != "Downloading" || j.Volume != 3 {
		t.Fatal("missed interruption", j)
	}
	if _, err := f.Store.db.Exec("DROP TRIGGER stop_completion"); err != nil {
		t.Fatal(err)
	}
	reopenStore(t, f.App)
	f.fault = "id"
	f.Queue.Process(t.Context(), id)
	if j := job(t, f.App, id); j.Status != "Failed" || f.reviewSlot(t, id).Max != 0 {
		t.Fatal("stale mapping exposed to Sonarr", j)
	}
	folder, err := f.Queue.Folder(id)
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(folder); err != nil || len(entries) != 3 {
		t.Fatal("published files lost", err)
	}
	f.fault = ""
	f.approvePack(t, id)
	f.Queue.Process(t.Context(), id)
	if j := job(t, f.App, id); j.Status != "Completed" || f.p.resolves.Load() != 3 {
		t.Fatal("recovery failed or bought another copy", j)
	}
}

type variantCatalog struct{ *fakeCatalog }

func (c variantCatalog) UpgradeTargets(context.Context, Series, qualityProfiles) (upgradeTargets, error) {
	return upgradeTargets{{1, 1}: {}, {1, 2}: {}, {1, 3}: {}}, nil
}

func TestSeasonVariantOverflow(t *testing.T) {
	for _, upgrades := range []bool{false, true} {
		for _, tc := range []struct {
			name, token, ext string
			mixed, wantPack  bool
		}{
			{"mixed", "E04", "mkv", true, false},
			{"mixed extra finale", "E04.Finał", "mkv", true, false},
			{"uniform", "E04", "mkv", false, false},
			{"extra finale", "E04.Finał", "mkv", false, false},
			{"other container", "E04", "mp4", false, false},
			{"finale in other container", "E04.Finale", "mp4", false, false},
			{"early finale", "E02.Finale", "mkv", false, false},
			{"other host", "E04", "mp4", false, true},
			{"other domain", "E04.Finale", "mkv", false, true},
			{"other release", "E04", "mkv", true, true},
			{"disabled", "E04.Finał", "mkv", false, true},
		} {
			t.Run(fmt.Sprintf("%s/upgrades=%t", tc.name, upgrades), func(t *testing.T) {
				f := setupVariants(t)
				f.Config.SonarrUpgrades = upgrades
				f.Catalog = variantCatalog{f.c}
				rows := f.p.rows
				rows[0].Filename = strings.Replace(rows[0].Filename, "Finał.", "", 1)
				if !tc.mixed {
					rows[2].Filename = strings.Replace(rows[2].Filename, "mp4", "mkv", 1)
				}
				extra := rows[0]
				extra.Filename = strings.NewReplacer("E03", tc.token, ".mkv", "."+tc.ext).Replace(extra.Filename)
				extra.URL += "4"
				switch tc.name {
				case "other host":
					extra.Host = "other"
				case "other domain":
					extra.URL = "https://other.test/4"
				case "disabled":
					f.Config.SeasonPackVariants = false
				case "other release":
					extra.Filename = strings.Replace(extra.Filename, "GRP", "Other", 1)
				}
				f.p.rows = append(rows, extra)
				results := seasonResults(t, f.App)
				if len(results) < 3 || results[0].SeasonPack != tc.wantPack {
					t.Fatal("wrong pack decision", len(results))
				}
				for _, s := range results {
					if upgrades && s.Episode == 4 {
						t.Fatal("unlisted episode leaked into results")
					}
				}
				if !upgrades && !tc.wantPack {
					checkConflictOrder(t, f, results, extra.URL)
				}
			})
		}
	}
}

func checkConflictOrder(t *testing.T, f *variantFixture, singles []Source, extraURL string) {
	t.Helper()
	var extra Source
	var rows []Source
	for _, s := range singles {
		if s.URL == extraURL {
			extra = s
		} else {
			rows = append(rows, s)
		}
	}
	if extra.URL == "" || len(rows) != 3 {
		t.Fatal("missing individual results")
	}
	for _, ordered := range [][]Source{append([]Source{extra}, rows...), append(rows, extra)} {
		got, err := f.withSeasonPacks(t.Context(), indexTV(f.c.shows, nil), f.c.shows[0], 1, ordered, nil)
		if err != nil || len(got) != 4 || got[0].SeasonPack {
			t.Fatal("conflict depends on row order", err)
		}
	}
}

func TestSeasonVariantSubtitleMarkers(t *testing.T) {
	for _, tag := range []string{"Subtitles.PL", "[SUBTITLES PL]", "PolishSubtitles", "SUBTITLE-ENG", "PL_Napisy", "Sub.Title.PL", "MultiSubs.PL", "SoftSubs.PL", "PL.HardSubs", "ENG.HARDSUBBED"} {
		t.Run(tag, func(t *testing.T) {
			f := setupVariants(t)
			for i := range f.p.rows {
				r := &f.p.rows[i]
				r.Filename = strings.Replace(r.Filename, "1080p", tag+".1080p", 1)
			}
			if rows := seasonResults(t, f.App); len(rows) != 3 || rows[0].SeasonPack {
				t.Fatal("subtitle used as audio evidence")
			}
		})
	}
}

func TestSeasonVariantIncompleteMedia(t *testing.T) {
	for _, tags := range [][]string{{"CD1"}, {"CD2"}, {"DISC1"}, {"Disk.02"}, {"[Pt1]"}, {"Part-2"}, {"1of2"}, {"CD1of2"}, {"SAMPLE"}, {"Trailer"}, {"CD1", "CD2"}, {"DISC1", "DISC2"}} {
		t.Run(strings.Join(tags, "+"), func(t *testing.T) {
			f := setupVariants(t)
			rows := f.p.rows
			f.p.rows = nil
			for _, label := range tags {
				for _, row := range rows {
					row.Filename = strings.Replace(row.Filename, "1080p", "PL."+label+".1080p", 1)
					row.URL += label
					f.p.rows = append(f.p.rows, row)
				}
			}
			if got := seasonResults(t, f.App); len(got) != len(f.p.rows) || got[0].SeasonPack {
				t.Fatal("incomplete media offered or singles lost", len(got))
			}
			for i := range f.p.rows {
				r := &f.p.rows[i]
				r.Filename = strings.NewReplacer(".Finał.", ".", ".mp4", ".mkv").Replace(r.Filename)
			}
			expireResults(f.Config.Accounts)
			if got := seasonResults(t, f.App); len(got) != len(f.p.rows) || got[0].SeasonPack {
				t.Fatal("incomplete media offered as an automatic pack")
			}
		})
	}
}

func TestSeasonVariantMarkerBoundaries(t *testing.T) {
	f := setupVariants(t)
	f.c.shows[0].Title = "Trailer Park Sample"
	for i := range f.p.rows {
		row := &f.p.rows[i]
		row.Filename = strings.NewReplacer("Przykladowy.Serial.PL", "Trailer.Park.Sample", "1080p", "PL.1080p.DD5.1.Trailerside").Replace(row.Filename)
	}
	if rows := seasonResults(t, f.App); len(rows) != 4 || rows[0].Variant == nil {
		t.Fatal("title or quality mistaken for a marker")
	}
}

func TestSeasonVariantImportFolder(t *testing.T) {
	f := setupVariants(t)
	a := f.App
	id := seasonJob(t, a)
	// Sonarr 4.0.20 parsed the leading 02 as an absolute episode number
	// when this job ID was used as the name of the published directory.
	const reproducedID = "SABnzbd_nzo_02b5b93e9c04a21ba2c7a731eda07d92"
	if _, err := a.Store.db.Exec("UPDATE jobs SET id=?, data=replace(CAST(data AS text), ?, ?) WHERE id=?", reproducedID, id, reproducedID, id); err != nil {
		t.Fatal(err)
	}
	id = reproducedID
	f.approvePack(t, id)
	a.Queue.Process(t.Context(), id)
	reopenStore(t, a)
	folder, err := a.Queue.Folder(id)
	if err != nil || strings.ContainsAny(filepath.Base(folder), "0123456789") {
		t.Fatal(folder, err)
	}
	if files, err := os.ReadDir(folder); err != nil || len(files) != 3 {
		t.Fatal("missing published pack", err)
	}
	history, err := a.Sab(t.Context(), url.Values{"mode": {"history"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(history)
	if err != nil || !strings.Contains(string(b), id) || !strings.Contains(string(b), folder) {
		t.Fatal("wrong client storage", string(b), err)
	}
	if err := a.Queue.Action(id, "delete", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Fatal("pack folder left behind", err)
	}
}

type submittedPackProvider struct{ *mirrorAccount }

func (p submittedPackProvider) startServer(_ context.Context, hash string, reserve func() error) error {
	for i, r := range p.rows {
		if hash == r.URL {
			if err := reserve(); err != nil {
				return err
			}
			p.posts++
			file := finishedMirror(r.URL, fmt.Sprint(i+1))
			file.Name = r.Filename
			p.files = append(p.files, file)
			return nil
		}
	}
	return errors.New("unknown server request")
}

func TestSeasonVariantResumePaidServerJob(t *testing.T) {
	f := setupVariants(t)
	q := f.Queue
	p := submittedPackProvider{&mirrorAccount{fakeProvider: f.p, server: true}}
	q.provider, q.serverDownloads = p, true
	id := seasonJob(t, f.App)
	f.approvePack(t, id)
	prior := q.client.Transport
	q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		if err := q.Action(id, "pause", false); err != nil {
			t.Fatal(err)
		}
		return nil, context.Canceled
	})
	q.Process(t.Context(), id)
	q.client.Transport = prior
	reopenStore(t, f.App)
	if j := job(t, f.App, id); j.Server == nil || j.AttemptID == 0 || p.posts != 1 {
		t.Fatal(j)
	}
	if !f.postAction(t, id, f.Config.DownloadKey, "resume") {
		t.Fatal("server job required a second approval")
	}
	q.Process(t.Context(), id)
	if j := job(t, f.App, id); j.Status != "Completed" || p.posts != 3 || f.p.resolves.Load() != 0 {
		t.Fatal(j, p.posts)
	}
}

func TestSeasonVariantRemainingTransfer(t *testing.T) {
	for _, scenario := range []string{"verified", "submitted server", "uncertain direct"} {
		t.Run(scenario, func(t *testing.T) {
			f := setupVariants(t)
			q := f.Queue
			server := submittedPackProvider{&mirrorAccount{fakeProvider: f.p, server: true}}
			unit := int64(len(testData))
			want, purchases := 2*unit, 3
			switch scenario {
			case "submitted server":
				q.provider, q.serverDownloads = server, true
			case "uncertain direct":
				q.provider = uncertainPackProvider{f.p}
				want, purchases = 3*unit, 4
			}
			id := seasonJob(t, f.App)
			f.approvePack(t, id)
			validate, transport := q.validate, q.client.Transport
			if scenario == "verified" {
				q.validate = func(context.Context, string, string) error { return fail("probe unavailable") }
			} else if scenario == "submitted server" {
				q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
					return responseFor(nil, http.StatusForbidden, nil), nil
				})
			}
			q.Process(t.Context(), id)
			q.validate, q.client.Transport = validate, transport
			reopenStore(t, f.App)
			if j := job(t, f.App, id); j.Status != "Failed" || j.Volume != 0 || server.posts+int(f.p.resolves.Load()) != 1 {
				t.Fatal("expected one submission", j)
			}
			slot := f.reviewSlot(t, id)
			if slot.Max != want || len(slot.Files) != 3 || slot.Files[0].Max != unit {
				t.Fatalf("want %d remaining with original ceiling %d, got %+v", want, unit, slot)
			}
			if scenario == "verified" {
				q.validate = func(ctx context.Context, path, name string) error {
					if strings.Contains(name, "E02") {
						return fail("second probe unavailable")
					}
					return validate(ctx, path, name)
				}
				f.approvePack(t, id)
				q.Process(t.Context(), id)
				q.validate = validate
				if slot := f.reviewSlot(t, id); slot.Max != unit || len(slot.Files) != 3 || slot.Files[0].Max != unit || slot.Files[1].Max != unit {
					t.Fatal("retry lost ceilings or counted verified episodes", slot)
				}
			}
			f.approvePack(t, id)
			q.Process(t.Context(), id)
			if j := job(t, f.App, id); j.Status != "Completed" || server.posts+int(f.p.resolves.Load()) != purchases {
				t.Fatal("retry did not match estimate", j)
			}
		})
	}
}
