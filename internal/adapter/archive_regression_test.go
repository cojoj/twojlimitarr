package adapter

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

func TestArchiveMemberIdentity(t *testing.T) {
	for _, tc := range []struct {
		member        string
		movie, accept bool
	}{
		{strings.Replace(testName, "E02", "E09", 1), false, false},
		{"Przykladowy.Serial.PL.S01.E09.mkv", false, false},
		{"Przykladowy.Serial.PL.S01 E09.mkv", false, false},
		{"Przykladowy.Serial.PL.S01E09/video.mkv", false, false},
		{"S01_E09/" + testName, false, false},
		{"S01.E02-E03.mkv", false, false},
		{"S01.E02.mkv", false, true},
		{"Season 1/S01 E02/video.mkv", false, true},
		{"S02E02.mkv", false, false},
		{"1x09.mkv", false, false},
		{"1x02.mkv", false, true},
		{"Other.Series.S01E02.mkv", false, false},
		{"S01E02E03.mkv", false, false},
		{"release/" + testName, false, true},
		{"video.mkv", false, true},
		{"Fixture Movie (2024).mkv", true, false},
		{"Different.Movie.2026.mp4", true, false},
		{"Original.2025.mkv", true, true},
		{"classicalhd-Fixture.Movie.2026.mkv", true, true},
		{"classicalhd-Original.2025.mkv", true, true},
		{"classicalhd-Fixture.Movie.2024.mkv", true, false},
		{"classicalhd-Other.Movie.2026.mkv", true, false},
		{"video.mkv", true, true},
	} {
		t.Run(tc.member, func(t *testing.T) {
			b := zipFixture(t, tc.member)
			a, p, _ := fixture(t)
			a.Config.ArchiveExtractionEnabled = true
			a.Queue.archives = true
			var id string
			if tc.movie {
				a, _ = withRadarr(t, a)
				outer := "Fixture.Movie.2026.zip"
				if strings.HasPrefix(tc.member, "classicalhd-") {
					outer = "classicalhd-" + outer
				}
				p.rows = archiveRows([]string{outer}, [][]byte{b})
				rows, err := a.Search(t.Context(), url.Values{"t": {"movie"}, "tmdbid": {"123"}})
				if err != nil || len(rows) != 1 {
					t.Fatal(rows, err)
				}
				id, err = a.Queue.Add(t.Context(), rows[0].ID, false, "")
				if err != nil {
					t.Fatal(err)
				}
			} else {
				p.rows = archiveRows([]string{strings.TrimSuffix(testName, ".mkv") + ".zip"}, [][]byte{b})
				id = addJob(t, a)
			}
			a.Queue.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return responseFor(b, 200, nil), nil })
			a.Queue.Process(t.Context(), id)
			j := job(t, a, id)
			if tc.accept {
				if strings.HasPrefix(tc.member, "classicalhd-") && j.Extracted != "Fixture.Movie.2026-classicalhd.mkv" {
					t.Fatal("wrong release name", j)
				}
				if j.Status != "Completed" || j.Extracted != j.Name+".mkv" {
					t.Fatal(j)
				}
			} else {
				dir, _ := a.Queue.Folder(id)
				files, err := os.ReadDir(dir)
				if err != nil || len(files) != 1 || files[0].Name() != ".archive" || j.Status != "Failed" || j.Extracted != "" {
					t.Fatal(j, files, err)
				}
			}
		})
	}
}

