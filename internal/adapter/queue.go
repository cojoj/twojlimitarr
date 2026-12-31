package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const queuePollInterval = time.Second

var errInterrupted = errors.New("job interrupted")
var errTransport = errors.New("download transport failed")
var errSonarrCheck = errors.New("Sonarr eligibility check failed")
var errEpisodeUnavailable = errors.New("episode is unmonitored or already exists in Sonarr")
var rangePattern = regexp.MustCompile(`^bytes ([0-9]+)-([0-9]+)/([0-9]+)$`)

type Queue struct {
	Webhooks        *Webhooks
	store           *Store
	provider        Provider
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
	q := &Queue{store: s, provider: p, catalog: c, directory: dir, enabled: enabled, root: root, client: downloadClient(), now: time.Now}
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
func (q *Queue) Close() error { q.client.CloseIdleConnections(); return q.root.Close() }

func (q *Queue) unmatchedMovie(src Source) bool {
	if q.radarr == nil || src.MovieID != 0 || src.SeriesID != 0 {
		return false
	}
	if src.CategoryID() == 2000 {
		return true
	}
	// Keep checking ambiguous generic revisions even after classifying them as TV.
	name := normalizeEpisodeTokens(src.mediaName())
	return videoFile(name) && episodeRevision.MatchString(name) && yearPattern.MatchString(name)
}

// A year and an episode revision can make the same release look like a movie
// and an episode. An empty Radarr match must still pass Sonarr validation.
func (q *Queue) matchLibrary(ctx context.Context, src *Source) (tvIndex, error) {
	if !q.unmatchedMovie(*src) {
		return q.checkLibrary(ctx, src)
	}
	movie, err := q.radarr.identify(ctx, *src)
	if err != nil {
		return nil, err
	}
	if movie.MovieID == 0 {
		return q.checkLibrary(ctx, src)
	}
	if src.genericEpisode() {
		return nil, errSonarrCheck
	}
	*src = movie
	return q.checkLibrary(ctx, src)
}

// Claim a late library match before spending, including after a restart.
func (q *Queue) recheck(ctx context.Context, id string, src *Source) (tvIndex, error) {
	matched := *src
	index, err := q.matchLibrary(ctx, &matched)
	if err != nil {
		return nil, err
	}
	if matched.Variant != nil {
		j, err := q.store.Job(id)
		if err != nil || j.ReviewRevision < 2 || j.SourceID != matched.ID || j.Volume < 0 || j.Volume > len(matched.Parts) {
			return nil, errSeasonUnavailable
		}
		// At publication Sonarr imports each original name independently.
		if j.Volume == len(matched.Parts) {
			if !q.verifyMembers(ctx, matched, 0) {
				return nil, errSeasonUnavailable
			}
		} else if !q.verifyMember(ctx, matched, j.Volume) {
			return nil, errSeasonUnavailable
		}
	}
	if index != nil {
		if err := q.store.recheckTVClaim(id, matched, index); err != nil {
			return nil, err
		}
	}
	if !matched.sameLibraryMatch(*src) {
		if err := q.claimLibraryMatch(id, src, matched); err != nil {
			return nil, err
		}
	}
	return index, nil
}

func (q *Queue) claimLibraryMatch(id string, src *Source, matched Source) error {
	if matched.releaseName() != src.releaseName() {
		j, err := q.store.Job(id)
		if err != nil || !validDownloadCategory(j.DownloadCategory()) || !safeName(matched.releaseName()) {
			return errRadarrCheck
		}
		target := filepath.Join(j.DownloadCategory(), id, matched.releaseName())
		if _, err := q.root.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			return errors.New("cannot safely use the matched movie filename")
		}
	}
	matched, err := q.store.SaveSource(matched)
	if err != nil {
		return errors.New("could not save library match")
	}
	err = q.store.Mutate(id, func(j *Job) error {
		if j.Status != "Downloading" || j.Archived || j.SourceID != src.ID {
			return errInterrupted
		}
		j.SourceID, j.EpisodeKey = matched.ID, matched.claimKey()
		j.Name = matched.jobName()
		return nil
	})
	if err != nil {
		return errors.New("could not claim library item; check for another queued release")
	}
	*src = matched
	return nil
}

