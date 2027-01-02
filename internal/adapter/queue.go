package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	errDownloadCategory clientError = "unsupported download category"
	errFileLimit        clientError = "download exceeds file limit"
)

const queuePollInterval = time.Second

var errInterrupted = errors.New("job interrupted")

type Queue struct {
	Webhooks        *Webhooks
	imports         map[string]*importVerifier
	store           *Store
	provider        Provider
	hosts           downloadHosts
	catalog         Catalog
	tvTitles        *tvTranslations
	tvmaze          *tvMaze
	episodeTitles   *Sonarr
	correctNumbers  bool
	radarr          *Radarr
	directory       string
	enabled         bool
	serverDownloads bool
	hostFallback    bool
	failureRecovery bool
	archives        bool
	seasonPacks     bool
	packVariants    *Sonarr
	sonarrUpgrades  bool
	radarrUpgrades  bool
	maxFileBytes    int64
	dailyBytes      int64
	limits          TransferLimits
	reviewAbove     int64
	now             func() time.Time
	maxQueue        int64
	detailedLogs    bool
	root            *os.Root
	client          *http.Client
	validate        func(ctx context.Context, path, filename string) error
	freeSpace       func() (uint64, error)
	workers         int
	submitting      chan struct{}
	actionMu        sync.Mutex
	active          map[string]*activeDownload
	blocked         map[string]*serverBusy
	readySeq        uint64
	spaceMu         sync.RWMutex
	space           map[string]*int64
}

type activeDownload struct {
	deleting  *Source
	cancel    context.CancelFunc
	meter     transferMeter
	waiting   bool
	ready     chan struct{}
	readySeq  uint64
	localCopy string
}

func NewQueue(s *Store, p Provider, c Catalog, dir, ffprobe string, enabled bool) (*Queue, error) {
	dir, e := filepath.Abs(dir)
	if e != nil {
		return nil, e
	}
	if e = os.MkdirAll(dir, 0700); e != nil {
		return nil, e
	}
	root, e := os.OpenRoot(dir)
	if e != nil {
		return nil, e
	}
	q := &Queue{store: s, provider: p, catalog: c, directory: dir, enabled: enabled && p != nil, root: root, now: time.Now}
	if p != nil {
		q.hosts = append(downloadHosts(nil), p.AllowedHosts()...)
	}
	q.client = q.hosts.client()
	q.workers = 1
	q.active = make(map[string]*activeDownload)
	q.blocked = make(map[string]*serverBusy)
	q.space = make(map[string]*int64)
	q.submitting = make(chan struct{}, 1)
	if ffprobe != "" {
		q.validate = func(ctx context.Context, path, filename string) error {
			relative, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			file, err := root.Open(relative)
			if err != nil {
				return err
			}
			defer file.Close()
			info, err := file.Stat()
			if err != nil || !info.Mode().IsRegular() {
				return fail("invalid probe input")
			}
			ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/proc/self/exe", "--probe", ffprobe, "-v", "error", "-protocol_whitelist", "file", "-format_whitelist", "matroska,webm,mov,mp4,m4a,3gp,3g2,mj2,avi,mpegts,mpeg,asf,mp3,flac,wav,ogg,aac,aiff", "-show_entries", "stream=codec_type:format=duration", "-of", "json", "/proc/self/fd/3")
			cmd.ExtraFiles = []*os.File{file}
			return validateMedia(cmd, filename)
		}
	}
	q.freeSpace = func() (uint64, error) {
		var stat unix.Statfs_t
		e := unix.Statfs(dir, &stat)
		return stat.Bavail * uint64(stat.Bsize), e
	}
	return q, nil
}

func (q *Queue) Close() error {
	q.client.CloseIdleConnections()
	return q.root.Close()
}

// Media probing is optional; without it a download is accepted on the transfer checks alone.
func (q *Queue) validateFile(ctx context.Context, src Source, path string) error {
	if q.validate != nil && (videoFile(src.Filename) || audioFile(src.Filename)) {
		return q.validate(ctx, path, src.Filename)
	}
	return nil
}

