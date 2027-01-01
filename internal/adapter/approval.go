package adapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
)

const (
	reviewUpgradeMessage = "Preview transfer costs after upgrade. Check TwojLimit before authorizing a repeat purchase."
	reviewVariant        = "season_variant"
	reviewCorrection     = "episode_correction"
	reviewMaze           = "tvmaze_title"
	reviewThreshold      = "transfer_threshold"
)

var errNoQuote = fail("could not confirm transfer cost for review")
var errThreshold = fail("remaining transfer exceeds the automatic approval threshold")
var errReview = errors.New("approval missing or outdated; review the current queue entry")
var errReviewPrice = fail("transfer cost exceeds approval; preview the current price before approving again")

func (s Source) reviewKind() string {
	switch {
	case s.Variant != nil:
		return reviewVariant
	case s.correctedEpisode():
		return reviewCorrection
	case s.MazeTitle != nil && s.MazeTitle.Review:
		return reviewMaze
	}
	return ""
}

func (j Job) costReview() bool {
	return j.ReviewKind == reviewRetry || j.ReviewKind == reviewThreshold
}

func (j Job) needsApproval() bool {
	if j.Archived || (j.Status != "Paused" && j.Status != "Failed") {
		return false
	}
	return j.TitleReview || j.Status == "Failed" && j.ReviewKind != "" && !j.costReview()
}

func (j Job) currentReview(revision string) bool {
	return j.needsApproval() && j.ReviewRevision > 0 && j.ReviewRevision < math.MaxUint64 && revision == strconv.FormatUint(j.ReviewRevision, 10)
}

func (j Job) validReview(s Source) bool {
	if j.QuotedHost < 0 || j.QuotedHost > len(s.Mirrors)+1 || j.QuotedHost != 0 && len(s.Parts) != 0 {
		return false
	}
	kind := s.reviewKind()
	if kind == "" {
		if !j.costReview() {
			return false
		}
	} else if j.ReviewKind != kind || !s.SeasonPack && len(s.Parts) > 0 {
		return false
	}
	if j.SourceID != s.ID || j.Name != s.jobName() || j.Size != s.Size ||
		j.Volume < 0 || j.Volume > len(s.Parts) || s.SeasonPack && len(s.Parts) == 0 || len(s.Parts) > maxVolumes {
		return false
	}
	if s.Variant != nil && (!s.SeasonPack || len(s.Variant.Episodes) != len(s.Parts)) {
		return false
	}
	return !s.correctedEpisode() || j.CorrectionFrom == s.Filename
}