func TestArchiveTicketUpgrade(t *testing.T) {
	for _, state := range []string{"queued", "completed", "grouped first"} {
		t.Run(state, func(t *testing.T) {
			a, p := standalone(t)
			parts := [][]byte{{1, 2}, {3}}
			p.rows = archiveRows([]string{"Fixture.2026.zip.001", "Fixture.2026.zip.002"}, parts)
			params := url.Values{"q": {"Fixture"}}
			before, err := a.Search(t.Context(), params)
			if err != nil || len(before) != 2 {
				t.Fatal(before, err)
			}
			old := before[0]
			link := a.resultLink(old.ID)
			var id string
			if state != "grouped first" {
				id, err = a.Queue.Add(t.Context(), old.ID, false, "")
				if err != nil {
					t.Fatal(err)
				}
				if state == "completed" {
					a.Queue.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return responseFor(make([]byte, old.Size), 200, nil), nil })
					a.Queue.Process(t.Context(), id)
					if j := job(t, a, id); j.Status != "Completed" {
						t.Fatal(j)
					}
				}
			}
			charges := p.resolves.Load()
			reopenStore(t, a)
			cfg := a.Config
			cfg.ArchiveExtractionEnabled = true
			a = NewApp(cfg, a.Store, p, nil, a.Queue)
			if _, err = a.Sab(t.Context(), url.Values{"mode": {"addurl"}, "name": {link}}, nil); err == nil || publicError(err) != "archive settings changed; search again" {
				t.Error("stale volume ticket", err)
			}
			after, err := a.Search(t.Context(), params)
			if err != nil || len(after) != 1 || len(after[0].Parts) != 2 {
				t.Fatal(after, err)
			}
			grouped := after[0]
			full, err := a.Queue.Add(t.Context(), grouped.ID, false, "")
			if state == "grouped first" {
				if err != nil {
					t.Fatal(err)
				}
				if again, err := a.Queue.Add(t.Context(), grouped.ID, false, ""); err != nil || again != full {
					t.Fatal("duplicate set", again, err)
				}
				grouped.Parts[1].URL += "?changed"
				changed, err := a.Store.SaveSource(grouped)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := a.Queue.Add(t.Context(), changed.ID, false, ""); err == nil || publicError(err) != "archive volumes overlap another download" {
					t.Fatal("changed volume was not reported as a conflict", err)
				}
				a.Queue.archives = false
				if _, err = a.Queue.Add(t.Context(), old.ID, false, ""); err == nil {
					t.Error("volume reused a grouped job")
				}
			} else {
				if err == nil {
					t.Error("group reused a volume job", full)
				}
				if state == "queued" {
					a.Queue.Process(t.Context(), id)
					if j := job(t, a, id); j.Status != "Failed" {
						t.Fatal(j)
					}
				}
			}
			if p.resolves.Load() != charges {
				t.Fatal("unexpected charge")
			}
		})
	}
}

func TestArchiveDiscoverySwitch(t *testing.T) {
	a, p := standalone(t)
	a, _ = withRadarr(t, a)
	now := time.Now()
	d := NewDiscovery(a, time.Time{})
	p.rows = nil
	if err := d.Refresh(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	s := Source{Filename: "Fixture.Movie.2026.zip", Size: 100, URL: "https://files.example.test/archive", Category: 2000, MovieID: 42, TMDB: 123}
	old, err := a.Store.SaveSource(s)
	if err != nil {
		t.Fatal(err)
	}
	s.Parts = []SearchRow{{Filename: s.Filename, Size: s.Size, URL: s.URL, Host: s.Host}}
	group, err := a.Store.SaveSource(s)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.Store.Record(s.Key(), []Source{old, group}, now); err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{false, true} {
		a.Config.ArchiveExtractionEnabled = enabled
		rows, err := d.Releases()
		if err != nil || len(rows) != 1 || p.resolves.Load() != 0 {
			t.Fatal(rows, err)
		}
		if (len(rows[0].Parts) > 0) != enabled {
			t.Fatal("wrong archive mode", rows[0])
		}
	}
}

func TestArchiveRawLimits(t *testing.T) {
	names := []string{"Fixture.2026.mkv.001", "Fixture.2026.mkv.002"}
	t.Run("oversized", func(t *testing.T) {
		a, p := standalone(t)
		a.Queue.archives = true
		p.rows = archiveRows(names, [][]byte{{1}, {2}})
		p.rows[0].Size, p.rows[1].Size = 40*gib, 30*gib
		a.Config.ArchiveExtractionEnabled = true
		if results, err := a.Search(t.Context(), url.Values{"q": {"Fixture"}}); err != nil || len(results) != 0 {
			t.Fatal("advertised impossible join", results, err)
		}
		s, err := a.Store.SaveSource(searchSources(p.rows, true)[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err = a.Queue.Add(t.Context(), s.ID, false, ""); err == nil {
			t.Error("accepted impossible join")
		}
		id, err := a.Store.Add(s, false, "")
		if err != nil {
			t.Fatal(err)
		}
		a.Queue.Process(t.Context(), id)
		if job(t, a, id).Status != "Failed" || p.resolves.Load() != 0 {
			t.Fatal("spent on oversized join", p.resolves.Load())
		}
	})
	for _, extra := range []int{0, -1} {
		t.Run(map[int]string{0: "exact fit", -1: "short"}[extra], func(t *testing.T) {
			n := len(testData) * 2 / 3
			a, p, id := archiveFixture(t, names, [][]byte{testData[:n], testData[n:]})
			dir, _ := a.Queue.Folder(id)
			a.Queue.freeSpace = func() (uint64, error) {
				left := uint64(gib + 2*len(testData) + extra)
				files, err := os.ReadDir(filepath.Join(dir, ".archive"))
				if err != nil {
					return 0, err
				}
				for _, f := range files {
					info, err := f.Info()
					if err != nil {
						return 0, err
					}
					left -= uint64(info.Size())
				}
				return left, nil
			}
			a.Queue.Process(t.Context(), id)
			if extra == 0 {
				verifyArchive(t, a, id)
			} else if j := job(t, a, id); j.Error != "insufficient free download space" || p.resolves.Load() != 0 {
				t.Fatal(j, p.resolves.Load())
			}
		})
	}
}

func TestArchiveJoinReservesOutputDuringTransfer(t *testing.T) {
	n := len(testData) * 2 / 3
	a, p, id := archiveFixture(t, []string{"Fixture.2026.mkv.001", "Fixture.2026.mkv.002"}, [][]byte{testData[:n], testData[n:]})
	q := a.Queue
	q.workers = 2
	q.freeSpace = func() (uint64, error) { return uint64(gib + 2*len(testData)), nil }
	other := addProgressJob(t, a, SearchRow{Filename: "Other.mkv", URL: "https://other.example.test/other"}, int64(len(testData)), "movies", false)
	reader, writer := io.Pipe()
	q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		if p.resolves.Load() == 1 {
			return streamResponse(reader, n, 0), nil
		}
		return responseFor(testData[n:], 200, nil), nil
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer reader.Close()
		q.Process(t.Context(), id)
	}()
	defer func() { writer.Close(); <-done }()
	if _, err := writer.Write(nil); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), other)
	if j := job(t, a, other); j.Error != "insufficient free download space" || p.resolves.Load() != 1 {
		t.Fatal("second worker took reserved space", j)
	}
	if _, err := writer.Write(testData[:n]); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	<-done
	verifyArchive(t, a, id)
}

