package adapter

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRadarrReleaseGroupMatching(t *testing.T) {
	for _, tc := range []struct{ title, file, want string }{
		{"Sintel", "CLASSICALHD-Sintel.2010.mkv", "Sintel.2010-CLASSICALHD.mkv"},
		{"ClassicalHD Sintel", "classicalhd-sintel.2010.mkv", "classicalhd-sintel.2010.mkv"},
		{"Spider-Man", "Spider-Man.2010.mkv", "Spider-Man.2010.mkv"},
		{"Man", "Spider-Man.2010.mkv", ""},
		{"Sintel", "unknown-sintel.2010.mkv", ""},
		{"Sintel", "classicalhd-sintel.2011.mkv", ""},
		{"Sintel", "classicalhd-sintel.2.2010.mkv", ""},
		{"Sintel", "classicalhd-sintel.mkv", ""},
		{"Sintel", "classicalhd-.sintel.2010.mkv", ""},
		{"Sintel", "classicalhd--sintel.2010.mkv", ""},
	} {
		m := movie{Title: tc.title, Year: 2010}
		if got := m.releaseName(tc.file); got != tc.want {
			t.Errorf("%q against %q: got %q, want %q", tc.file, tc.title, got, tc.want)
		}
	}
}

func TestRadarrLateReleaseGroupCollision(t *testing.T) {
	a, p := standalone(t)
	a, set := withRadarr(t, a)
	set([]string{}...)
	p.rows = hostRows("classicalhd-Fixture.Movie.2026.mkv")[:1]
	rows, err := a.Search(t.Context(), url.Values{"q": {"Fixture Movie"}})
	if err != nil || len(rows) != 1 {
		t.Fatal(len(rows), err)
	}
	id, err := a.Queue.Add(t.Context(), rows[0].ID, false, "movies")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := a.Queue.Folder(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "Fixture.Movie.2026-classicalhd.mkv")
	if err := os.WriteFile(path, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	set(missingMovie)
	a.Queue.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Failed" || j.AttemptID != 0 || p.resolves.Load() != 0 {
		t.Fatal("late match should stop before billing", j.Status, j.AttemptID, p.resolves.Load())
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "existing" {
		t.Fatal("existing file changed", err)
	}
}

func TestRadarrReleaseGroupImport(t *testing.T) {
	const raw = "classicalhd-sintel.2010.en-720p.mkv"
	const want = "sintel.2010.en-720p-classicalhd"
	const sintel = `{"id":42,"tmdbId":123,"title":"Sintel","year":2010,"monitored":true,"movieFileId":0}`
	for _, mode := range []string{"managed", "generic", "late", "standalone"} {
		t.Run(mode, func(t *testing.T) {
			a, p := standalone(t)
			a = hostApp(a)
			p.rows = hostRows(raw)
			if mode != "standalone" {
				var set func(...string)
				a, set = withRadarr(t, a)
				set(sintel)
				if mode == "late" {
					set([]string{}...)
					a.Queue.provider = &movieProvider{fakeProvider: p, onCheck: func() { set(sintel) }}
				}
			}
			var src Source
			title := raw
			if mode == "managed" {
				src = movieSource(t, a)
				if cached := movieSource(t, a); cached.ID != src.ID {
					t.Fatal("cached release changed")
				}
				title = want + ".mkv"
			} else {
				rows, err := a.Search(t.Context(), url.Values{"t": {"search"}, "q": {"Sintel"}})
				if err != nil || len(rows) != 1 {
					t.Fatal(len(rows), err)
				}
				src = rows[0]
			}
			feed, err := a.Feed([]Source{src}, 0, 1, false, 0)
			if err != nil || !strings.Contains(string(feed), "<title>"+title+"</title>") {
				t.Fatal("missing release title", title, err)
			}
			id, err := a.Queue.Add(t.Context(), src.ID, false, "movies")
			if err != nil {
				t.Fatal(err)
			}
			a.Queue.Process(t.Context(), id)
			j := job(t, a, id)
			name, key := want, "movie:123"
			if mode == "standalone" {
				name, key = strings.TrimSuffix(raw, ".mkv"), src.FileKey()
			}
			if j.Status != "Completed" || j.Name != name || j.EpisodeKey != key {
				t.Fatal(j)
			}
			saved, err := a.Store.Source(j.SourceID)
			if err != nil || saved.Filename != raw || saved.FileKey() != src.FileKey() || len(saved.Mirrors) == 0 {
				t.Fatal("provider identity lost", err)
			}
			folder, err := a.Queue.Folder(id)
			if err != nil {
				t.Fatal(err)
			}
			files, err := os.ReadDir(folder)
			if err != nil || len(files) != 1 || files[0].Name() != name+".mkv" {
				t.Fatal(files, err)
			}
		})
	}
}
