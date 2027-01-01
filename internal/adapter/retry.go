package adapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
)

const (
	reviewRetry = "transfer_retry"
	unknownCost = -1
)

var errRepeat = fail("previous transfer may have been charged; review before purchasing again")

func quotedCost(n *int64) int64 {
	if n == nil || *n < 0 {
		return unknownCost
	}
	return *n
}

func (file Source) validFileIdentity() bool {
	if !safeName(file.Filename) || file.Size <= 0 || !validSourceURL(file.URL) {
		return false
	}
	for _, m := range file.Mirrors {
		if !validSourceURL(m.URL) {
			return false
		}
	}
	return true
}

// The keys cover only this exact file and the mirrors grouped with it.
// Keep evidence independently of queue deletion and ledger retention.
func fileKeys(file Source) []string {
	file.URL = sourceURLKey(file.URL)
	keys := []string{file.FileKey()}
	for _, m := range file.Mirrors {
		file.URL = sourceURLKey(m.URL)
		keys = append(keys, file.FileKey())
	}
	return keys
}

func recordPurchase(tx *sql.Tx, file Source, id string, cost, auditID int64) error {
	for _, key := range fileKeys(file) {
		// A free copy can coexist with an earlier uncertain debit.
		if _, err := tx.Exec(`INSERT INTO retry_files(file,job_id,cost,free,audit_id) VALUES(?,?,?,?,?)
			ON CONFLICT(file) DO UPDATE SET job_id=excluded.job_id, free=excluded.free,
			audit_id=CASE WHEN excluded.free THEN retry_files.audit_id ELSE excluded.audit_id END,
			cost=CASE WHEN excluded.free THEN retry_files.cost ELSE excluded.cost END`, key, id, cost, cost == 0, auditID); err != nil {
			return err
		}
	}
	return nil
}

func (j Job) copyObserved() bool {
	return j.PendingCopyID != "" || j.MirrorLookup != nil && (j.MirrorLookup.SawReady || j.MirrorLookup.Ambiguous)
}

func (j Job) hasCopyEvidence() bool {
	return j.copyObserved() || len(j.ReviewCopies) > 0 || slices.Contains(j.TransferCosts, int64(0)) || slices.Contains(j.PreviousCosts, int64(0))
}

// Save the free-copy evidence and the job transition atomically, including
// late evidence from a cancelled worker without reviving the job.
func (s *Store) saveWithCopyEvidence(j Job, previousCosts []int64) error {
	src, err := s.Source(j.SourceID)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i := range max(1, len(src.Parts)) {
		pinned := i == j.Volume && j.copyObserved()
		_, conflict := j.ReviewCopies[i]
		free := i < len(j.TransferCosts) && j.TransferCosts[i] == 0
		wasFree := i < len(previousCosts) && previousCosts[i] == 0
		if pinned || conflict || free || wasFree {
			if err := recordPurchase(tx, src.volume(i), j.ID, 0, 0); err != nil {
				return err
			}
		}
	}
	if err := writeJob(tx, j); err != nil {
		return err
	}
	return tx.Commit()
}

type retryReader interface {
	QueryRow(string, ...any) *sql.Row
}

func priorPurchases(db retryReader, j *Job, src Source) error {
	n := max(1, len(src.Parts))
	for i := max(0, j.firstUnpaid()); i < n; i++ {
		var priorID int64
		var found bool
		for _, key := range fileKeys(src.volume(i)) {
			var cost, auditID int64
			var free bool
			err := db.QueryRow("SELECT cost,free,audit_id FROM retry_files WHERE file=?", key).Scan(&cost, &free, &auditID)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if cost != 0 {
				// Different mirrors can have independent unresolved purchases.
				if !found {
					priorID, found = auditID, true
				} else if priorID != auditID {
					priorID = 0
				}
				j.rememberCost(i, cost)
				j.lowerCeiling(i, n, cost)
			}
			if free {
				j.lowerCeiling(i, n, 0)
			}
		}
		if priorID != 0 {
			if j.PriorAuditIDs == nil {
				j.PriorAuditIDs = map[int]int64{}
			}
			j.PriorAuditIDs[i] = priorID
		}
	}
	return nil
}