type archiveServerQuote struct {
	*concurrentProvider
	charge *int64
}

func (p *archiveServerQuote) Check(ctx context.Context, s Source) (FileQuote, error) {
	quote, err := p.concurrentProvider.Check(ctx, s)
	if quote.Server {
		quote.Charge = p.charge
	}
	return quote, err
}

func TestArchiveServerCostBeforeFirstCharge(t *testing.T) {
	b := zipFixture(t, "file.mkv")
	n := len(b) * 2 / 3
	cost := int64(len(b) + 1)
	for _, charge := range []*int64{nil, &cost} {
		a, p, id := archiveFixture(t, []string{"Fixture.2026.zip.001", "Fixture.2026.zip.002"}, [][]byte{b[:n], b[n:]})
		q := a.Queue
		q.limits.Daily = int64(len(b))
		q.serverDownloads = true
		q.provider = &archiveServerQuote{&concurrentProvider{fakeProvider: p, serverName: p.rows[1].Filename}, charge}
		q.Process(t.Context(), id)
		if j := job(t, a, id); j.Status != "Failed" || p.resolves.Load() != 0 {
			t.Errorf("job %v submissions %d", j, p.resolves.Load())
		}
	}
}

func TestArchiveRejectedPrefixRetry(t *testing.T) {
	for _, tc := range []struct {
		name string
		tail io.Reader
	}{
		{"overrun", strings.NewReader("extra")},
		{"interrupted", iotest.ErrReader(io.ErrUnexpectedEOF)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := zipFixture(t, "video.mkv")
			a, p, id := archiveFixture(t, []string{"Fixture.2026.zip"}, [][]byte{b})
			q := a.Queue
			q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
				r := responseFor(nil, 200, nil)
				r.ContentLength = -1
				r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(b), tc.tail))
				return r, nil
			})
			q.Process(t.Context(), id)
			if j := job(t, a, id); j.Status != "Failed" || j.Volume != 0 || j.VolumeVerified || (tc.name == "overrun" && j.Error != "download exceeded advertised size") {
				t.Fatal(j)
			}
			reopenStore(t, a)
			if err := q.Action(id, "retry", false); err != nil {
				t.Fatal(err)
			}
			q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return responseFor(b, 200, nil), nil })
			q.Process(t.Context(), id)
			verifyArchive(t, a, id)
			if p.resolves.Load() != 2 {
				t.Fatal("published rejected bytes without a fresh response")
			}
		})
	}
}

