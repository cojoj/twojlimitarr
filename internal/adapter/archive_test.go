package adapter

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "--extract" {
		if DecodeArchive(os.Args[2], os.Args[3]) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func zipFixture(t *testing.T, names ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, name := range names {
		h := &zip.FileHeader{Name: name, Method: zip.Deflate}
		if name == "link" {
			h.SetMode(os.ModeSymlink | 0777)
		}
		f, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write(testData); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func archiveRows(names []string, parts [][]byte) []SearchRow {
	var rows []SearchRow
	for i, name := range names {
		rows = append(rows, SearchRow{Filename: name, Size: int64(len(parts[i])), URL: "https://files.example.test/" + name, Host: "files"})
	}
	return rows
}

func TestArchiveGrouping(t *testing.T) {
	for _, names := range [][]string{{"X.part01.rar", "X.part02.rar"}, {"X.7z.001", "X.7z.002"}, {"X.rar", "X.r00"}, {"X.zip.001", "X.zip.002"}} {
		rows := archiveRows(names, [][]byte{{1, 2}, {3}})
		first, second := rows[0], rows[1]
		if got := searchSources(rows, false); len(got) != 2 || len(got[0].Parts) != 0 {
			t.Fatal("disabled", got)
		}
		got := searchSources([]SearchRow{second, first, first}, true)
		if len(got) != 1 || got[0].Size != 3 || len(got[0].Parts) != 2 || got[0].Parts[0] != first {
			t.Fatal(names, got)
		}
	}
	rows := archiveRows([]string{"X.part1.rar", "X.part2.rar", "X.part3.rar"}, [][]byte{{1, 2}, {2, 3}, {4}})
	conflict := rows[0]
	conflict.URL += "?new"
	other := rows[2]
	other.URL = "https://other.example.test/part3"
	for _, bad := range [][]SearchRow{rows[:1], rows[:2], rows[1:], {rows[0], rows[2]}, {rows[0], rows[1], other}, append(rows, conflict)} {
		if got := searchSources(bad, true); len(got) != 0 {
			t.Errorf("incomplete or ambiguous set %v accepted", bad)
		}
	}
}

func archiveFixture(t *testing.T, names []string, parts [][]byte) (*App, *fakeProvider, string) {
	t.Helper()
	a, p := standalone(t)
	a.Config.ArchiveExtractionEnabled = true
	a.Queue.archives = true
	p.rows = archiveRows(names, parts)
	a.Queue.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		i := int(p.resolves.Load()) - 1
		if i < 0 || i >= len(parts) {
			return nil, fmt.Errorf("extra submission")
		}
		return responseFor(parts[i], 200, nil), nil
	})
	results, err := a.Search(t.Context(), url.Values{"q": {"Fixture"}})
	if err != nil || len(results) != 1 || len(results[0].Parts) != len(parts) {
		t.Fatalf("search: %v %v", results, err)
	}
	id, err := a.Queue.Add(t.Context(), results[0].ID, false, "")
	if err != nil {
		t.Fatal(err)
	}
	return a, p, id
}

func verifyArchive(t *testing.T, a *App, id string) {
	t.Helper()
	j := job(t, a, id)
	if j.Status != "Completed" || j.Downloaded != j.Size || j.Server != nil || j.AttemptID != 0 || j.Validator != "" {
		t.Fatalf("job: %+v", j)
	}
	dir, _ := a.Queue.Folder(id)
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 || files[0].Name() != "Fixture.2026.mkv" {
		t.Fatalf("unexpected import folder %v %v", files, err)
	}
	content, err := os.ReadFile(filepath.Join(dir, files[0].Name()))
	if err != nil || !bytes.Equal(content, testData) {
		t.Fatal("wrong media", err)
	}
}

func TestArchiveBudgetRestart(t *testing.T) {
	b := zipFixture(t, "release/video.mkv", "readme.txt")
	n := len(b) * 2 / 3
	a, p, id := archiveFixture(t, []string{"Fixture.2026.zip.001", "Fixture.2026.zip.002"}, [][]byte{b[:n], b[n:]})
	q := a.Queue
	q.limits.Daily = int64(n)
	q.Process(t.Context(), id)
	j := job(t, a, id)
	if j.Status != "Paused" || j.Volume != 1 || j.Downloaded != int64(n) || j.queuedBytes() != int64(len(b)-n) || p.resolves.Load() != 1 {
		t.Fatalf("budget: %+v", j)
	}
	reopenStore(t, a)
	q.limits.Daily = int64(len(b))
	if err := q.Action(id, "resume", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	verifyArchive(t, a, id)
	if p.resolves.Load() != 2 {
		t.Fatal("repeated charge")
	}
}

func TestArchiveUnsafeAndAmbiguous(t *testing.T) {
	for _, name := range []string{"../bad.txt", "/absolute.txt", "link", "second.mp4", "dir\\file.txt"} {
		t.Run(name, func(t *testing.T) {
			a, p, id := archiveFixture(t, []string{"Fixture.2026.zip"}, [][]byte{zipFixture(t, "file.mkv", name)})
			for i := 0; i < 2; i++ {
				if i > 0 {
					if err := a.Queue.Action(id, "retry", false); err != nil {
						t.Fatal(err)
					}
				}
				a.Queue.Process(t.Context(), id)
				j := job(t, a, id)
				if j.Status != "Failed" || p.resolves.Load() != 1 || !strings.Contains(j.Error, "archive") {
					t.Fatal(j, p.resolves.Load())
				}
				folder, _ := a.Queue.Folder(id)
				entries, err := os.ReadDir(folder)
				if err != nil || len(entries) != 1 || entries[0].Name() != ".archive" {
					t.Fatal("published partial output", entries, err)
				}
			}
		})
	}
}

func TestArchiveLimits(t *testing.T) {
	b := zipFixture(t, "release.mkv")
	a, p, id := archiveFixture(t, []string{"Fixture.2026.zip"}, [][]byte{b})
	q := a.Queue
	q.maxFileBytes = int64(len(b) - 1)
	q.Process(t.Context(), id)
	if job(t, a, id).Status != "Failed" || p.resolves.Load() != 0 {
		t.Fatal("ignored archive limit")
	}
	q.maxFileBytes = int64(len(b))
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	if job(t, a, id).Status != "Failed" || p.resolves.Load() != 1 {
		t.Fatal("ignored output limit")
	}
	q.maxFileBytes = 0
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	verifyArchive(t, a, id)
	if p.resolves.Load() != 1 {
		t.Fatal("archive downloaded again")
	}
}

// Store one file across two RAR4 volumes without needing an external archiver.
func rarFixture(data []byte, first bool) []byte {
	le := binary.LittleEndian
	block := func(kind byte, flags uint16, payload []byte) []byte {
		b := le.AppendUint16([]byte{kind}, flags)
		b = le.AppendUint16(b, uint16(len(payload)+7))
		b = append(b, payload...)
		return append(le.AppendUint16(nil, uint16(crc32.ChecksumIEEE(b))), b...)
	}
	out := append([]byte("Rar!\x1a\x07\x00"), block(0x73, 0x11, make([]byte, 6))...)
	header := le.AppendUint32(nil, uint32(len(data)))
	header = le.AppendUint32(header, uint32(len(testData)))
	header = append(header, 2)
	flags, end, crc := uint16(0x8001), uint16(0), crc32.ChecksumIEEE(testData)
	if first {
		flags, end, crc = 0x8002, 1, crc32.ChecksumIEEE(data)
	}
	header = le.AppendUint32(header, crc)
	header = le.AppendUint32(header, 0)
	header = append(header, 20, 0x30, 5, 0, 0x20, 0, 0, 0)
	header = append(header, "a.mkv"...)
	out = append(out, block(0x74, flags, header)...)
	out = append(out, data...)
	return append(out, block(0x7b, end, nil)...)
}

func TestArchiveRAR(t *testing.T) {
	n := len(testData) * 2 / 3
	a, _, id := archiveFixture(t, []string{"Fixture.2026.part01.rar", "Fixture.2026.part02.rar"}, [][]byte{rarFixture(testData[:n], true), rarFixture(testData[n:], false)})
	a.Queue.Process(t.Context(), id)
	verifyArchive(t, a, id)
}

// A stored 7z stream with an uncompressed header.
func sevenFixture(withCRC bool) []byte {
	le := binary.LittleEndian
	size := le.AppendUint64([]byte{0xff}, uint64(len(testData)))
	header := append([]byte{1, 4, 6, 0, 1, 9}, size...)
	header = append(header, 0, 7, 11, 1, 0, 1, 1, 0, 12)
	header = append(header, size...)
	if withCRC {
		header = append(header, 10, 1)
		header = le.AppendUint32(header, crc32.ChecksumIEEE(testData))
	}
	header = append(header, 0, 8, 0, 0, 5, 1, 17, 13, 0, 'a', 0, '.', 0, 'm', 0, 'k', 0, 'v', 0, 0, 0, 0, 0)
	start := le.AppendUint64(nil, uint64(len(testData)))
	start = le.AppendUint64(start, uint64(len(header)))
	start = le.AppendUint32(start, crc32.ChecksumIEEE(header))
	b := le.AppendUint32([]byte{0x37, 0x7a, 0xbc, 0xaf, 0x27, 0x1c, 0, 4}, crc32.ChecksumIEEE(start))
	b = append(b, start...)
	b = append(b, testData...)
	return append(b, header...)
}

func TestArchive7z(t *testing.T) {
	b := sevenFixture(true)
	n := len(b) * 2 / 3
	a, _, id := archiveFixture(t, []string{"Fixture.2026.7z.001", "Fixture.2026.7z.002"}, [][]byte{b[:n], b[n:]})
	a.Queue.Process(t.Context(), id)
	verifyArchive(t, a, id)
	b[34] ^= 1
	a, _, id = archiveFixture(t, []string{"Fixture.2026.7z"}, [][]byte{b})
	a.Queue.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Failed" || strings.Contains(j.Error, "nonzero CRC32") {
		t.Fatal("corrupt 7z", j)
	}

	a, p, id := archiveFixture(t, []string{"Fixture.2026.7z"}, [][]byte{sevenFixture(false)})
	a.Queue.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Failed" || !strings.Contains(j.Error, "nonzero CRC32") || j.Extracted != "" || p.resolves.Load() != 1 {
		t.Fatal("missing checksum", j)
	}
}