func (q *Queue) eligible(ctx context.Context, src Source) error {
	return q.checkEligibility(ctx, &src)
}

func (q *Queue) checkEligibility(ctx context.Context, src *Source) error {
	if err := q.store.checkMazeClaim(*src); err != nil {
		return err
	}
	_, err := q.checkLibrary(ctx, src)
	return err
}

// Return the same title snapshot used for eligibility so the store can
// check episode and pack overlaps under its lock without making network calls.
func (q *Queue) checkLibrary(ctx context.Context, src *Source) (tvIndex, error) {
	if src.isUpgrade() {
		if !q.limits.requiresQuote() || len(src.Parts) != 0 || !videoFile(src.Filename) ||
			!(src.MovieID > 0 && q.radarrUpgrades || src.SeriesID > 0 && q.sonarrUpgrades) {
			return nil, errUpgrade
		}
	}
	if src.MovieID != 0 {
		// Old movie tickets may predate recognition of episode revisions.
		if hasEpisodeMarker(src.mediaName()) {
			return nil, errRadarrCheck
		}
		return nil, q.radarr.eligible(ctx, *src, "")
	}
	var season int
	var title, base string
	if src.SeriesID == 0 {
		if !src.genericEpisode() {
			return nil, nil
		}
		season, title, base = src.episodeNames()
		if q.episodeTitles == nil || !src.singleVideo() {
			base = ""
		}
		// Recheck aliases when another job may already own this episode.
		// Disabling new packs does not release existing jobs' claims.
		active, err := q.store.hasTVClaims(ctx, q.catalog != nil)
		if err != nil {
			return nil, errSonarrCheck
		}
		if !active && !q.sonarrUpgrades && base == "" {
			return nil, nil
		}
	}
	if q.catalog == nil {
		return nil, errSonarrCheck
	}
	shows, err := q.catalog.Series(ctx)
	if err != nil {
		return nil, errSonarrCheck
	}
	index := indexTV(shows, q.tvTitles)
	if src.SeriesID == 0 {
		// Only a unique owner in this season can claim the full resolution name.
		if base != "" && len(index[base]) != 0 && index.owner(title, season) == 0 {
			return nil, errSonarrCheck
		}
		// Plain search tickets cannot authorize upgrades of known episodes.
		if !q.sonarrUpgrades || len(index[title]) == 0 {
			return index, nil
		}
		owner, ep := index.episode(src.mediaName())
		if owner.id == 0 {
			return nil, errSonarrCheck
		}
		src.SeriesID, src.TVDB, src.Season, src.Episode = owner.id, owner.tvdb, ep.season, ep.number
	}
	var show *Series
	for i := range shows {
		if shows[i].ID == src.SeriesID {
			if show != nil {
				return nil, errSonarrCheck
			}
			show = &shows[i]
		}
	}
	if show == nil || src.TVDB > 0 && show.TVDB != src.TVDB {
		return nil, errSonarrCheck
	}
	if !show.Monitored {
		return nil, errEpisodeUnavailable
	}
	if src.VerifiedEpisode.ID != 0 {
		if !q.limits.requiresQuote() || src.TVDB != show.TVDB {
			return nil, errSonarrCheck
		}
		index.enrich(ctx, *show, q.tvTitles)
		owner, ep := index.episode(src.Filename)
		if owner.id != 0 || ep.season != src.Season {
			return nil, errSonarrCheck
		}
		guide := q.episodeGuide(ctx, shows, *show, ep.season)
		number, match := guide.identify(index, *show, *src, ep)
		if match != src.VerifiedEpisode || number != src.Episode {
			return nil, errSonarrCheck
		}
		if src.correctedEpisode() {
			if !q.correctNumbers || ep.number == number || correctedFilename(src.Filename, number) != src.ImportName ||
				!q.validCorrection(ctx, *src, ep.number) {
				return nil, errSonarrCheck
			}
		} else if ep.number != number {
			return nil, errSonarrCheck
		}
		return index, nil
	}
	if src.MazeTitle != nil {
		if !q.limits.requiresQuote() || src.isUpgrade() || src.TVDB != show.TVDB {
			return nil, errSonarrCheck
		}
		index.enrich(ctx, *show, q.tvTitles)
		current, err := q.mazeTitles(ctx, shows, *show, src.Season, index)
		if err != nil || !slices.Contains(current, *src.MazeTitle) {
			return nil, errSonarrCheck
		}
		for _, title := range current {
			index.add(*show, seriesTitle{Title: title.Name, Season: src.Season})
		}
	}
	if src.SeasonPack {
		return index, q.checkSeason(ctx, src, *show, index)
	}
	if !index.matches(*src) {
		index.enrich(ctx, *show, q.tvTitles)
		if !index.matches(*src) {
			return nil, errSonarrCheck
		}
	}
	id, ok, err := q.catalog.EligibleEpisode(ctx, *src, *show)
	if err != nil {
		return nil, errSonarrCheck
	}
	if !ok {
		if src.isUpgrade() {
			return nil, errUpgrade
		}
		return nil, errEpisodeUnavailable
	}
	if src.reviewKind() == reviewMaze && id <= 0 || src.SonarrEpisodeID > 0 && id != src.SonarrEpisodeID {
		return nil, errSonarrCheck
	}
	if !src.isUpgrade() && id > 0 {
		src.SonarrEpisodeID = id
	}
	return index, nil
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
	if j.ID != id || !validDownloadCategory(j.DownloadCategory()) {
		return "", errors.New("unsupported download category")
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
		return "", errors.New("invalid download file")
	}
	if q.maxFileBytes > 0 && s.Size > q.maxFileBytes {
		return "", errors.New("download exceeds file limit")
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
	for q.enabled && !q.restoreSpace() {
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
	for {
		if ctx.Err() != nil {
			return
		}
		if q.enabled && q.hasLocalSlot() {
			jobs, e := q.store.Jobs()
			if e == nil {
				if q.serverDownloads {
					q.prioritizeServerJobs(jobs)
				}
				for _, j := range jobs {
					if q.runnable(j, q.now()) && q.Process(ctx, j.ID) {
						break
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(queuePollInterval):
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
		if firstAttempt && j.MirrorLookup == nil && len(j.ReviewCopies) == 0 && q.hostFallback && q.serverDownloads && j.PendingCopyID == "" && len(src.Mirrors) > 0 && len(src.Parts) == 0 {
			j.MirrorLookup = &mirrorLookup{}
		}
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
		conflict := j.holdCopyConflict(e)
		if j.Archived {
			return nil
		}
		if conflict && j.Status != "Downloading" {
			j.Status, j.TitleReview, j.Error = "Paused", true, safeDownloadError(e)
			held = *j
			return nil
		}
		if j.Status != "Downloading" {
			return nil
		}
		if ctx.Err() != nil && !conflict {
			return q.store.recoverDownload(j, q.Webhooks != nil)
		}
		if errors.As(e, &busy) {
			j.Status = "Queued"
			// A capacity wait continues this attempt, including its selected host.
			keepSpace = j.Volume > 0 || j.Server != nil
			return nil
		}
		var pause *budgetPause
		if errors.As(e, &pause) {
			j.Status, j.Error, j.RetryAt = "Paused", pause.Error(), pause.until
			outcome = "paused: " + j.Error
			return nil
		}
		j.Finished = time.Now()
		if e != nil {
			j.interruptedPurchase()
			j.Status = "Failed"
			j.Error = safeDownloadError(e)
			failure = j.Error
			outcome = "failed and stays paused until retried: " + j.Error
			if e == errReleaseUnavailable && firstAttempt && q.store.neverSubmitted(*j) {
				// Release the unique title claim in the same write as the failure.
				j.Archived = true
				j.UnavailableUntil = q.now().Add(time.Hour).Unix()
				outcome = "reported failed to Arr: " + j.Error
			}
		} else {
			j.Status = "Completed"
			j.Downloaded = j.Size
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
	return true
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
		if _, err := q.pinHost(ctx, id, s, s, ""); err != nil {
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
		log.Printf("job %s downloading: %s", id, printable(file.Filename, 240))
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
	if e = ValidateDownloadURL(raw); e != nil {
		return fail("unsafe download URL")
	}
	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e = q.transfer(ctx, id, *s, raw, part, meter)
		if e == nil {
			break
		}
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
	if e != nil {
		return e
	}
	return nil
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
	// Reclaim an unusable partial and reserve the full restart together,
	// so another worker cannot take that space between the two steps.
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
	s := source.volume(j.Volume)
	offset, e := q.preflight(ctx, j, source, part)
	if e != nil {
		return e
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if e != nil {
		return fail("invalid download request")
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "TwojLimitarr/"+Version)
	// A broken final chunk can leave every advertised byte on disk.
	// Restart on the same URL to avoid an unsatisfiable range.
	if offset >= s.Size || j.Validator == "" {
		offset = 0
	}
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
	if resp.StatusCode == 200 {
		offset = 0
	} else if resp.StatusCode == 206 && offset > 0 {
		m := rangePattern.FindStringSubmatch(resp.Header.Get("Content-Range"))
		if len(m) != 4 {
			return fail("invalid resumed download range")
		}
		start, _ := strconv.ParseInt(m[1], 10, 64)
		end, _ := strconv.ParseInt(m[2], 10, 64)
		total, _ := strconv.ParseInt(m[3], 10, 64)
		if start != offset || end != s.Size-1 || total != s.Size {
			return fail("invalid resumed download range")
		}
	} else {
		log.Printf("job %s: download server answered HTTP %d", id, resp.StatusCode)
		return fail("unexpected download response")
	}
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		return fail("unexpected encoded download")
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	media := source.SeasonPack || videoFile(source.Filename) || audioFile(source.Filename)
	if strings.Contains(ct, "html") || (media && strings.Contains(ct, "text/")) ||
		(strings.Contains(ct, "json") && !strings.HasSuffix(strings.ToLower(source.Filename), ".json")) {
		return fail("download returned a page instead of media")
	}
	if resp.ContentLength >= 0 && resp.ContentLength != s.Size-offset {
		return fail("download size differs from search result")
	}
	validator := resp.Header.Get("ETag")
	if validator == "" || strings.HasPrefix(validator, "W/") {
		validator = resp.Header.Get("Last-Modified")
	}
	if offset > 0 && validator != j.Validator {
		return fail("file changed during resumed download")
	}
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
	e = q.changePartial(ctx, id, func(current *Job) error {
		var err error
		f, err = q.root.OpenFile(part, flags, 0600)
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
	defer func() {
		// Keep the last partial second visible after a pause or transport retry.
		if offset != saved {
			_ = q.store.Mutate(id, func(j *Job) error { j.Downloaded = j.VolumeOffset + offset; return nil })
		}
		meter.stop()
	}()
	buffer := make([]byte, 256*1024)
	last := time.Now()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, readErr := resp.Body.Read(buffer)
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
				if e = q.store.Mutate(id, func(j *Job) error { j.Downloaded = j.VolumeOffset + offset; return nil }); e != nil {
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
	// EOF and sync before a pause or restart can promote any file.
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
			return errors.New("job is archived")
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
				return errors.New("job cannot be paused")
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
				j.ReviewRevision++
				if j.Server == nil {
					// Pausing before the worker starts must not spend this approval.
					j.AttemptID = 0
				}
			} else if j.needsApproval() || (j.Status != "Paused" && j.Status != "Failed") {
				return errors.New("job cannot be resumed")
			}
			j.TitleReview = false
			j.RetryReason = ""
			j.PreviousCosts = nil
			j.Status = "Queued"
			j.RetryAt = 0
			j.Error = ""
		default:
			return errors.New("unsupported job action")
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
