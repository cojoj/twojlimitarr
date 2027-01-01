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
		Logged  json.RawMessage `json:"logged"`
	}
	if !validAccountStatus(result) || json.Unmarshal(result["file"], &response) != nil ||
		truth(response.Error) || response.Message != "success" || len(response.Logged) > 0 && !loggedIn(response.Logged) {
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
	if !validAccountStatus(result) || json.Unmarshal(result["files"], &files) != nil || files == nil {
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

// Remember verified IDs by position in the stored source, never temporary links.
type mirrorLookup struct {
	CopyIDs    map[int]string `json:"Pending,omitempty"`
	SawReady   bool           `json:",omitempty"`
	Ambiguous  bool           `json:",omitempty"`
	PinnedHost bool           `json:",omitempty"`
}

func (q *Queue) thresholdMirrors(j Job) bool {
	return q.reviewAbove > 0 || j.ReviewKind == reviewThreshold || j.QuotedHost != 0
}

// A quote failure or budget wait can pin the host before any purchase.
// Check for free copies again without reopening paid host selection.
func (q *Queue) prepareMirrors(j *Job, src Source, firstAttempt bool) {
	if j.MirrorLookup != nil || len(j.ReviewCopies) != 0 || !q.hostFallback || !q.serverDownloads ||
		j.PendingCopyID != "" || len(src.Mirrors) == 0 || len(src.Parts) != 0 {
		return
	}
	if firstAttempt {
		j.MirrorLookup = &mirrorLookup{}
	} else if q.thresholdMirrors(*j) && !j.VolumeVerified && q.store.neverSubmitted(*j) {
		j.MirrorLookup = &mirrorLookup{PinnedHost: true}
	}
}

// withMirror swaps the selected host with the primary. Keep each pending
// copy bound to its original URL through the same swap.
func (lookup *mirrorLookup) pin(src Source, selected string) {
	lookup.PinnedHost = true
	if len(lookup.CopyIDs) == 0 || selected == src.URL {
		return
	}
	for i, m := range src.Mirrors {
		if selected != m.URL {
			continue
		}
		ids := lookup.CopyIDs
		ids[0], ids[i+1] = ids[i+1], ids[0]
		if ids[0] == "" {
			delete(ids, 0)
		}
		if ids[i+1] == "" {
			delete(ids, i+1)
		}
		return
	}
}

func (lookup *mirrorLookup) inspect(files []serverFile, src Source, index int) (string, error) {
	file, err := matchServerFile(files, src, "")
	if err != nil {
		lookup.Ambiguous = true
		return "", err
	}
	if known := lookup.CopyIDs[index]; known != "" && (file == nil || file.ID.String() != known) {
		return "", errServerMissing
	}
	if file == nil {
		return "", nil
	}
	id := file.ID.String()
	if _, err := matchServerFile(files, src, id); err != nil {
		lookup.Ambiguous = true
		return "", err
	}
	// A reassigned ID must not create a second binding on retry.
	for other, known := range lookup.CopyIDs {
		if other != index && known == id {
			return "", errServerMissing
		}
	}
	ready, err := file.ready()
	if err != nil {
		return "", err
	}
	if lookup.CopyIDs == nil {
		lookup.CopyIDs = make(map[int]string)
	}
	lookup.CopyIDs[index] = id
	if ready {
		lookup.SawReady = true
		return id, nil
	}
	return "", nil
}

// Bindings only accumulate. A known ID can never be replaced.
type mirrorEvidence struct {
	copies           int
	ready, ambiguous bool
}

func (lookup *mirrorLookup) evidence() mirrorEvidence {
	if lookup == nil {
		return mirrorEvidence{}
	}
	return mirrorEvidence{len(lookup.CopyIDs), lookup.SawReady, lookup.Ambiguous}
}

func (q *Queue) readyMirror(job Job, files []serverFile, src Source) (Source, string, error) {
	lookup := job.MirrorLookup
	before := lookup.evidence()
	winner, copyID, err := lookup.selectReady(files, src)
	if before != lookup.evidence() {
		// A pause during the listing must keep the evidence too.
		if err := q.store.Mutate(job.ID, func(j *Job) error {
			if j.SourceID != src.ID || j.MirrorLookup == nil {
				return errInterrupted
			}
			j.MirrorLookup = lookup
			return nil
		}); err != nil {
			return Source{}, "", err
		}
	}
	return winner, copyID, err
}

// Scan every host even after a winner or an error. A later row may invalidate
// an earlier choice, or identify a copy that a retry must remember.
func (lookup *mirrorLookup) selectReady(files []serverFile, src Source) (Source, string, error) {
	var winner Source
	var copyID string
	var problem, failed error
	for i := range len(src.Mirrors) + 1 {
		candidate := src
		if i > 0 {
			candidate = src.withMirror(i - 1)
		}
		id, err := lookup.inspect(files, candidate, i)
		switch {
		case err == errServerDownloadFailed:
			failed = err
		case err != nil:
			problem = err
		case id != "" && copyID == "":
			winner, copyID = candidate, id
		}
	}
	if problem != nil {
		return Source{}, "", problem
	}
	if copyID != "" {
		return winner, copyID, nil
	}
	if lookup.SawReady {
		return Source{}, "", fail("previously finished server copy is no longer ready; check TwojLimit before retrying")
	}
	if lookup.Ambiguous {
		return Source{}, "", fail("previous server copies were ambiguous; verify the account before starting a new grab")
	}
	return Source{}, "", failed
}

// Refresh after checking the alternatives, including before reporting
// exhaustion to Arr. A server copy may have appeared during those checks.
func (q *Queue) selectMirror(ctx context.Context, job Job, src *Source, selected Source, quote FileQuote, offline bool) (FileQuote, serverProvider, *ServerTransfer, error) {
	exhausted := false
	for {
		provider, files, err := q.listServerFiles(ctx)
		if err != nil {
			return FileQuote{}, nil, nil, err
		}
		ready, copyID, err := q.readyMirror(job, files, *src)
		if err != nil {
			return FileQuote{}, nil, nil, err
		}
		if copyID != "" {
			// A different mirror has no quote of its own.
			if offline || exhausted || ready.URL != selected.URL {
				quote = FileQuote{}
			}
			selected = ready
			quote.Server = true
		} else if exhausted {
			if len(job.MirrorLookup.CopyIDs) != 0 {
				return FileQuote{}, nil, nil, fail("hosts unavailable with a pending TwojLimit copy; retry when ready")
			}
			return FileQuote{}, nil, nil, errHostsUnavailable
		} else if offline {
			if job.MirrorLookup.PinnedHost || job.QuotedHost != 0 {
				return FileQuote{}, nil, nil, fail("TwojLimit could not check selected download")
			}
			selected, quote, err = q.checkMirrors(ctx, *src, job.ID)
			exhausted = err == errHostsUnavailable
			if err != nil && !exhausted {
				return FileQuote{}, nil, nil, err
			}
			offline = false
			continue
		}
		var server *ServerTransfer
		if quote.Server {
			server, err = serverTransferFor(files, selected, copyID)
			if err != nil {
				return FileQuote{}, nil, nil, err
			}
			copyID = server.ID
		} else {
			provider = nil
		}
		chosen, err := q.pinHost(ctx, job.ID, *src, selected, copyID, quote.Charge)
		if err != nil {
			return FileQuote{}, nil, nil, err
		}
		*src = chosen
		return quote, provider, server, nil
	}
}

func serverTransferFor(files []serverFile, src Source, pinned string) (*ServerTransfer, error) {
	file, err := matchServerFile(files, src, pinned)
	if err != nil {
		return nil, err
	}
	if file == nil {
		if pinned != "" {
			return nil, errServerMissing
		}
		return &ServerTransfer{}, nil
	}
	// Bind existing copies before yielding, even when every poller is busy.
	return &ServerTransfer{ID: file.ID.String()}, nil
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

var errServerDownloadFailed = fail("TwojLimit could not download the file to its server")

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
		return false, errServerDownloadFailed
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
		if _, err := q.recheck(ctx, id, src); err != nil {
			return "", fail(err.Error())
		}
		return file.URL, nil
	}
	return "", fail("TwojLimit server download timed out; retry to check again")
}
