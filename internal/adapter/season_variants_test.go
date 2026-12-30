package adapter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSeasonVariantConfig(t *testing.T) {
	for _, key := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY"} {
		t.Setenv(key, strings.Repeat("fixture-", 8))
	}
	t.Setenv("SONARR_URL", "http://sonarr.test")
	t.Setenv("SONARR_API_KEY", "test")
	const flag = "SEASON_PACK_VARIANTS_ENABLED"
	t.Setenv(flag, "")
	if cfg, err := LoadConfig(); err != nil || cfg.SeasonPackVariants {
		t.Fatal(err)
	}
	t.Setenv(flag, "true")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "SEASON_PACKS_ENABLED") {
		t.Fatal(err)
	}
	t.Setenv("SEASON_PACKS_ENABLED", "true")
	if cfg, err := LoadConfig(); err != nil || !cfg.SeasonPackVariants {
		t.Fatal(err)
	}
	t.Setenv("DOWNLOADS_ENABLED", "true")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "MIN_TRANSFER_REMAINING_GIB") {
		t.Fatal(err)
	}
	t.Setenv("MIN_TRANSFER_REMAINING_GIB", "50")
	if _, err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
}

type variantFixture struct {
	*App
	p     *fakeProvider
	c     *fakeCatalog
	fault string
}

func setupVariants(t *testing.T) *variantFixture {
	t.Helper()
	a, p, c := seasonFixture(t)
	cfg := a.Config
	cfg.DownloadKey = "fixture-client"
	cfg.SeasonPackVariants = true
	cfg.SonarrURL = "http://sonarr.test"
	cfg.SonarrKey = "test"
	cfg.Limits.Reserve = 50 * gib
	c.shows[0].ProfileID = 3
	f := &variantFixture{App: NewApp(cfg, a.Store, p, c, a.Queue), p: p, c: c}
	for i := range p.rows {
		p.rows[i].Filename = strings.Replace(p.rows[i].Filename, "WEB-DL.mkv", "WEB-DL.H.264-GRP.mkv", 1)
	}
	p.rows[0].Filename = strings.Replace(p.rows[0].Filename, "E03.", "E03.Finał.", 1)
	p.rows[2].Filename = strings.Replace(p.rows[2].Filename, ".mkv", ".mp4", 1)
	f.Queue.packVariants.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Method != "GET" || req.Header.Get("X-Api-Key") != cfg.SonarrKey {
			t.Fatal("unexpected Sonarr request")
		}
		if f.fault == "offline" {
			return responseFor(nil, 503, nil), nil
		}
		if req.URL.Path == "/api/v3/qualityprofile" {
			return responseFor(fmt.Appendf(nil, `[{"id":3,"minFormatScore":0,"items":[{"allowed":true,"items":[{"allowed":%t,"quality":{"id":3}}]}]}]`, f.fault != "disabled quality"), 200, nil), nil
		}
		if req.URL.Path != "/api/v3/parse" {
			t.Fatal(req.URL.Path)
		}
		name := req.URL.Query().Get("title")
		pack := strings.Contains(name, ".COMPLETE")
		var eps []episode
		for i := 1; i <= 3; i++ {
			if pack || strings.Contains(name, fmt.Sprintf("E%02d", i)) {
				eps = append(eps, episode{SeriesID: 1, ID: 100 + i, Season: 1, Episode: i, Monitored: true, HasFile: new(false)})
			}
		}
		show := c.shows[0]
		lang, group, score, quality := "Polish", "GRP", 0, 3
		if pack {
			switch f.fault {
			case "duplicate ID":
				eps[1].ID = eps[0].ID
			case "renumbered":
				eps[1].ID++
				eps[2].ID--
			case "partial":
				eps = eps[:2]
			case "not full":
				pack = false
			case "pack score":
				score--
			case "changed group":
				group = "CHANGED"
			}
		} else if strings.Contains(name, "E02") {
			switch f.fault {
			case "series":
				show.TVDB++
			case "imported":
				eps[0].HasFile = new(true)
			case "id":
				eps[0].ID++
			case "group":
				group = "OTHER"
			case "language":
				lang = "English"
			case "inferred":
				lang = "Unknown"
			case "quality":
				quality++
			case "score":
				score--
			case "multiple":
				eps = append(eps, eps[0])
			}
		}
		b, _ := json.Marshal(map[string]any{"series": show, "episodes": eps, "customFormatScore": score, "languages": []languageTag{{"English"}, {"Polish"}}, "parsedEpisodeInfo": map[string]any{
			"fullSeason": pack, "quality": map[string]any{"quality": map[string]int{"id": quality}, "revision": map[string]int{"version": 1}}, "releaseGroup": group, "languages": []languageTag{{lang}},
		}})
		return responseFor(b, 200, nil), nil
	})
	return f
}

