package adapter

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Keep malformed input, decoder panics and expensive decompression out of
// the queue process. A successful child exit is required before publication.
func (q *Queue) extract(ctx context.Context, id string, s Source, paths []string, temp string) (string, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	binary, err := os.Executable()
	if err != nil {
		return "", 0, err
	}
	cmd := exec.CommandContext(ctx, binary, "--extract", strings.ToLower(filepath.Ext(s.Filename)), fmt.Sprint(len(paths)))
	cmd.Env = []string{"GOMEMLIMIT=384MiB", "GOMAXPROCS=1"}
	for i, p := range paths {
		f, err := q.root.Open(p)
		if err != nil {
			return "", 0, err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() != s.Parts[i].Size {
			return "", 0, fail("invalid archive volume")
		}
		cmd.ExtraFiles = append(cmd.ExtraFiles, f)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", 0, err
	}
	if err = cmd.Start(); err != nil {
		return "", 0, err
	}
	reader := bufio.NewReaderSize(stdout, maxMemberName+32)
	ext, size, err := q.writeExtracted(ctx, id, s, reader, temp)
	if err != nil {
		cancel()
	}
	exit := cmd.Wait()
	if err != nil {
		return "", 0, err
	}
	if exit != nil {
		return "", 0, fail("archive extraction failed; check parts, encryption and media count")
	}
	return ext, size, nil
}

func (q *Queue) writeExtracted(ctx context.Context, id string, s Source, r *bufio.Reader, temp string) (string, int64, error) {
	header, err := r.ReadSlice('\n')
	if err != nil {
		return "", 0, fail("could not read archive or find a single media file")
	}
	line := strings.TrimSuffix(string(header), "\n")
	if line == missing7zCRC {
		return "", 0, fail(missing7zCRC)
	}
	count, name, ok := strings.Cut(line, " ")
	size, err := strconv.ParseInt(count, 10, 64)
	ext := strings.ToLower(filepath.Ext(name))
	if err != nil || !ok || !validMemberName(name) ||
		(!videoFile(ext) && !audioFile(ext)) || size <= 0 || size > maxExtractedBytes || q.maxFileBytes > 0 && size > q.maxFileBytes {
		return "", 0, fail("invalid extracted file or file limit exceeded")
	}
	// Member paths are bounded metadata only. Never open them on disk.
	if !q.matchesMember(ctx, s, name) {
		return "", 0, fail("archive media does not match the requested release")
	}
	q.spaceMu.Lock()
	remaining := size
	q.space[id] = &remaining
	err = q.checkSpaceLocked()
	q.spaceMu.Unlock()
	if err != nil {
		return "", 0, err
	}
	f, err := q.root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	buf := make([]byte, 256<<10)
	for {
		n, readErr := r.Read(buf)
		if int64(n) > remaining {
			return "", 0, fail("archive exceeded advertised size")
		}
		if n > 0 {
			q.spaceMu.RLock()
			written, err := f.Write(buf[:n])
			remaining -= int64(written)
			q.spaceMu.RUnlock()
			if err != nil || written != n {
				return "", 0, fail("could not write extracted media")
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", 0, fail("could not read extracted media")
		}
	}
	if remaining != 0 || f.Sync() != nil {
		return "", 0, fail("incomplete extracted media")
	}
	return ext, size, nil
}

var episodeX = regexp.MustCompile(`(?i)\b[0-9]{1,2}(?:x[0-9]{1,3})+(?:v[0-9]+)?\b`)
var episodeToken = regexp.MustCompile(`(?i)\bS[0-9]+E[0-9]+`)
var separatedEpisode = regexp.MustCompile(`(?i)\bS([0-9]+)[ .-]+E([0-9]+)`)

func normalizeEpisodeTokens(name string) string {
	name = strings.ReplaceAll(name, "_", ".")
	name = separatedEpisode.ReplaceAllString(name, "S${1}E${2}")
	return episodeX.ReplaceAllStringFunc(name, func(token string) string {
		return "S" + strings.ReplaceAll(strings.ToUpper(token), "X", "E")
	})
}

// A neutral basename carries no identity. Check explicit episode numbers
// in enclosing directories too, even if the file itself is just video.mkv.
func (q *Queue) matchesMember(ctx context.Context, s Source, name string) bool {
	if s.joinedSize() > 0 {
		return true
	}
	outer := normalizeEpisodeTokens(s.mediaName())
	expected := episodePattern.FindStringSubmatch(outer)
	member := normalizeEpisodeTokens(name)
	for component := range strings.SplitSeq(member, "/") {
		if !episodeToken.MatchString(component) {
			continue
		}
		inner := episodePattern.FindStringSubmatch(component + ".")
		if inner == nil || expected == nil || multiEpisode.MatchString(component) || len(episodeToken.FindAllString(component, 2)) != 1 {
			return false
		}
		for _, i := range []int{2, 3} {
			if strings.TrimLeft(inner[i], "0") != strings.TrimLeft(expected[i], "0") {
				return false
			}
		}
	}
	name = filepath.Base(member)
	if inner := episodePattern.FindStringSubmatch(name); inner != nil {
		if normalize(inner[1]) == "" || normalize(inner[1]) == normalize(expected[1]) {
			return true
		}
		s.Filename, s.Parts = name, nil
		return s.SeriesID != 0 && q.eligible(ctx, s) == nil
	}
	if s.CategoryID()/1000 != 2 || !yearPattern.MatchString(name) {
		return true
	}
	if s.MovieID != 0 {
		return q.radarr.eligible(ctx, s, name) == nil
	}
	for _, loc := range yearPattern.FindAllStringIndex(outer, -1) {
		year, _ := strconv.Atoi(outer[loc[0]:loc[1]])
		m := movie{Title: outer[:loc[0]], Year: year}
		if m.matchesTitleYear(name) {
			return true
		}
	}
	return false
}