func TestArchiveTextMedia(t *testing.T) {
	parts := [][]byte{[]byte("error!"), []byte("oops")}
	a, p, id := archiveFixture(t, []string{"Fixture.2026.mkv.001", "Fixture.2026.mkv.002"}, parts)
	a.Queue.validate = nil
	a.Queue.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		return responseFor(parts[p.resolves.Load()-1], 200, map[string]string{"Content-Type": "text/plain"}), nil
	})
	a.Queue.Process(t.Context(), id)
	if j := job(t, a, id); j.Error != "download returned a page instead of media" || j.Extracted != "" || p.resolves.Load() != 1 {
		t.Fatal(j, p.resolves.Load())
	}
}

func TestArchiveMultiDiskZIP(t *testing.T) {
	rows := archiveRows([]string{"Fixture.2026.Z01", "Fixture.2026.zip", "Fixture.2026.zip.001", "Fixture.2026.zip.002"}, [][]byte{{1, 2}, {3}, {1, 2}, {3}})
	other := rows[1]
	other.URL = "https://other.example.test/standalone"
	for _, input := range [][]SearchRow{rows, {rows[1], rows[0], rows[2], rows[3]}} {
		input = append(input, other)
		if got := searchSources(input, false); len(got) != 5 {
			t.Fatal(got)
		}
		got := searchSources(input, true)
		if len(got) != 2 {
			t.Fatal(got)
		}
		for _, s := range got {
			if s.URL != other.URL && s.URL != rows[2].URL {
				t.Fatal(s)
			}
		}
	}
}

func TestAudioProbeDuringDownload(t *testing.T) {
	for _, format := range []string{"zip", "split", "direct"} {
		for _, stream := range []string{"audio", "video"} {
			t.Run(format+"/"+stream, func(t *testing.T) {
				var a *App
				var id string
				switch format {
				case "zip":
					a, _, id = archiveFixture(t, []string{"Fixture.Album.zip"}, [][]byte{zipFixture(t, "track.flac")})
				case "split":
					a, _, id = archiveFixture(t, []string{"Fixture.Album.flac.001", "Fixture.Album.flac.002"}, [][]byte{testData[:16000], testData[16000:]})
				case "direct":
					a, _ = standalone(t)
					id = addProgressJob(t, a, SearchRow{Filename: "Fixture.Album.flac", URL: "https://files.example.test/album"}, int64(len(testData)), "audio", false)
				}
				a.Queue.validate = func(ctx context.Context, path, filename string) error {
					if _, err := os.Stat(path); err != nil {
						t.Fatal(err)
					}
					info := fmt.Sprintf(`{"streams":[{"codec_type":%q}],"format":{"duration":"35"}}`, stream)
					return validateMedia(exec.CommandContext(ctx, "echo", info), filename)
				}
				a.Queue.Process(t.Context(), id)
				j := job(t, a, id)
				if stream == "audio" {
					dir, err := a.Queue.Folder(id)
					if err != nil {
						t.Fatal(err)
					}
					data, err := os.ReadFile(filepath.Join(dir, "Fixture.Album.flac"))
					if j.Status != "Completed" || err != nil || !bytes.Equal(data, testData) {
						t.Fatal(j, err)
					}
				} else if j.Error != "downloaded file failed media validation" || j.Extracted != "" {
					t.Fatal(j)
				}
			})
		}
	}
}

func TestArchiveETAAfterVerifiedPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, id := archiveFixture(t, []string{"Fixture.2026.mkv.001", "Fixture.2026.mkv.002"}, [][]byte{testData[:16384], testData[16384:]})
		q := a.Queue
		q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
			r := responseFor(testData[:16384], 200, nil)
			r.Header.Del("ETag")
			r.Body = pauseOnClose{r.Body, func() {
				if err := q.Action(id, "pause", false); err != nil {
					t.Fatal(err)
				}
			}}
			return r, nil
		})
		q.Process(t.Context(), id)
		if j := job(t, a, id); !j.VolumeVerified || j.Status != "Paused" {
			t.Fatal(j)
		}
		active := addProgressJob(t, a, SearchRow{Filename: "Song.flac", URL: "https://other.example.test/other"}, 16384, "audio", false)
		w := startQueueStream(t, a, active, false)
		defer w.Close()
		time.Sleep(time.Second)
		writeChunk(t, w, testData[:4096])
		if err := q.Action(id, "resume", false); err != nil {
			t.Fatal(err)
		}
		// 3 seconds on the active job, one poll, then 7 KiB at 4 KiB/s.
		readQueue(t, a, "").check(t, "4 K", "4.00", "0:00:06", "0:00:06", "0:00:03")
		writeChunk(t, w, testData[4096:16384])
		w.Close()
		synctest.Wait()
	})
}