func TestSeasonVariantGrouping(t *testing.T) {
	for _, scenario := range []string{"both", "mixed only", "marker only", "ordinary wins", "cheaper container", "tie", "disabled", "wrong position", "twice", "same extension duplicate", "other host", "other domain", "subtitle", "different release", "extra number", "unsupported", "max size", "unavailable"} {
		t.Run(scenario, func(t *testing.T) {
			f := setupVariants(t)
			rows := f.p.rows
			want := false
			switch scenario {
			case "both":
				want = true
			case "mixed only", "ordinary wins":
				rows[0].Filename = strings.Replace(rows[0].Filename, ".Finał", "", 1)
				want = true
				if scenario == "ordinary wins" {
					other := rows[2]
					other.Filename = strings.Replace(other.Filename, "mp4", "mkv", 1)
					other.URL += "x"
					f.p.rows = append(rows, other)
				}
			case "marker only":
				rows[2].Filename = strings.Replace(rows[2].Filename, "mp4", "mkv", 1)
				rows[0].Filename = strings.Replace(rows[0].Filename, "Finał", "Finale", 1)
				want = true
			case "cheaper container", "tie":
				other := rows[1]
				other.Filename = strings.Replace(other.Filename, "mkv", "mp4", 1)
				other.URL += "x"
				if scenario == "cheaper container" {
					other.Size--
				}
				f.p.rows = append(rows, other)
				want = true
			case "disabled":
				f.Config.SeasonPackVariants = false
			case "wrong position":
				rows[1].Filename = strings.Replace(rows[1].Filename, "E01.", "E01.Finał.", 1)
			case "twice":
				rows[0].Filename = strings.Replace(rows[0].Filename, "Finał", "Finał.Finał", 1)
			case "same extension duplicate":
				other := rows[2]
				other.URL += "x"
				other.Size++
				f.p.rows = append(rows, other)
			case "other host":
				rows[0].Host = "other"
			case "other domain":
				rows[0].URL = "https://other.test/3"
			case "subtitle", "extra number":
				marker := "PLSUB"
				if scenario == "extra number" {
					marker = "F06"
				}
				for i := range rows {
					rows[i].Filename = strings.Replace(rows[i].Filename, "1080p", marker+".1080p", 1)
				}
			case "different release":
				rows[1].Filename = strings.Replace(rows[1].Filename, "GRP", "Other", 1)
			case "unsupported":
				rows[2].Filename = strings.Replace(rows[2].Filename, "mp4", "avi", 1)
			case "max size":
				f.Config.MaxFileBytes = 3*int64(len(testData)) - 1
			case "unavailable":
				f.c.exists.Store(true)
			}
			found := seasonResults(t, f.App)
			if len(found) != len(f.p.rows)+map[bool]int{true: 1}[want] || found[0].SeasonPack != want {
				t.Fatalf("got %d results, pack %t", len(found), found[0].SeasonPack)
			}
			if !want {
				return
			}
			pack := found[0]
			if (pack.Variant == nil) != (scenario == "ordinary wins") || strings.Contains(pack.Filename, "Finał") || strings.Contains(pack.Filename, "Finale") {
				t.Fatal(pack)
			}
			if scenario == "cheaper container" && pack.Parts[0] != f.p.rows[3] || scenario == "tie" && pack.Parts[0] != rows[1] {
				t.Fatal(pack.Parts)
			}
		})
	}
}