func TestArchiveLibraryChecks(t *testing.T) {
	b := zipFixture(t, "episode.mkv")
	a, p, c := fixture(t)
	a.Config.ArchiveExtractionEnabled = true
	a.Queue.archives = true
	p.rows = archiveRows([]string{strings.TrimSuffix(testName, ".mkv") + ".zip"}, [][]byte{b})
	id := addJob(t, a)
	c.exists.Store(true)
	a.Queue.Process(t.Context(), id)
	if job(t, a, id).Status != "Failed" || p.resolves.Load() != 0 {
		t.Fatal("spent on owned episode")
	}

	a, p = standalone(t)
	a.Config.ArchiveExtractionEnabled = true
	a, set := withRadarr(t, a)
	p.rows = archiveRows([]string{"Fixture.Movie.2026.part01.rar", "Fixture.Movie.2026.part02.rar"}, [][]byte{b, b[:3]})
	found, err := a.Search(t.Context(), url.Values{"t": {"movie"}, "tmdbid": {"123"}})
	if err != nil || len(found) != 1 || found[0].MovieID != 42 || found[0].Size != int64(len(b)+3) {
		t.Fatal(found, err)
	}
	id, err = a.Queue.Add(t.Context(), found[0].ID, false, "")
	if err != nil {
		t.Fatal(err)
	}
	set()
	a.Queue.Process(t.Context(), id)
	if job(t, a, id).Status != "Failed" || p.resolves.Load() != 0 {
		t.Fatal("spent after Radarr changed")
	}
}

