package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"time"
)

var errServerRequired = errors.New("TwojLimit requires a server download for this file")
var errServerMissing = fail("server file not found; check TwojLimit before starting another download")

// The submission response has no ID. Save intent before sending, then bind
// to the first unique match. Never persist the signed download URL.
type ServerTransfer struct {
	ID        string
	Submitted time.Time
}

func (s ServerTransfer) missingTooLong(now time.Time) bool {
	return !s.Submitted.IsZero() && now.Sub(s.Submitted) >= time.Minute
}

type serverFile struct {
	ID       json.Number     `json:"id"`
	Original string          `json:"url"`
	Name     string          `json:"filename_full"`
	Size     json.Number     `json:"filesize_bytes"`
	Status   json.RawMessage `json:"status"`
	URL      string          `json:"download_url"`
}

type serverProvider interface {
	startServer(context.Context, string, func() error) error
	serverFiles(context.Context) ([]serverFile, error)
}

func (p *TwojLimit) startServer(ctx context.Context, hash string, reserve func() error) error {
	result, err := p.callWithReservation(ctx, "files/download", url.Values{"mode": {"server"}, "hash": {hash}}, reserve)
	if err != nil {
		return err
	}
	var response struct {
		Message string          `json:"message"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(result["file"], &response) != nil || truth(response.Error) || response.Message != "success" {
		return errors.New("TwojLimit did not confirm the server download")
	}
	return nil
}

func (p *TwojLimit) serverFiles(ctx context.Context) ([]serverFile, error) {
	result, err := p.call(ctx, "files/get", url.Values{})
	if err != nil {
		return nil, err
	}
	var files []serverFile
	if json.Unmarshal(result["files"], &files) != nil || files == nil {
		return nil, errors.New("invalid TwojLimit server file list")
	}
	return files, nil
}

// TwojLimit can quote the full cost even for a finished server copy.
func (q *Queue) listServerFiles(ctx context.Context) (serverProvider, []serverFile, error) {
	p, ok := q.provider.(serverProvider)
	if !ok {
		return nil, nil, fail("server downloads unavailable")
	}
	files, err := p.serverFiles(ctx)
	if err != nil {
		return nil, nil, fail("could not check files on TwojLimit server")
	}
	return p, files, nil
}

func (q *Queue) prepareServer(ctx context.Context, src Source, pinned string) (serverProvider, *ServerTransfer, error) {
	p, files, err := q.listServerFiles(ctx)
	if err != nil {
		return nil, nil, err
	}
	file, err := matchServerFile(files, src, pinned)
	if err != nil {
		return nil, nil, err
	}
	if file == nil {
		if pinned != "" {
			return nil, nil, errServerMissing
		}
		return p, &ServerTransfer{}, nil
	}
	// Bind existing copies before yielding, even when every poller is busy.
	return p, &ServerTransfer{ID: file.ID.String()}, nil
}

func matchServerFile(files []serverFile, src Source, id string) (*serverFile, error) {
	var match *serverFile
	for i := range files {
		f := &files[i]
		if id == "" && (f.Name == "" || f.Name == src.Filename) && !validSourceURL(f.Original) {
			return nil, fail("incomplete TwojLimit server file list; cannot rule out an existing copy")
		}
		if (id != "" && f.ID.String() != id) || (id == "" && f.Original != src.URL) {
			continue
		}
		size, e := f.Size.Int64()
		n, err := f.ID.Int64()
		if match != nil || err != nil || n <= 0 || f.Original != src.URL || f.Name != src.Filename || e != nil || size != src.Size {
			return nil, fail("ambiguous or mismatched file on TwojLimit server")
		}
		match = f
	}
	return match, nil
}

func (f serverFile) ready() (bool, error) {
	var status string
	if json.Unmarshal(f.Status, &status) != nil {
		status = string(f.Status)
	}
	switch status {
	case "finish":
		if f.URL == "" {
			return false, fail("TwojLimit did not return a finished file link")
		}
		if ValidateDownloadURL(f.URL) != nil {
			return false, fail("unsafe download URL")
		}
		return true, nil
	case "error_download":
		return false, fail("TwojLimit could not download the file to its server")
	case "pending", "initialization", "error_retry":
		return false, nil
	}
	percent, err := strconv.Atoi(status)
	if err != nil || percent < 0 || percent > 100 {
		return false, fail("unknown TwojLimit server status")
	}
	return false, nil
}

func (q *Queue) waitForServer(ctx context.Context, id string, src *Source, server *ServerTransfer) (string, error) {
	p, ok := q.provider.(serverProvider)
	if !ok || !q.serverDownloads {
		return "", fail("server download requires SERVER_DOWNLOADS_ENABLED")
	}
	volume, err := q.currentVolume(id, *src)
	if err != nil {
		return "", err
	}
	failures := 0
	deadline := q.now().Add(2 * time.Hour)
	delay := false
	for !delay || q.now().Before(deadline) {
		if delay {
			if err := q.parkServer(id, volume, *server); err != nil {
				return "", err
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(10 * time.Second):
			}
		}
		delay = true
		if err := ctx.Err(); err != nil {
			return "", err
		}
		files, err := p.serverFiles(ctx)
		if err != nil {
			failures++
			if failures >= 3 {
				return "", fail("cannot read TwojLimit server status; retry to check again")
			}
			continue
		}
		failures = 0
		q.noticeFinished(files)
		file, err := matchServerFile(files, volume, server.ID)
		if err != nil {
			return "", err
		}
		if file == nil {
			if server.missingTooLong(q.now()) {
				return "", errServerMissing
			}
			continue
		}
		if server.ID == "" {
			server.ID = file.ID.String()
			if err := q.store.Mutate(id, func(j *Job) error { j.Server = server; return nil }); err != nil {
				return "", err
			}
		}
		ready, err := file.ready()
		if err != nil {
			return "", err
		}
		if !ready {
			continue
		}
		refresh, err := q.takeLocalSlot(ctx, id, server.ID)
		if err != nil {
			return "", err
		}
		if refresh {
			// A successful final poll still gets one immediate link refresh.
			delay = false
			continue
		}
		if err := q.recheck(ctx, id, src); err != nil {
			return "", fail(err.Error())
		}
		return file.URL, nil
	}
	return "", fail("TwojLimit server download timed out; retry to check again")
}