func (q *Queue) removeFiles(id string) error {
	folder, err := q.Folder(id)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(q.directory, folder)
	if err != nil {
		return err
	}
	if err := q.root.RemoveAll(seasonStage(rel)); err != nil {
		return err
	}
	return q.root.RemoveAll(rel)
}

func (q *Queue) Folder(id string) (string, error) {
	j, err := q.store.Job(id)
	if err != nil {
		return "", err
	}
	if j.ID != id {
		return "", errInvalidJobID
	}
	return q.jobFolder(j)
}

// History already has the job snapshot. Avoid a second database read per slot.
func (q *Queue) jobFolder(j Job) (string, error) {
	if !jobIDPattern.MatchString(j.ID) {
		return "", errInvalidJobID
	}
	if !validDownloadCategory(j.DownloadCategory()) {
		return "", errDownloadCategory
	}
	return filepath.Join(q.directory, j.relativeFolder()), nil
}

func (j Job) relativeFolder() string {
	name := j.ID
	if j.ReviewKind == reviewVariant {
		// Sonarr can interpret leading digits in the random ID as an
		// absolute episode number. Map 0–9 to g–p, keeping a–f distinct.
		name = "pack-" + strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return 'g' + (r - '0')
			}
			return r
		}, strings.TrimPrefix(j.ID, "SABnzbd_nzo_"))
	}
	return filepath.Join(j.DownloadCategory(), name)
}

func (q *Queue) Add(ctx context.Context, id string, paused bool, category string) (string, error) {
	return q.add(ctx, id, paused, category, nil)
}
func (q *Queue) add(ctx context.Context, id string, paused bool, category string, ceiling *int64) (string, error) {
	if !q.enabled {
		return "", ErrDisabled
	}
	s, e := q.store.Source(id)
	if e != nil {
		return "", e
	}
	if err := s.checkArchive(q.archives); err != nil {
		return "", err
	}
	original := s
	index, e := q.matchLibrary(ctx, &s)
	if e != nil {
		return "", e
	}
	if !s.sameLibraryMatch(original) {
		// Persist a missing-only match separately from the original signed ticket.
		s, e = q.store.SaveSource(s)
		if e != nil {
			return "", e
		}
	}
	if !safeName(s.Filename) || !safeName(s.releaseName()) || s.Size <= 0 {
		return "", clientError("invalid download file")
	}
	if q.maxFileBytes > 0 && s.Size > q.maxFileBytes {
		return "", errFileLimit
	}
	if ceiling != nil {
		if *ceiling < 0 || !q.manualFile(s) {
			return "", errNoQuote
		}
		s.transferCosts = []int64{*ceiling}
	}
	// Resolve duplicate grabs before consulting TwojLimit. After quoting
	// outside the store lock, check the claims again before inserting.
	admit := func() (string, error) {
		q.actionMu.Lock()
		defer q.actionMu.Unlock()
		// Deletion is visible immediately. The cancelled worker may still
		// be saving a copy or price observed during its final lookup.
		for _, active := range q.active {
			if active.deleting != nil && active.deleting.sharesFile(s) {
				return "", errGrabConflict
			}
		}
		return q.store.add(s, paused, category, q.maxQueue, index, q.recoveryTime(), q.Webhooks)
	}
	jobID, err := admit()
	if err != errQuoteRequired {
		return jobID, err
	}
	s.transferCosts, err = q.reviewQuote(ctx, &s, Job{})
	if err != nil {
		return "", err
	}
	return admit()
}

func (q *Queue) runnable(j Job, now time.Time) bool {
	if j.Archived || j.TitleReview {
		return false
	}
	if j.Status != "Paused" || j.RetryAt <= 0 {
		return j.Status == "Queued"
	}
	if now.Unix() >= j.RetryAt {
		return true
	}
	// Recheck the quote under the current limits if its old cap was removed.
	switch j.Error {
	case dailyLimitMessage, seasonLimitMessage:
		return q.limits.Daily == 0
	case rolloverMessage:
		return q.limits.Daily == 0 && q.dailyBytes == 0
	}
	return false
}