func TestArchiveReuseServerVolumes(t *testing.T) {
	b := zipFixture(t, "file.mkv")
	n := len(b) * 2 / 3
	parts := [][]byte{b[:n], b[n:]}
	a, p, id := archiveFixture(t, []string{"Fixture.2026.zip.001", "Fixture.2026.zip.002"}, parts)
	q := a.Queue
	q.serverDownloads = true
	q.dailyBytes = int64(len(b))
	q.limits.Daily = 1
	provider := NewTwojLimit("fixture-user", "fixture-password")
	q.provider = provider
	var rows []string
	for i, r := range p.rows {
		rows = append(rows, fmt.Sprintf(`{"id":"%d","url":%q,"filename_full":%q,"filesize_bytes":"%d","status":"finish","download_url":"https://direct.twojlimit.pl/%d"}`, i+1, r.URL, r.Filename, r.Size, i))
	}
	provider.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.Path {
		case "/api/rest/login":
			body = `{"logged":true,"authtoken":"fixture"}`
		case "/api/rest/files/check":
			for _, r := range p.rows {
				if req.FormValue("url") == r.URL {
					body = fmt.Sprintf(`{"file":{"filename_full":%q,"hash":"fixture","filesize_bytes":%d,"sdownload":"1","chargeuser":10000}}`, r.Filename, r.Size)
				}
			}
		case "/api/rest/files/get":
			body = serverList(rows...)
		default:
			t.Fatal("unexpected charge", req.URL.Path)
		}
		return responseFor([]byte(body), 200, nil), nil
	})
	gets := 0
	q.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != fmt.Sprintf("/%d", gets) {
			t.Fatal("wrong server volume")
		}
		gets++
		return responseFor(parts[gets-1], 200, nil), nil
	})
	q.Process(t.Context(), id)
	verifyArchive(t, a, id)
	var used int
	if err := a.Store.db.QueryRow("SELECT SUM(used) FROM budget").Scan(&used); err != nil || used != len(b) || gets != 2 {
		t.Fatal(err, used, gets)
	}
}