func validReviewEpisodes(ids []int, count int) bool {
	if len(ids) != count {
		return false
	}
	seen := make(map[int]bool, count)
	for _, id := range ids {
		if id <= 0 || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

// A conflicting listing makes this file reuse-only. An empty ID needs
// a fresh preview, which binds the unique finished copy across restarts.
type reviewCopies map[int]string

type copyConflict struct {
	volumes []int
	cause   error
}

func (e *copyConflict) Error() string { return e.cause.Error() }
func (e *copyConflict) Unwrap() error { return e.cause }

func uniqueServerCopy(files []serverFile, file Source) (*serverFile, error) {
	existing, err := matchServerFile(files, file, "")
	if err == nil && existing != nil {
		_, err = matchServerFile(files, file, existing.ID.String())
	}
	return existing, err
}

// One listing may contain conflicts for several remaining episodes.
func listingConflict(files []serverFile, src Source, volume int, cause error) error {
	conflict := &copyConflict{volumes: []int{volume}, cause: cause}
	for i := volume + 1; i < len(src.Parts); i++ {
		if _, err := uniqueServerCopy(files, src.volume(i)); err != nil {
			conflict.volumes = append(conflict.volumes, i)
		}
	}
	return conflict
}

func (j *Job) holdCopyConflict(err error) bool {
	// Mirror lookup tracks conflicts across the group, independently of
	// per-volume bindings. Only a finished match can clear the lookup.
	if err != nil && !j.Archived && j.ReviewKind == reviewThreshold && j.MirrorLookup != nil && j.MirrorLookup.Ambiguous {
		j.holdRetry("copy_conflict", j.Volume)
		j.invalidateQuote(nil)
		return true
	}
	var conflict *copyConflict
	if !errors.As(err, &conflict) {
		return false
	}
	start := j.firstUnpaid()
	held := false
	for _, volume := range conflict.volumes {
		if volume < start {
			continue
		}
		if j.ReviewCopies == nil {
			j.ReviewCopies = make(reviewCopies)
		}
		if _, known := j.ReviewCopies[volume]; !known {
			j.ReviewCopies[volume] = ""
		}
		held = true
	}
	if held && !j.Archived {
		j.holdRetry("copy_conflict", conflict.volumes[0])
		j.invalidateQuote(nil)
	}
	return held
}

// Incomplete previews move prices out of the approvable quote. Later
// observations can still tighten those prices, including down to zero.
func (j Job) lowersPrice(prices []int64) bool {
	start := j.firstUnpaid()
	for i, cost := range prices {
		// A copy conflict already forbids any purchase for this file.
		if _, reuseOnly := j.ReviewCopies[i]; reuseOnly || i < start || cost < 0 {
			continue
		}
		old := int64(unknownCost)
		if i < len(j.TransferCosts) {
			old = j.TransferCosts[i]
		} else if i < len(j.PreviousCosts) {
			old = j.PreviousCosts[i]
		}
		if old < 0 || cost < old {
			return true
		}
	}
	return false
}

func (j *Job) rememberPrices(partial []int64) {
	start := j.firstUnpaid()
	n := max(len(j.TransferCosts), len(partial), len(j.PreviousCosts))
	if n > start {
		previous := unknownPrices(n)
		for _, prices := range [][]int64{j.PreviousCosts, j.TransferCosts, partial} {
			for i, cost := range prices {
				if i >= start && cost >= 0 && (previous[i] < 0 || cost < previous[i]) {
					previous[i] = cost
				}
			}
		}
		j.PreviousCosts = previous
	}
}

func (j *Job) invalidateQuote(partial []int64) {
	j.rememberPrices(partial)
	j.TransferCosts = j.TransferCosts[:min(j.firstUnpaid(), len(j.TransferCosts))]
}

func (copies reviewCopies) check(files []serverFile, src Source, volume int) (bool, error) {
	existing, err := uniqueServerCopy(files, src.volume(volume))
	if err != nil {
		return false, listingConflict(files, src, volume, err)
	}
	id, held := copies[volume]
	if existing == nil {
		if held {
			return false, errReview
		}
		return false, nil
	}
	ready, err := existing.ready()
	if err != nil {
		return false, err
	}
	if held {
		if !ready || id != "" && existing.ID.String() != id {
			return false, errReview
		}
		copies[volume] = existing.ID.String()
	}
	return true, nil
}

func (s Source) validReviewFiles() bool {
	for i := range max(1, len(s.Parts)) {
		if !s.volume(i).validFileIdentity() {
			return false
		}
	}
	return true
}

func (j Job) quoted(s Source) bool {
	if j.ReviewKind == reviewMaze && !s.SeasonPack && s.SonarrEpisodeID <= 0 {
		return false
	}
	if s.SeasonPack && s.Variant == nil && !validReviewEpisodes(j.ReviewEpisodes, len(s.Parts)) {
		return false
	}
	if len(j.TransferCosts) != max(1, len(s.Parts)) || !s.validReviewFiles() {
		return false
	}
	for i, id := range j.ReviewCopies {
		if i < 0 || i >= len(j.TransferCosts) || id == "" || j.TransferCosts[i] != 0 {
			return false
		}
	}
	start := j.firstUnpaid()
	if start < 0 || start > len(j.TransferCosts) {
		return false
	}
	_, ok := quotedTotal(j.TransferCosts[start:])
	return ok
}

func quotedTotal(prices []int64) (int64, bool) {
	var sum int64
	for _, n := range prices {
		if n < 0 || n > math.MaxInt64-sum {
			return 0, false
		}
		sum += n
	}
	return sum, true
}

func (j Job) approvedFor(s Source) bool {
	if j.ReviewKind == "" {
		return s.reviewKind() == "" && j.ReviewRevision == 0 && !j.TitleReview && j.QuotedHost == 0
	}
	return j.ReviewRevision >= 2 && !j.TitleReview && j.validReview(s) && j.quoted(s)
}

func (j Job) canReject(untouched bool) bool {
	return untouched && j.Volume == 0 && !j.VolumeVerified && j.PendingCopyID == ""
}

// A synced file or a bound server job needs no new purchase.
func (j Job) firstUnpaid() int {
	if j.VolumeVerified || j.Server != nil || j.PendingCopyID != "" {
		return j.Volume + 1
	}
	return j.Volume
}

// Pack revisions from schema 9 remain valid. Earlier title approvals had
// no spending ceiling, even when an ordinary season had preflight prices.
func migrateReviews(tx *sql.Tx, jobs []Job) error {
	for i := range jobs {
		j := &jobs[i]
		if j.Archived || j.ReviewRevision != 0 {
			continue
		}
		var revision uint64
		var raw []byte
		if err := tx.QueryRow(`SELECT coalesce(json_extract(CAST(data AS TEXT),'$.PackRevision'),0),
  (SELECT data FROM sources WHERE id=?) FROM jobs WHERE id=?`, j.SourceID, j.ID).Scan(&revision, &raw); err != nil {
			return err
		}
		var src Source
		if raw != nil {
			if err := json.Unmarshal(raw, &src); err != nil {
				return err
			}
		}
		switch {
		case revision != 0:
			j.ReviewKind, j.ReviewRevision = reviewVariant, revision
		case j.Status == "Completed" || j.Status == "Deleted":
			continue
		case src.reviewKind() != "" || j.TitleReview || j.CorrectionFrom != "":
			j.ReviewKind = src.reviewKind()
			if j.ReviewKind == "" {
				j.ReviewKind = "unknown"
			}
			j.ReviewRevision, j.TitleReview, j.TransferCosts = 1, true, nil
			j.RetryAt = 0
			// Leave interrupted direct submissions for startup recovery to
			// record the failure, charge uncertainty and pending alerts.
			interrupted := j.Status == "Downloading" && j.AttemptID != 0 && j.Server == nil
			if j.Status != "Failed" && !interrupted {
				j.Status, j.Error = "Paused", reviewUpgradeMessage
			}
		default:
			continue
		}
		if err := writeJob(tx, *j); err != nil {
			return err
		}
	}
	return nil
}

func (q *Queue) reviewQuote(ctx context.Context, src *Source, j Job) ([]int64, error) {
	s := *src
	src.reviewMirrors = j.MirrorLookup
	src.quotedHost = j.QuotedHost
	start := j.firstUnpaid()
	if start > max(1, len(s.Parts)) {
		return nil, errReview
	}
	if len(s.Parts) > 0 {
		if s.Variant != nil && !q.verifyMembers(ctx, s, 0) {
			return nil, errSeasonUnavailable
		}
		err := q.checkParts(ctx, &s, start, j.ReviewCopies, true, "")
		copy(s.transferCosts[:start], j.TransferCosts)
		return s.transferCosts, err
	}
	if start > 0 {
		return []int64{0}, nil
	}
	s = j.quotedSource(s)
	quote, err := q.provider.Check(ctx, s)
	offline := errors.Is(err, errFileUnavailable)
	if err != nil && !offline {
		return nil, errNoQuote
	}
	observed := []int64{quotedCost(quote.Charge)}
	if offline {
		observed = nil
	}
	mirrors := len(j.ReviewCopies) == 0 && q.hostFallback && len(s.Mirrors) > 0 && (j.Started.IsZero() || j.MirrorLookup != nil)
	if j.MirrorLookup != nil && (!mirrors || !q.serverDownloads) {
		return observed, errNoQuote
	}
	var files []serverFile
	if q.serverDownloads && mirrors {
		_, files, err = q.listServerFiles(ctx)
		if err != nil {
			return observed, err
		}
		if src.reviewMirrors == nil {
			src.reviewMirrors = &mirrorLookup{}
		}
		_, copyID, err := src.reviewMirrors.selectReady(files, *src)
		if err != nil {
			return observed, err
		}
		if copyID != "" {
			return []int64{0}, nil
		}
	}
	if offline {
		if !mirrors || j.QuotedHost != 0 || src.reviewMirrors != nil && src.reviewMirrors.PinnedHost {
			return observed, errNoQuote
		}
		s, quote, err = q.checkMirrors(ctx, s, "")
		if err != nil {
			return nil, err
		}
		observed = []int64{quotedCost(quote.Charge)}
	}
	// Keep the signed ticket unchanged for duplicate grabs until the worker
	// selects a free copy or commits to the quoted host.
	if len(src.Mirrors) > 0 && q.thresholdMirrors(j) {
		src.quotedHost = 1
		if s.URL != src.URL {
			i := slices.Index(src.Mirrors, s.primary())
			if i < 0 {
				return observed, errNoQuote
			}
			src.quotedHost = i + 2
		}
	}
	if quote.Server {
		if !q.serverDownloads {
			return observed, errNoQuote
		}
		if !mirrors {
			_, files, err = q.listServerFiles(ctx)
			if err != nil {
				return observed, err
			}
		}
		reuse, err := j.ReviewCopies.check(files, s, 0)
		if err != nil {
			return observed, err
		}
		if reuse {
			return []int64{0}, nil
		}
	} else if len(j.ReviewCopies) != 0 {
		return observed, errReview
	}
	if quote.Hash == "" || quote.Charge == nil || *quote.Charge < 0 {
		return observed, errNoQuote
	}
	return observed, nil
}