func (q *Queue) Run(ctx context.Context) {
	if !q.enabled {
		return
	}
	for !q.restoreSpace() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(queuePollInterval):
		}
	}
	var workers sync.WaitGroup
	n := q.workers
	if q.serverDownloads {
		n += q.workers
	}
	for range n {
		workers.Go(func() { q.worker(ctx) })
	}
	workers.Wait()
}

func (q *Queue) worker(ctx context.Context) {
	for ctx.Err() == nil {
		if q.hasLocalSlot() {
			q.processNext(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(queuePollInterval):
		}
	}
}

func (q *Queue) processNext(ctx context.Context) {
	jobs, err := q.store.queueJobs()
	if err != nil {
		return
	}
	if q.serverDownloads {
		q.prioritizeServerJobs(jobs)
	}
	for _, j := range jobs {
		if q.runnable(j, q.now()) && q.Process(ctx, j.ID) {
			return
		}
	}
}

// Workers may see the same queue snapshot. Only the worker that claims
// the job stops scanning, and a cancelled attempt owns its slot until exit.
func (q *Queue) Process(parent context.Context, id string) bool {
	if !q.enabled || parent.Err() != nil {
		return false
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	q.actionMu.Lock()
	if q.blocked[id] != nil || q.active[id] != nil || q.localSlotsLocked() == 0 {
		q.actionMu.Unlock()
		return false
	}
	var firstAttempt bool
	var claimed Job
	var src Source
	var sourceErr error
	e := q.store.Mutate(id, func(j *Job) error {
		if !q.runnable(*j, q.now()) {
			return errInterrupted
		}
		src, sourceErr = q.store.Source(j.SourceID)
		// Check ordinary grabs at claim time, including re-grabs queued
		// before the upgrade populated the purchase history.
		if sourceErr == nil && j.ReviewKind == "" {
			sourceErr = priorPurchases(q.store.db, j, src)
		}
		firstAttempt = j.Started.IsZero() && j.AttemptID == 0 && j.Downloaded == 0 && j.Validator == "" && j.Server == nil
		// Record unfinished selection before the worker can be interrupted.
		// Jobs already started by older versions keep their chosen host.
		q.prepareMirrors(j, src, firstAttempt)
		j.Status = "Downloading"
		j.RecoveryPending = false
		j.RetryAt = 0
		if j.Server == nil {
			j.AttemptID = 0
		}
		j.Started = time.Now()
		j.Error = ""
		claimed = *j
		return nil
	})
	if e != nil {
		q.actionMu.Unlock()
		return false
	}
	active := &activeDownload{cancel: cancel}
	q.active[id] = active
	q.actionMu.Unlock()
	e = sourceErr
	if e == nil {
		e = q.process(ctx, claimed, src, firstAttempt, &active.meter)
	}
	if e == errThreshold && claimed.Volume == 0 {
		// Preflight can create folders before a purchase. Leave any files intact.
		folder := claimed.relativeFolder()
		if src.SeasonPack {
			q.removeEmptyDir(seasonStage(folder))
		} else {
			if len(src.Parts) > 0 {
				q.removeEmptyDir(filepath.Join(folder, ".archive"))
			}
			q.removeEmptyDir(folder)
		}
	}
	q.finishDownload(ctx, id, firstAttempt, e)
	return true
}

func (q *Queue) removeEmptyDir(path string) {
	if info, err := q.root.Lstat(path); err == nil && info.IsDir() {
		_ = q.root.Remove(path)
	}
}

// Commit the outcome before another worker can claim the job. A concurrent
// pause or deletion takes precedence over the worker's result.
func (q *Queue) finishDownload(ctx context.Context, id string, firstAttempt bool, result error) {
	q.actionMu.Lock()
	defer q.actionMu.Unlock()
	delete(q.active, id)
	q.wakeReadyLocked()
	var busy *serverBusy
	keepSpace := false
	var failure, outcome string
	var held Job
	saveErr := q.store.Mutate(id, func(j *Job) error {
		// Keep conflicts discovered during pause or deletion. A deleted
		// job only contributes evidence to a later grab.
		conflict := j.holdCopyConflict(result)
		if j.Archived {
			return nil
		}
		if result == errThreshold && j.needsApproval() {
			held = *j
			return nil
		}
		if conflict && j.Status != "Downloading" {
			j.Status, j.TitleReview, j.Error = "Paused", true, safeDownloadError(result)
			held = *j
			return nil
		}
		if j.Status != "Downloading" {
			return nil
		}
		if ctx.Err() != nil && !conflict {
			return q.store.recoverDownload(j, q.Webhooks != nil)
		}
		if errors.As(result, &busy) {
			j.Status = "Queued"
			// A capacity wait continues this attempt, including its selected host.
			keepSpace = j.Volume > 0 || j.Server != nil
			return nil
		}
		var pause *budgetPause
		if errors.As(result, &pause) {
			j.Status, j.Error, j.RetryAt = "Paused", pause.Error(), pause.until
			outcome = "paused: " + j.Error
			return nil
		}
		j.Finished = time.Now()
		if result != nil {
			j.interruptedPurchase()
			j.Status = "Failed"
			j.Error = safeDownloadError(result)
			failure = j.Error
			outcome = "failed and stays paused until retried: " + j.Error
			if result == errReleaseUnavailable && firstAttempt && q.store.neverSubmitted(*j) {
				// Release the unique title claim in the same write as the failure.
				j.Archived = true
				j.UnavailableUntil = q.now().Add(time.Hour).Unix()
				outcome = "reported failed to Arr: " + j.Error
			}
		} else {
			j.Status = "Completed"
			j.Downloaded = j.Size
			if len(q.imports) != 0 {
				if src, err := q.store.Source(j.SourceID); err == nil {
					j.Import = q.importTarget(*j, src)
				}
			}
			outcome = "completed in " + j.Finished.Sub(j.Started).Round(time.Second).String()
		}
		return nil
	})
	if !keepSpace || saveErr != nil {
		q.releaseSpace(id)
	}
	if busy != nil && saveErr == nil {
		q.blocked[id] = busy
	}
	if saveErr != nil {
		log.Printf("job %s could not persist download state", id)
	} else if held.ID != "" {
		q.Webhooks.reviewRequired(held)
	} else if outcome != "" {
		q.reportOutcome(id, outcome, failure)
	}
	j, err := q.store.Job(id)
	if err == nil && j.Status == "Deleted" && j.DeleteData {
		_ = q.removeFiles(id)
	}
}

func (q *Queue) reportOutcome(id, outcome, failure string) {
	log.Printf("job %s %s", id, outcome)
	if failure != "" && q.Webhooks != nil {
		if j, err := q.store.Job(id); err == nil {
			q.Webhooks.reviewRequired(j)
		}
		q.Webhooks.notify(webhookEvent{Event: "download.failed", Message: failure, JobID: id})
	}
}

func safeDownloadError(e error) string {
	if errors.Is(e, errTransport) {
		return "download transport failed after three attempts"
	}
	var v *downloadError
	if errors.As(e, &v) {
		return v.message
	}
	return "download failed"
}

type downloadError struct{ message string }

func (e *downloadError) Error() string { return e.message }
func fail(s string) error              { return &downloadError{s} }

func (q *Queue) process(ctx context.Context, j Job, s Source, firstAttempt bool, meter *transferMeter) error {
	id := j.ID
	var e error
	if !j.approvedFor(s) {
		return fail("approval missing or inconsistent; review the job before retrying")
	}
	if err := s.checkArchive(q.archives); err != nil {
		return fail(err.Error())
	}
	s.reviewEpisodes = j.ReviewEpisodes
	if err := q.eligible(ctx, s); err != nil {
		return fail(err.Error())
	}
	if !safeName(s.Filename) || !safeName(s.releaseName()) {
		return fail("invalid media filename")
	}
	if !validDownloadCategory(j.DownloadCategory()) {
		return fail("unsupported download category")
	}
	folder := j.relativeFolder()
	create := folder
	if s.SeasonPack {
		create = j.DownloadCategory()
	}
	if e = q.root.MkdirAll(create, 0700); e != nil {
		return e
	}
	if len(s.Parts) > 0 {
		return q.processParts(ctx, j, s, folder, meter)
	}
	target := filepath.Join(folder, s.releaseName())
	// Keep the partial path stable if Radarr identifies a generic grab later.
	part := filepath.Join(folder, s.Filename+".part")
	if info, e := q.root.Lstat(target); e == nil {
		if !info.Mode().IsRegular() || info.Size() != s.Size {
			return fail("existing target is not the expected media file")
		}
		if !j.VolumeVerified {
			return fail("existing file has no verification record; check the download before retrying")
		}
		return q.checkCompletedFile(ctx, j, s, target)
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	info, partErr := q.root.Lstat(part)
	if partErr == nil && !info.Mode().IsRegular() {
		return fail("partial download is not a regular file")
	}
	if partErr == nil && info.Size() == s.Size && j.VolumeVerified {
		if err := q.checkCompletedFile(ctx, j, s, part); err != nil {
			return err
		}
		return q.root.Rename(part, target)
	}
	if j.VolumeVerified {
		return fail("missing or incomplete verified download")
	}
	if q.maxFileBytes > 0 && s.Size > q.maxFileBytes {
		return fail("download exceeds file limit")
	}
	if j.MirrorLookup != nil && partErr == nil {
		if !firstAttempt || j.ReviewKind != "" {
			return fail("unexpected partial file during mirror selection")
		}
		// Existing partial data belongs to the original host only.
		if err := q.changePartial(ctx, id, func(current *Job) error {
			current.MirrorLookup = nil
			return nil
		}); err != nil {
			return err
		}
	}
	if e = q.download(ctx, j, &s, part, firstAttempt && errors.Is(partErr, os.ErrNotExist), meter); e != nil {
		if e == errHostsUnavailable && firstAttempt && q.canReportFailure(ctx, j, s) && q.root.Remove(folder) == nil {
			return errReleaseUnavailable
		}
		return e
	}
	if err := q.checkCompletedFile(ctx, j, s, part); err != nil {
		return err
	}
	return q.root.Rename(part, filepath.Join(folder, s.releaseName()))
}

func (q *Queue) checkCompletedFile(ctx context.Context, j Job, s Source, path string) error {
	if err := q.validateFile(ctx, s, filepath.Join(q.directory, path)); err != nil {
		return err
	}
	if j.ReviewKind != "" {
		if _, err := q.recheck(ctx, j.ID, &s); err != nil {
			return fail(err.Error())
		}
	}
	return ctx.Err()
}

func (q *Queue) Action(id, action string, deleteData bool) error {
	return q.action(id, action, deleteData, "")
}

func (q *Queue) action(id, action string, deleteData bool, revision string) error {
	if !q.enabled {
		return ErrDisabled
	}
	q.actionMu.Lock()
	defer q.actionMu.Unlock()
	var interrupted Job
	var deleting Source
	e := q.store.Mutate(id, func(j *Job) error {
		if j.Archived && !(j.reportedFailure() && action == "delete") {
			if action == "approve" || action == "reject" {
				return errReview
			}
			return clientError("job is archived")
		}
		switch action {
		case "reject":
			if !j.currentReview(revision) || !j.canReject(q.store.neverSubmitted(*j)) || q.active[id] != nil {
				return errReview
			}
			j.ReviewRevision++
			j.Status, j.Archived, j.DeleteData = "Deleted", true, false
		case "delete":
			// A client cleanup must not discard a pending review or its files.
			if (j.needsApproval() || revision != "") && !j.currentReview(revision) {
				return errReview
			}
			if q.active[id] != nil {
				src, err := q.store.Source(j.SourceID)
				if err != nil {
					return err
				}
				deleting = src
			}
			deleteData = deleteData && !j.reportedFailure()
			j.Status = "Deleted"
			j.Archived = true
			j.DeleteData = deleteData
		case "pause":
			if j.needsApproval() && j.Status == "Paused" {
				return nil
			}
			if j.Status != "Queued" && j.Status != "Downloading" && j.Status != "Paused" {
				return clientError("job cannot be paused")
			}
			// Publish the last write with the pause, before the reader shuts down.
			if active := q.active[id]; active != nil {
				if current, offset, _ := active.meter.snapshot(); current == id {
					j.Downloaded = offset
				}
			}
			j.Status = "Paused"
			j.RetryAt = 0
			j.Error = ""
			// A direct link is not persisted. Resuming an unfinished paid
			// file would submit a new request, unlike polling a server job.
			j.interruptedPurchase()
			if j.TitleReview {
				j.Error = "Direct transfer interrupted. Check TwojLimit for charges before approving another attempt."
				interrupted = *j
			}
		case "approve", "resume", "retry":
			if action == "approve" {
				src, err := q.store.Source(j.SourceID)
				if err != nil || !j.currentReview(revision) || !j.validReview(src) || !j.quoted(src) || q.active[id] != nil || !j.canQuote(q.limits) || j.RetryReason == "price_changed" {
					return errReview
				}
				if q.mirrorSettings(*j) != nil || q.reviewLimit(*j, src) != nil {
					return errReview
				}
				j.ReviewRevision++
				if j.Server == nil && j.AttemptID != 0 {
					// Pausing before the worker starts must not spend this approval.
					j.PriorAttemptID, j.AttemptID = j.AttemptID, 0
				}
			} else if j.needsApproval() || (j.Status != "Paused" && j.Status != "Failed") {
				return clientError("job cannot be resumed")
			}
			j.TitleReview = false
			j.RetryReason = ""
			j.PreviousCosts = nil
			j.Status = "Queued"
			j.RetryAt = 0
			j.Error = ""
		default:
			return clientError("unsupported job action")
		}
		return nil
	})
	if e != nil {
		return e
	}
	q.Webhooks.reviewRequired(interrupted)
	log.Printf("job %s: %s", id, action)
	delete(q.blocked, id)
	if active := q.active[id]; active != nil {
		if action == "delete" {
			active.deleting = &deleting
		}
		if action == "delete" || action == "pause" {
			active.cancel()
		}
	} else if action == "delete" || action == "pause" {
		q.releaseSpace(id)
		if action == "delete" && deleteData {
			return q.removeFiles(id)
		}
	}
	return nil
}

type boundedBuffer struct{ buf bytes.Buffer }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > 1024*1024 {
		return 0, errors.New("media probe output too large")
	}
	return b.buf.Write(p)
}
func validateMedia(cmd *exec.Cmd, filename string) error {
	var out boundedBuffer
	cmd.Env = []string{}
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	if cmd.Run() != nil {
		return fail("downloaded file failed media validation")
	}
	var info struct {
		Streams []struct {
			Type string `json:"codec_type"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if json.Unmarshal(out.buf.Bytes(), &info) != nil {
		return fail("downloaded file failed media validation")
	}
	duration, e := strconv.ParseFloat(info.Format.Duration, 64)
	found := false
	want := "video"
	if audioFile(filename) {
		want = "audio"
	}
	for _, s := range info.Streams {
		if s.Type == want {
			found = true
		}
	}
	if e != nil || duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) || !found {
		return fail("downloaded file failed media validation")
	}
	return nil
}