func TestArchiveJoinMedia(t *testing.T) {
	n := len(testData) * 2 / 3
	a, p, id := archiveFixture(t, []string{"Fixture.2026.mkv.001", "Fixture.2026.mkv.002"}, [][]byte{testData[:n], testData[n:]})
	q := a.Queue
	q.archives = false
	q.Process(t.Context(), id)
	if job(t, a, id).Status != "Failed" || p.resolves.Load() != 0 {
		t.Fatal("disabled archive job spent transfer")
	}
	q.archives = true
	if err := q.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	verifyArchive(t, a, id)
	if p.resolves.Load() != 2 {
		t.Fatal("unexpected charge count")
	}
}

func TestArchiveExtractionNeedsFreeSpace(t *testing.T) {
	b := zipFixture(t, "release.mkv")
	a, p, id := archiveFixture(t, []string{"Fixture.2026.zip"}, [][]byte{b})
	a.Queue.freeSpace = func() (uint64, error) { return gib + uint64(len(b)), nil }
	a.Queue.Process(t.Context(), id)
	j := job(t, a, id)
	if j.Status != "Failed" || j.Error != "insufficient free download space" || p.resolves.Load() != 1 {
		t.Fatal(j, p.resolves.Load())
	}
	a.Queue.freeSpace = func() (uint64, error) { return gib + uint64(len(testData)), nil }
	if err := a.Queue.Action(id, "retry", false); err != nil {
		t.Fatal(err)
	}
	a.Queue.Process(t.Context(), id)
	verifyArchive(t, a, id)
	if p.resolves.Load() != 1 {
		t.Fatal("downloaded archive again")
	}
}

type pauseOnClose struct {
	io.ReadCloser
	pause func()
}

func (r pauseOnClose) Close() error {
	r.pause()
	return r.ReadCloser.Close()
}

func TestArchiveRecoveryAfterLastWrite(t *testing.T) {
	b := zipFixture(t, "release.mkv")
	a, p, id := archiveFixture(t, []string{"Fixture.2026.zip"}, [][]byte{b})
	q := a.Queue
	q.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		r := responseFor(b, 200, nil)
		r.Body = pauseOnClose{r.Body, func() {
			if err := q.Action(id, "pause", false); err != nil {
				t.Fatal(err)
			}
		}}
		return r, nil
	})
	q.Process(t.Context(), id)
	if j := job(t, a, id); j.Status != "Paused" || !j.VolumeVerified || j.Volume != 0 {
		t.Fatal(j)
	}
	reopenStore(t, a)
	if err := q.Action(id, "resume", false); err != nil {
		t.Fatal(err)
	}
	q.Process(t.Context(), id)
	verifyArchive(t, a, id)
	if p.resolves.Load() != 1 || job(t, a, id).VolumeVerified {
		t.Fatal("verified volume was not reused and cleared")
	}
}

func TestArchiveChecksLaterVolumeBeforeSpending(t *testing.T) {
	b := zipFixture(t, "release.mkv")
	n := len(b) * 2 / 3
	a, p, id := archiveFixture(t, []string{"Fixture.2026.zip.001", "Fixture.2026.zip.002"}, [][]byte{b[:n], b[n:]})
	a.Queue.provider = &concurrentProvider{fakeProvider: p, serverName: p.rows[1].Filename}
	a.Queue.Process(t.Context(), id)
	if job(t, a, id).Status != "Failed" || p.resolves.Load() != 0 {
		t.Fatal("spent before checking server-only volume")
	}
}