func unknownPrices(n int) []int64 {
	prices := make([]int64, n)
	for i := range prices {
		prices[i] = unknownCost
	}
	return prices
}

// Failed or interrupted checks can tighten a ceiling, never raise it.
func (j *Job) lowerCeiling(i, count int, cost int64) {
	if cost < 0 {
		return
	}
	if len(j.TransferCosts) == 0 {
		j.TransferCosts = unknownPrices(count)
	}
	if len(j.TransferCosts) != count || j.TransferCosts[i] >= 0 && cost >= j.TransferCosts[i] {
		return
	}
	j.TransferCosts[i] = cost
}

// Save an observation before another provider call, including after
// cancellation. Only checkPrices on a live worker can authorize spending.
func (q *Queue) observePrice(id string, src Source, start, part int, cost int64) error {
	if id == "" || cost < 0 {
		return nil
	}
	return q.store.Mutate(id, func(j *Job) error {
		if j.SourceID != src.ID || j.firstUnpaid() != start {
			return errInterrupted
		}
		j.lowerCeiling(part, max(1, len(src.Parts)), cost)
		return nil
	})
}

func (j *Job) rememberCost(i int, cost int64) {
	delete(j.PriorAuditIDs, i)
	if j.PriorCosts == nil {
		j.PriorCosts = map[int]int64{}
	}
	j.PriorCosts[i] = cost
}

func (j Job) canQuote(limits TransferLimits) bool {
	return j.costReview() || limits.requiresQuote()
}

func (j *Job) holdRetry(reason string, i int) {
	if j.ReviewKind == "" {
		j.ReviewKind = reviewRetry
		j.ReviewRevision = 1
	} else if j.ReviewKind == reviewThreshold {
		j.ReviewKind = reviewRetry
	}
	j.RetryReason = reason
	j.RetryVolume = i
	j.TitleReview = true
	j.RetryAt = 0
}

// A direct URL lives only for the current worker. Neither a server poll
// nor revalidation of a fully synced file needs a fresh submission.
func (j *Job) interruptedPurchase() {
	if j.AttemptID == 0 || j.Server != nil || j.VolumeVerified || j.Archived {
		return
	}
	cost := int64(unknownCost)
	if j.Volume >= 0 && j.Volume < len(j.TransferCosts) {
		cost = j.TransferCosts[j.Volume]
	}
	if cost == 0 && (j.ReviewKind == "" || j.costReview()) {
		return
	}
	j.rememberCost(j.Volume, cost)
	j.holdRetry("possible_repeat", j.Volume)
}

// Persist a ceiling before a capacity or budget wait. A lower price on
// one volume cannot subsidize a price increase on a different volume.
func (q *Queue) checkPrices(ctx context.Context, id string, start int, prices []int64) error {
	var hold error
	err := q.changePartial(ctx, id, func(j *Job) error {
		if start < 0 || j.Volume != start || start >= len(prices) || len(j.TransferCosts) > 0 && len(j.TransferCosts) != len(prices) {
			return errReview
		}
		if len(j.TransferCosts) == 0 {
			j.TransferCosts = slices.Clone(prices)
		}
		for i := start; i < len(prices); i++ {
			cost, old := prices[i], j.TransferCosts[i]
			if old >= 0 && (cost < 0 || cost > old) {
				j.PreviousCosts = slices.Clone(j.TransferCosts)
				j.holdRetry("price_changed", i)
				hold = errReviewPrice
				break
			}
			if hold == nil && j.ReviewKind == "" && cost != 0 {
				if _, ok := j.PriorCosts[i]; ok {
					j.holdRetry("possible_repeat", i)
					hold = errRepeat
				}
			}
		}
		if hold != nil {
			j.Status = "Failed"
			j.Error = hold.Error()
			return nil
		}
		copy(j.TransferCosts[start:], prices[start:])
		hold = q.checkThreshold(*j)
		if hold != errThreshold {
			return hold
		}
		src, err := q.store.Source(j.SourceID)
		if err != nil {
			return err
		}
		if err := q.reviewLimit(*j, src); err != nil {
			return err
		}
		j.ReviewKind, j.ReviewRevision = reviewThreshold, 1
		j.Status, j.TitleReview, j.Error = "Paused", true, hold.Error()
		return nil
	})
	if err != nil {
		return err
	}
	if hold != nil && hold != errThreshold {
		q.reportOutcome(id, "held for approval", hold.Error())
	}
	return hold
}

