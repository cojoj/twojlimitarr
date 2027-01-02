package adapter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"fetchbay/internal/upstream"
)

var errTransport = errors.New("download transport failed")
var rangePattern = regexp.MustCompile(`^bytes ([0-9]+)-([0-9]+)/([0-9]+)$`)

// transportReason names a transport failure for the log with fixed text only.
// Raw client errors can quote the signed download URL or a redirect target.
func transportReason(e error) string {
	for _, known := range []error{errUnsafeURL, errDownloadAddress, errDownloadDNS, errNonPublic, errDownloadConnect, errRedirects} {
		if errors.Is(e, known) {
			return known.Error()
		}
	}
	var network net.Error
	switch {
	case errors.Is(e, context.Canceled):
		return "canceled"
	case errors.Is(e, context.DeadlineExceeded) || (errors.As(e, &network) && network.Timeout()):
		return "timed out or stalled"
	case errors.Is(e, syscall.ECONNRESET):
		return "connection reset"
	case errors.Is(e, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(e, io.EOF) || errors.Is(e, io.ErrUnexpectedEOF):
		return "connection closed early"
	}
	return "transport error"
}

func (q *Queue) download(ctx context.Context, j Job, s *Source, part string, fresh bool, meter *transferMeter) error {
	id := j.ID
	file := s.volume(j.Volume)
	if _, e := q.preflight(ctx, j, *s, part); e != nil {
		return e
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if q.detailedLogs {
		log.Printf("job %s downloading: %s", id, upstream.Printable(file.Filename, 240))
	} else {
		log.Printf("job %s downloading", id)
	}
	var raw string
	var e error
	if j.Server != nil {
		raw, e = q.waitForServer(ctx, id, s, j.Server)
	} else {
		raw, e = q.resolve(ctx, id, s, fresh)
	}
	if e != nil {
		return e
	}
	if e = q.hosts.validate(raw); e != nil {
		return fail("unsafe download URL")
	}
	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e = q.transfer(ctx, id, *s, raw, part, meter)
		if !errors.Is(e, errTransport) {
			return e
		}
		if attempt < 2 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(1<<attempt) * time.Second):
			}
		}
	}
	return e
}

// Serialize each destructive change with pause and delete. The worker keeps
// exclusive ownership of the job until Process returns, even on quick resume.
func (q *Queue) changePartial(ctx context.Context, id string, change func(*Job) error) error {
	return q.store.Mutate(id, func(j *Job) error {
		if ctx.Err() != nil || j.Status != "Downloading" || j.Archived {
			return errInterrupted
		}
		return change(j)
	})
}

func (q *Queue) preflight(ctx context.Context, j Job, source Source, part string) (int64, error) {
	s := source.volume(j.Volume)
	var offset int64
	if info, e := q.root.Lstat(part); e == nil {
		if !info.Mode().IsRegular() {
			return 0, fail("partial download is not a regular file")
		}
		offset = info.Size()
	} else if !errors.Is(e, os.ErrNotExist) {
		return 0, fail("cannot inspect partial download")
	}
	if offset > s.Size || s.Size <= 0 {
		return 0, fail("partial file exceeds advertised size")
	}
	// A full partial here never reached a verified EOF. Reclaim unusable
	// bytes and reserve the restart together so another worker can't take them.
	discard := offset > 0 && (j.Validator == "" || offset == s.Size)
	q.spaceMu.Lock()
	defer q.spaceMu.Unlock()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if discard {
		err := q.changePartial(ctx, j.ID, func(current *Job) error {
			if err := q.root.Remove(part); err != nil {
				return fail("cannot discard non-resumable partial download")
			}
			current.Downloaded = j.VolumeOffset
			current.VolumeVerified = false
			return nil
		})
		if err != nil {
			return 0, err
		}
		offset = 0
	}
	remaining := j.Size - j.VolumeOffset - offset + source.joinedSize()
	q.space[j.ID] = &remaining
	err := q.checkSpaceLocked()
	if err != nil {
		delete(q.space, j.ID)
	}
	return offset, err
}

func (q *Queue) checkSpace() error {
	q.spaceMu.Lock()
	defer q.spaceMu.Unlock()
	return q.checkSpaceLocked()
}

func (q *Queue) checkSpaceLocked() error {
	free, err := q.freeSpace()
	if err != nil {
		return fail("could not check free download space")
	}
	for _, reserved := range q.space {
		free -= min(free, uint64(*reserved))
	}
	if free < gib {
		return fail("insufficient free download space")
	}
	return nil
}

func (q *Queue) transfer(ctx context.Context, id string, source Source, raw, part string, meter *transferMeter) error {
	j, e := q.store.Job(id)
	if e != nil {
		return e
	}
	offset, e := q.preflight(ctx, j, source, part)
	if e != nil {
		return e
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if e != nil {
		return fail("invalid download request")
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "Fetchbay/"+Version)
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		req.Header.Set("If-Range", j.Validator)
	}
	resp, e := q.client.Do(req)
	if e != nil {
		log.Printf("job %s: transfer attempt failed: %s", id, transportReason(e))
		return errTransport
	}
	defer resp.Body.Close()
	offset, validator, e := downloadResponse(resp, j, source, offset)
	if e != nil {
		return e
	}
	return q.writeDownload(ctx, j, source, part, validator, offset, resp.Body, meter)
}

