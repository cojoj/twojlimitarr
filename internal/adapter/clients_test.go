package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSonarrMonitoringAndCalendarBoundaries(t *testing.T) {
	since := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	now := since.Add(12 * time.Hour)
	monitored := true
	exists := false
	duplicate := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "fixture-sonarr-key" {
			t.Error("missing Sonarr auth")
		}
		switch r.URL.Path {
		case "/api/v3/series":
			json.NewEncoder(w).Encode([]Series{{ID: 1, TVDB: 100, Title: "Fixture", Monitored: monitored}})
		case "/api/v3/episode":
			eps := []episode{{SeriesID: 1, Season: 1, Episode: 2, Monitored: true, HasFile: &exists}}
			if duplicate {
				eps = append(eps, eps[0])
			}
			json.NewEncoder(w).Encode(eps)
		case "/api/v3/calendar":
			if r.URL.Query().Get("start") != since.Format(time.RFC3339) || r.URL.Query().Get("includeUnmonitored") != "false" {
				t.Error("calendar bounds missing")
			}
			eps := []episode{}
			for i, stamp := range []time.Time{since.Add(-time.Second), since, now, now.Add(time.Second)} {
				eps = append(eps, episode{SeriesID: 1, Season: 1, Episode: i + 1, Monitored: true, HasFile: new(false), AirDate: stamp.Format(time.RFC3339)})
			}
			eps = append(eps, episode{SeriesID: 1, Season: 1, Episode: 5, Monitored: false, AirDate: since.Format(time.RFC3339)}, episode{SeriesID: 1, Season: 1, Episode: 6, Monitored: true, HasFile: new(true), AirDate: since.Format(time.RFC3339)})
			json.NewEncoder(w).Encode(eps)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	s := NewSonarr(srv.URL, "fixture-sonarr-key")
	src := Source{SeriesID: 1, Season: 1, Episode: 2, Filename: "Fixture.S01E02.mkv"}
	a, _, _ := fixture(t)
	q := a.Queue
	q.catalog = s
	if err := q.eligible(t.Context(), src); err != nil {
		t.Fatal(err)
	}
	exists = true
	if err := q.eligible(t.Context(), src); err == nil {
		t.Fatal("existing episode accepted")
	}
	exists = false
	duplicate = true
	if err := q.eligible(t.Context(), src); err == nil {
		t.Fatal("ambiguous episode accepted")
	}
	candidates, _, e := s.Candidates(context.Background(), since, now, nil)
	if e != nil || len(candidates) != 2 || candidates[0].Episode != 2 || candidates[1].Episode != 3 {
		t.Fatal(candidates, e)
	}
	monitored = false
	duplicate = false
	if err := q.eligible(t.Context(), src); err == nil {
		t.Fatal("unmonitored series accepted")
	}
	candidates, _, e = s.Candidates(context.Background(), since, now, nil)
	if e != nil || len(candidates) != 0 {
		t.Fatal(candidates, e)
	}
}
func TestStateLeasePreventsDuplicateWorkers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, e := OpenStore(path)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if other, e := OpenStore(path); e == nil {
		other.Close()
		t.Fatal("second writer acquired live state")
	}
	s.Close()
	next, e := OpenStore(path)
	if e != nil {
		t.Fatal(e)
	}
	next.Close()
}
func TestSecretFilesAndConflict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credential")
	os.WriteFile(path, []byte("fixture-secret\n"), 0600)
	t.Setenv("TEST_CREDENTIAL", "")
	t.Setenv("TEST_CREDENTIAL_FILE", path)
	v, e := secret("TEST_CREDENTIAL")
	if e != nil || v != "fixture-secret" {
		t.Fatal("secret file not read")
	}
	t.Setenv("TEST_CREDENTIAL", "conflict")
	if _, e = secret("TEST_CREDENTIAL"); e == nil {
		t.Fatal("ambiguous credential accepted")
	}
	t.Setenv("TEST_CREDENTIAL", "")
	t.Setenv("TEST_CREDENTIAL_FILE", path+"-missing")
	if _, e = secret("TEST_CREDENTIAL"); e == nil || strings.Contains(e.Error(), path) {
		t.Fatal("missing credential did not fail safely")
	}
}
func TestMediaValidationRequiresFiniteDurationAndVideo(t *testing.T) {
	for _, scenario := range []struct {
		duration, kind string
		ok             bool
	}{{"12.5", "video", true}, {"0", "video", false}, {"NaN", "video", false}, {"+Inf", "video", false}, {"12.5", "audio", false}} {
		t.Run(scenario.duration+scenario.kind, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "ffprobe-fixture")
			script := fmt.Sprintf("#!/bin/sh\nprintf '%%s' '{\"streams\":[{\"codec_type\":\"%s\"}],\"format\":{\"duration\":\"%s\"}}'\n", scenario.kind, scenario.duration)
			if e := os.WriteFile(bin, []byte(script), 0700); e != nil {
				t.Fatal(e)
			}
			e := validateMedia(exec.CommandContext(context.Background(), bin), "fixture.mkv")
			if (e == nil) != scenario.ok {
				t.Fatal(e)
			}
		})
	}
}

func TestMediaProbeDoesNotInheritCredentials(t *testing.T) {
	for _, key := range []string{"TWOJLIMIT_USERNAME", "TWOJLIMIT_PASSWORD", "ADAPTER_API_KEY", "SONARR_API_KEY", "RADARR_API_KEY"} {
		t.Setenv(key, "fixture")
	}
	bin := filepath.Join(t.TempDir(), "ffprobe-fixture")
	script := `#!/bin/sh
test -z "$TWOJLIMIT_USERNAME$TWOJLIMIT_PASSWORD$ADAPTER_API_KEY$SONARR_API_KEY$RADARR_API_KEY" || exit 1
printf '%s' '{"streams":[{"codec_type":"video"}],"format":{"duration":"10"}}'
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := validateMedia(exec.CommandContext(context.Background(), bin), "fixture.mkv"); err != nil {
		t.Fatal(err)
	}
}