func migrateRetries(tx *sql.Tx, jobs []Job, version int) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS retry_files(file TEXT PRIMARY KEY,job_id TEXT NOT NULL,cost INTEGER NOT NULL,free INTEGER NOT NULL DEFAULT 0,audit_id INTEGER NOT NULL DEFAULT 0);
 CREATE INDEX IF NOT EXISTS retry_owner ON retry_files(job_id);
 CREATE TRIGGER IF NOT EXISTS clear_retry_files AFTER UPDATE OF status ON jobs
 WHEN NEW.status='Completed' BEGIN DELETE FROM retry_files WHERE job_id=NEW.id; END;
 PRAGMA user_version=11;`); err != nil {
		return err
	}
	for i := range jobs {
		j := &jobs[i]
		if j.Status == "Completed" {
			continue
		}
		var submitted bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM transfer_attempts WHERE job_id=?)", j.ID).Scan(&submitted); err != nil {
			return err
		}
		// Since schema 5 every direct reservation has a ledger entry.
		legacy := version < 5 && (!j.Started.IsZero() || j.Status == "Downloading")
		// Ledger retention can expire before an archived job disappears.
		// An Arr cooldown is only issued for a known pre-submission failure.
		expired := j.Archived && !j.Started.IsZero() && j.UnavailableUntil == 0
		if !legacy && !expired && !submitted && j.AttemptID == 0 && j.Server == nil && j.Downloaded == 0 {
			continue
		}
		src, err := legacySource(tx, j.SourceID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		n := max(1, len(src.Parts))
		// Legacy attempts have no part number. Earlier parts may have
		// reused server copies, leaving even a single attempt ambiguous.
		between := j.Volume > 0 && !j.Archived && j.Status == "Paused" && j.RetryAt > 0 &&
			(j.Error == dailyLimitMessage || j.Error == seasonLimitMessage) &&
			j.AttemptID == 0 && j.Server == nil && j.Validator == "" && j.Downloaded == j.VolumeOffset &&
			!submitted && !legacy
		end := min(j.Volume+1, n)
		if between {
			end = min(j.Volume, n)
		}
		for v := range end {
			if err = recordPurchase(tx, src.volume(v), j.ID, unknownCost, 0); err != nil {
				return err
			}
		}
		if between || j.Archived || j.ReviewKind != "" || j.firstUnpaid() > j.Volume || j.Volume >= n {
			continue
		}
		j.rememberCost(j.Volume, unknownCost)
		if j.Status == "Failed" || j.Status == "Paused" && j.RetryAt == 0 {
			j.holdRetry("legacy_attempt", j.Volume)
		}
		if err = writeJob(tx, *j); err != nil {
			return err
		}
	}
	// Title reviews already admitted by an older version never pass
	// through admission again. Look them up only after indexing all jobs.
	for i := range jobs {
		j := &jobs[i]
		if j.Archived || j.Status == "Completed" || j.ReviewKind == "" || j.ReviewKind == reviewRetry {
			continue
		}
		src, err := legacySource(tx, j.SourceID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if err := priorPurchases(tx, j, src); err != nil {
			return err
		}
		for part := j.firstUnpaid(); part < max(1, len(src.Parts)); part++ {
			if _, possible := j.PriorCosts[part]; !possible {
				continue
			}
			j.ReviewRevision++
			j.holdRetry("legacy_attempt", part)
			j.invalidateQuote(nil)
			// Startup must still account for an interrupted direct request.
			interrupted := j.Status == "Downloading" && j.AttemptID != 0 && j.Server == nil
			if j.Status != "Failed" && !interrupted {
				j.Status, j.Error = "Paused", reviewUpgradeMessage
			}
			if err := writeJob(tx, *j); err != nil {
				return err
			}
			break
		}
	}
	return nil
}

func legacySource(tx *sql.Tx, id string) (Source, error) {
	var data []byte
	var src Source
	if err := tx.QueryRow("SELECT data FROM sources WHERE id=?", id).Scan(&data); err != nil {
		return src, err
	}
	err := json.Unmarshal(data, &src)
	return src, err
}