// Only open the partial file after validating the response. A server that
// ignores Range restarts from zero, even when the previous validator matches.
func downloadResponse(resp *http.Response, j Job, source Source, offset int64) (int64, string, error) {
	size := source.volume(j.Volume).Size
	if resp.StatusCode == http.StatusOK {
		offset = 0
	} else if resp.StatusCode == http.StatusPartialContent && offset > 0 {
		m := rangePattern.FindStringSubmatch(resp.Header.Get("Content-Range"))
		if len(m) != 4 {
			return 0, "", fail("invalid resumed download range")
		}
		start, _ := strconv.ParseInt(m[1], 10, 64)
		end, _ := strconv.ParseInt(m[2], 10, 64)
		total, _ := strconv.ParseInt(m[3], 10, 64)
		if start != offset || end != size-1 || total != size {
			return 0, "", fail("invalid resumed download range")
		}
	} else {
		log.Printf("job %s: download server answered HTTP %d", j.ID, resp.StatusCode)
		return 0, "", fail("unexpected download response")
	}
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		return 0, "", fail("unexpected encoded download")
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	media := source.SeasonPack || videoFile(source.Filename) || audioFile(source.Filename)
	if strings.Contains(ct, "html") || (media && strings.Contains(ct, "text/")) ||
		(strings.Contains(ct, "json") && !strings.HasSuffix(strings.ToLower(source.Filename), ".json")) {
		return 0, "", fail("download returned a page instead of media")
	}
	if resp.ContentLength >= 0 && resp.ContentLength != size-offset {
		return 0, "", fail("download size differs from search result")
	}
	validator := resp.Header.Get("ETag")
	if validator == "" || strings.HasPrefix(validator, "W/") {
		validator = resp.Header.Get("Last-Modified")
	}
	if offset > 0 && validator != j.Validator {
		return 0, "", fail("file changed during resumed download")
	}
	return offset, validator, nil
}

func (q *Queue) writeDownload(ctx context.Context, j Job, source Source, part, validator string, offset int64, body io.Reader, meter *transferMeter) error {
	id := j.ID
	s := source.volume(j.Volume)
	flags := os.O_CREATE | os.O_WRONLY
	if offset > 0 {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	// If Range was ignored, truncation releases the old partial's bytes.
	// Reserve them again before another worker can claim the freed space.
	q.spaceMu.Lock()
	var f *os.File
	e := q.changePartial(ctx, id, func(current *Job) error {
		var err error
		f, err = q.root.OpenFile(part, flags, 0600)
		current.VolumeVerified = false
		current.Validator, current.Downloaded = validator, j.VolumeOffset+offset
		return err
	})
	remaining := j.Size - j.VolumeOffset - offset + source.joinedSize()
	if f != nil {
		q.space[id] = &remaining
		defer f.Close()
	}
	q.spaceMu.Unlock()
	if e != nil {
		return e
	}
	meter.start(id, j.VolumeOffset+offset)
	saved := offset
	saveProgress := func(j *Job) error {
		j.Downloaded = j.VolumeOffset + offset
		return nil
	}
	defer func() {
		// Keep the last partial second visible after a pause or transport retry.
		if offset != saved {
			_ = q.store.Mutate(id, saveProgress)
		}
		meter.stop()
	}()
	buffer := make([]byte, 256*1024)
	last := time.Now()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, readErr := body.Read(buffer)
		if n > 0 {
			if int64(n) > s.Size-offset {
				if err := f.Truncate(0); err != nil {
					return err
				}
				offset = 0
				return fail("download exceeded advertised size")
			}
			// Each writer owns its counter. A disk sample must observe the
			// write and the corresponding reduction together.
			q.spaceMu.RLock()
			written, e := f.Write(buffer[:n])
			remaining -= int64(written)
			q.spaceMu.RUnlock()
			if e != nil || written != n {
				return fail("could not write download")
			}
			offset += int64(n)
			meter.record(j.VolumeOffset + offset)
			if time.Since(last) >= time.Second {
				if e = q.store.Mutate(id, saveProgress); e != nil {
					return e
				}
				saved = offset
				last = time.Now()
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			log.Printf("job %s: transfer interrupted at %d of %d bytes: %s", id, offset, s.Size, transportReason(readErr))
			return errTransport
		}
	}
	if e = f.Sync(); e != nil {
		return e
	}
	if offset != s.Size {
		return errTransport
	}
	// A full-length .part can still have a broken final chunk. Record clean
	// EOF and sync before a pause or restart can promote the file.
	if e = q.changePartial(ctx, id, func(j *Job) error {
		j.Downloaded = j.VolumeOffset + offset
		j.VolumeVerified = true
		return nil
	}); e != nil {
		return e
	}
	saved = offset
	return nil
}