func TestSeasonVariantParser(t *testing.T) {
	for _, fault := range []string{"offline", "disabled quality", "not full", "pack score", "duplicate ID", "partial", "series", "id", "group", "language", "inferred", "quality", "score", "multiple", "imported"} {
		t.Run(fault, func(t *testing.T) {
			f := setupVariants(t)
			pack := seasonResults(t, f.App)[0]
			if pack.Variant == nil {
				t.Fatal("no candidate")
			}
			f.fault = fault
			if rows := seasonResults(t, f.App); len(rows) != 3 || rows[0].SeasonPack {
				t.Fatal("unsafe pack or lost singles")
			}
			if _, err := f.Queue.Add(t.Context(), pack.ID, false, ""); err == nil {
				t.Fatal("stale ticket accepted")
			}
		})
	}
}

func TestSeasonVariantApprovalAndImport(t *testing.T) {
	f := setupVariants(t)
	id := seasonJob(t, f.App)
	reopenStore(t, f.App)
	call := func(method, key, path string, code int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("X-Api-Key", key)
		w := httptest.NewRecorder()
		f.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatal(w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	admin, client := f.Config.APIKey, f.Config.DownloadKey
	b := call("GET", admin, "/api?mode=queue", 200)
	var view struct {
		Queue struct {
			Slots []struct {
				Files []struct {
					Filename string
					Cost     int64 `json:"max_transfer_bytes"`
				} `json:"season_files"`
				Revision uint64 `json:"review_revision"`
				Max      int64  `json:"max_transfer_bytes"`
				Status   string
			}
		}
	}
	if json.Unmarshal(b, &view) != nil || len(view.Queue.Slots) != 1 || bytes.Contains(b, []byte("files.test")) {
		t.Fatal(string(b))
	}
	slot := view.Queue.Slots[0]
	if slot.Status != "Paused" || slot.Max != int64(3*len(testData)) || len(slot.Files) != 3 {
		t.Fatal(slot)
	}
	for i, row := range []SearchRow{f.p.rows[1], f.p.rows[2], f.p.rows[0]} {
		if slot.Files[i].Filename != row.Filename || slot.Files[i].Cost != row.Size {
			t.Fatal(slot)
		}
	}
	approve := fmt.Sprintf("/api?mode=queue&name=approve&review_revision=%d&value=%s", slot.Revision, id)
	call("GET", admin, approve, 403)
	call("POST", client, approve, 403)
	call("POST", admin, approve+","+id, 403)
	call("POST", client, "/api?mode=queue&name=resume&value="+id, 403)
	for _, action := range []string{"resume", "retry"} {
		if f.Queue.Action(id, action, false) == nil {
			t.Fatal("bypassed approval", action)
		}
	}
	if f.Queue.Process(t.Context(), id) || f.p.resolves.Load() != 0 {
		t.Fatal("unapproved download")
	}
	if _, err := f.Queue.Add(t.Context(), source(t, f.App).ID, false, ""); err == nil {
		t.Fatal("overlap during review")
	}
	if !bytes.Contains(call("POST", admin, approve, 200), []byte(`"status":true`)) {
		t.Fatal("approval failed")
	}
	reopenStore(t, f.App)
	f.Queue.Process(t.Context(), id)
	j := job(t, f.App, id)
	if j.Status != "Completed" || f.p.resolves.Load() != 3 {
		t.Fatal(j)
	}
	folder, err := f.Queue.Folder(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range f.p.rows {
		data, err := os.ReadFile(filepath.Join(folder, row.Filename))
		if err != nil || !bytes.Equal(data, testData) {
			t.Fatal(row.Filename, err)
		}
	}
}

func TestSeasonVariantSpending(t *testing.T) {
	for _, scenario := range []string{"price increase", "reserve", "disabled", "renumbered", "missing limits", "lost approval", "changed group", "changed member", "remapped after first", "price after first", "unpriced", "changed selection"} {
		t.Run(scenario, func(t *testing.T) {
			f := setupVariants(t)
			q := f.Queue
			if scenario == "unpriced" {
				q.provider = seasonProvider{f.p, func(Source) (FileQuote, error) { return FileQuote{Hash: "test"}, nil }}
				if _, err := q.Add(t.Context(), seasonResults(t, f.App)[0].ID, false, ""); err == nil {
					t.Fatal("unpriced approval")
				}
				return
			}
			id := seasonJob(t, f.App)
			f.approvePack(t, id)
			reopenStore(t, f.App)
			var want int32
			switch scenario {
			case "disabled":
				q.packVariants = nil
			case "renumbered", "changed group":
				f.fault = scenario
			case "missing limits":
				q.limits = TransferLimits{}
			case "lost approval":
				if err := f.Store.Mutate(id, func(j *Job) error { j.ReviewRevision = 0; return nil }); err != nil {
					t.Fatal(err)
				}
			case "reserve":
				q.limits.Reserve = 100*gib - (gib+99)/100 - 2*int64(len(testData))
			case "changed member":
				f.fault = "id"
			case "remapped after first":
				want = 1
				q.provider = seasonProvider{f.p, func(s Source) (FileQuote, error) {
					if f.p.resolves.Load() == 1 {
						f.fault = "id"
					}
					return FileQuote{Hash: "test", Charge: &s.Size}, nil
				}}
			case "price increase", "price after first":
				if scenario == "price after first" {
					want = 1
				}
				q.provider = seasonProvider{f.p, func(s Source) (FileQuote, error) {
					if f.p.resolves.Load() >= want && s.Filename == f.p.rows[2].Filename {
						s.Size++
					}
					return FileQuote{Hash: "test", Charge: &s.Size}, nil
				}}
			case "changed selection":
				pack := seasonResults(t, f.App)[0]
				pack.Parts[0].URL += "x"
				other, err := f.Store.SaveSource(pack)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := q.Add(t.Context(), other.ID, false, ""); err == nil {
					t.Fatal("reused approval")
				}
				return
			}
			q.Process(t.Context(), id)
			j := job(t, f.App, id)
			if j.Status != "Failed" || f.p.resolves.Load() != want {
				t.Fatal(j, f.p.resolves.Load())
			}
			if scenario != "price increase" {
				return
			}
			if q.Action(id, "resume", false) == nil || q.Action(id, "retry", false) == nil {
				t.Fatal("failed pack resumed without approval")
			}
			f.approvePack(t, id)
			q.Process(t.Context(), id)
			if j = job(t, f.App, id); j.Status != "Failed" || f.p.resolves.Load() != 0 || len(j.TransferCosts) != 3 {
				t.Fatal("retry raised ceilings", j)
			}
		})
	}
}

func TestSeasonVariantServerCopies(t *testing.T) {
	for _, scenario := range []string{"reuse", "disappears before approval", "disappears after preflight"} {
		t.Run(scenario, func(t *testing.T) {
			f := setupVariants(t)
			account := &mirrorAccount{fakeProvider: f.p, server: true}
			for i, r := range f.p.rows {
				file := finishedMirror(r.URL, fmt.Sprint(i+1))
				file.Name = r.Filename
				account.files = append(account.files, file)
			}
			q := f.Queue
			q.provider, q.serverDownloads = account, true
			id := seasonJob(t, f.App)
			if j := job(t, f.App, id); len(j.TransferCosts) != 3 || j.TransferCosts[0] != 0 || j.TransferCosts[1] != 0 || j.TransferCosts[2] != 0 {
				t.Fatal("expected free reuse", j)
			}
			switch scenario {
			case "disappears before approval":
				account.files = nil
			case "disappears after preflight":
				account.lists = 0
				account.afterSelection = []serverFile{}
			}
			f.approvePack(t, id)
			q.Process(t.Context(), id)
			j := job(t, f.App, id)
			if account.posts != 0 || account.resolves.Load() != 0 {
				t.Fatal("replaced free copy with purchase")
			}
			if scenario == "reuse" {
				if j.Status != "Completed" {
					t.Fatal(j)
				}
			} else if j.Status != "Failed" || j.Volume != 0 {
				t.Fatal(j)
			}
		})
	}
}
