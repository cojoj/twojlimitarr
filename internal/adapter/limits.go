package adapter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // The scratch image has no system zoneinfo.
)

type TransferLimits struct {
	Daily, Reserve int64
}

// Both GiB settings require a provider quote. A file-size cap alone does not.
func (l TransferLimits) requiresQuote() bool {
	return l.Daily > 0 || l.Reserve > 0
}

const gib = 1 << 30
const reserveMargin = (gib + 99) / 100

// Keep the decimal conversion exact to the byte, rounding down.
func gibBytes(value string) (int64, error) {
	bad := errors.New("invalid GiB amount")
	whole, frac, dotted := strings.Cut(value, ".")
	n, err := strconv.ParseUint(whole, 10, 33)
	if err != nil || len(frac) > 9 || (dotted && frac == "") {
		return 0, bad
	}
	var part, scale int64 = 0, 1
	for _, digit := range frac {
		if digit < '0' || digit > '9' {
			return 0, bad
		}
		part = part*10 + int64(digit-'0')
		scale *= 10
	}
	return int64(n)*gib + part*gib/scale, nil
}

func transferSetting(key string) (int64, error) {
	value, set := os.LookupEnv(key)
	if !set {
		return 0, nil
	}
	n, err := gibBytes(value)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("%s must be a positive GiB amount with up to 9 decimal places", key)
	}
	return n, nil
}

var warsaw = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Warsaw")
	if err != nil {
		panic(err)
	}
	return loc
}()

type budgetPause struct {
	until   int64
	message string
}

func (p *budgetPause) Error() string { return p.message }

// These messages identify automatic waits persisted by earlier versions.
const (
	rolloverMessage    = "waiting for the next budget day before requesting a download"
	dailyLimitMessage  = "daily transfer limit reached; retrying at midnight in Warsaw"
	seasonLimitMessage = "season exceeds today's remaining transfer limit"
)

func nextMidnight(local time.Time) time.Time {
	return time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, local.Location())
}

func (q *Queue) transferCost(quote FileQuote) (int64, error) {
	if !q.limits.requiresQuote() {
		return 0, nil
	}
	if quote.Charge == nil || *quote.Charge < 0 {
		return 0, fail("TwojLimit did not provide a valid transfer cost")
	}
	if q.limits.Daily > 0 && *quote.Charge > q.limits.Daily {
		return 0, fail("file exceeds the entire daily transfer limit")
	}
	return *quote.Charge, nil
}

// Existing reviews already cover the remaining set with per-file ceilings.
func (q *Queue) checkThreshold(j Job) error {
	if q.reviewAbove == 0 || j.ReviewKind != "" {
		return nil
	}
	total, ok := quotedTotal(j.TransferCosts[j.Volume:])
	if !ok {
		return errNoQuote
	}
	if total > q.reviewAbove {
		return errThreshold
	}
	return nil
}

// A season must fit in one day. Archive volumes may span several days.
// Check the full caps here, leaving today's usage to the reservation gate.
func (q *Queue) reviewLimit(j Job, s Source) error {
	if q.limits.Daily == 0 && q.dailyBytes == 0 {
		return nil
	}
	start := j.firstUnpaid()
	if start < 0 || start > len(j.TransferCosts) || len(j.TransferCosts) != max(1, len(s.Parts)) {
		return errNoQuote
	}
	remaining := q.limits.Daily
	if q.dailyBytes > 0 {
		remaining = q.dailyBytes
		// A pending reusable copy still needs a local byte reservation.
		if j.PendingCopyID != "" {
			start = j.Volume
		}
	}
	for i := start; i < len(j.TransferCosts); i++ {
		cost := j.TransferCosts[i]
		if q.dailyBytes > 0 {
			cost = s.volume(i).Size
		}
		if cost > remaining {
			if s.SeasonPack {
				return fail("season exceeds the entire daily transfer limit")
			}
			return fail("file exceeds the entire daily transfer limit")
		}
		if s.SeasonPack {
			remaining -= cost
		}
	}
	return nil
}

// ReconcileBalance holds the same exclusive lock as the service. Only the
// operator can distinguish a settled top-up from a delayed debit.
func ReconcileBalance(ctx context.Context, path string, provider Provider, settledGiB string) error {
	expected, err := gibBytes(settledGiB)
	if err != nil {
		return errors.New("expected the settled standard balance in GiB")
	}
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.New("reconciliation requires an existing state database")
	}
	s, version, err := openState(path, false)
	if err != nil {
		return err
	}
	defer s.Close()
	if version < 8 {
		return errors.New("start the adapter once to upgrade the state database before reconciling")
	}
	reading, err := provider.Balance(ctx)
	if err != nil || reading != expected {
		return errors.New("could not confirm the supplied standard balance with TwojLimit")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := initReserveGuard(tx); err != nil {
		return err
	}
	var updated int
	if err := tx.QueryRowContext(ctx, `UPDATE transfer_balance SET reported=?1, available=?1,
		pending=0, confirm_at=0 WHERE id=1 RETURNING id`, reading).Scan(&updated); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE reserve_guard SET needs_review=0 WHERE id=1"); err != nil {
		return err
	}
	return tx.Commit()
}

func balanceConfirmationAt(now time.Time) int64 {
	// Round up because RetryAt has whole-second precision.
	deadline := now.Add(30 * time.Second)
	if deadline.Nanosecond() != 0 {
		return deadline.Unix() + 1
	}
	return deadline.Unix()
}

// The submission gate protects the entire read, reconciliation and reservation.
func (q *Queue) checkBalance(ctx context.Context, charge int64) error {
	var review bool
	if err := q.store.db.QueryRowContext(ctx, "SELECT needs_review FROM reserve_guard WHERE id=1").Scan(&review); err != nil {
		return fail("could not check prior transfer reservations")
	}
	if review {
		return fail("prior transfers need settlement confirmation; verify charges and run --reconcile-balance")
	}
	reading, err := q.Webhooks.readBalance(ctx, q.provider)
	if err != nil {
		return fail("could not verify TwojLimit transfer balance")
	}
	var reported, available, pending, confirmAt int64
	err = q.store.db.QueryRowContext(ctx, `SELECT coalesce(reported,?1), coalesce(available,?1), pending, confirm_at
		FROM transfer_balance WHERE id=1`, reading).Scan(&reported, &available, &pending, &confirmAt)
	if err != nil {
		return fail("could not reconcile TwojLimit transfer balance")
	}
	switch {
	case reading > reported:
		now := q.now()
		if pending > reported && now.Unix() >= confirmAt {
			pending = min(pending, reading)
			available += pending - reported
			reported = pending
			pending, confirmAt = 0, 0
		}
		// A second refill may already be visible when the first is confirmed.
		if reading > reported {
			if pending == 0 {
				pending, confirmAt = reading, balanceConfirmationAt(now)
			} else {
				pending = min(pending, reading)
			}
		}
	case reported == available:
		reported, available = reading, reading
		pending, confirmAt = 0, 0
	case reading <= available:
		// A single stale low must not turn a rebound into a second refill.
		// A deadline with no pending increase confirms the debit instead.
		now := q.now()
		available = reading
		if pending != 0 || confirmAt == 0 {
			pending, confirmAt = 0, balanceConfirmationAt(now)
		} else if now.Unix() >= confirmAt {
			reported, confirmAt = reading, 0
		}
	default:
		// A partial debit cannot establish a new baseline for top-ups.
		pending, confirmAt = 0, 0
	}
	_, err = q.store.db.ExecContext(ctx, `UPDATE transfer_balance SET reported=?,available=?,pending=?,confirm_at=? WHERE id=1`,
		reported, available, pending, confirmAt)
	if err != nil {
		return fail("could not reconcile TwojLimit transfer balance")
	}
	// Leave room for rounding in the provider's displayed standard balance.
	covers := func(balance int64) bool {
		return balance >= q.limits.Reserve && balance-q.limits.Reserve-reserveMargin >= charge
	}
	if covers(available) {
		return nil
	}
	if pending > reported && covers(available+(reading-reported)) {
		return &budgetPause{until: confirmAt, message: "waiting to confirm an increase in TwojLimit transfer balance"}
	}
	if available < reported && covers(reading) {
		return fail("minimum remaining transfer protected by outstanding reservations; verify charges and run --reconcile-balance")
	}
	return fail("download would breach the minimum remaining transfer")
}

// Reserve only after waiting for the provider and its login. A retry starts
// with no attempt ID until its own reservation and both ledgers commit.
func (q *Queue) reserveDownload(ctx context.Context, id string, size, charge int64, server *ServerTransfer, quoted *int64, index tvIndex) (*reservation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := q.store
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.Job(id)
	if err != nil || j.Status != "Downloading" || j.Archived || j.Server != nil {
		return nil, errInterrupted
	}
	if lookup := j.MirrorLookup; lookup != nil && (!lookup.PinnedHost || lookup.SawReady || lookup.Ambiguous) {
		return nil, errInterrupted
	}
	// Alias discovery can finish between the library recheck and this lock.
	src, err := s.claimedSource(j)
	if err != nil {
		return nil, fail(errSonarrCheck.Error())
	}
	if err := s.checkMazeClaim(src); err != nil {
		return nil, fail(err.Error())
	}
	if src.SeriesID > 0 || src.genericEpisode() {
		if err := s.checkTVClaimLocked(&j, src, index); err != nil {
			return nil, fail(err.Error())
		}
	}
	if !j.approvedFor(src) || j.QuotedHost > 1 {
		return nil, errReview
	}
	cost := quotedCost(quoted)
	reuse := server != nil && server.ID != ""
	if reuse {
		cost = 0
	}
	if j.Volume < 0 || j.Volume >= len(j.TransferCosts) || j.TransferCosts[j.Volume] != cost || charge > 0 && charge != cost {
		return nil, errReviewPrice
	}
	if err := q.checkThreshold(j); err != nil {
		return nil, err
	}
	if j.ReviewKind != "" {
		if !j.canQuote(q.limits) || cost < 0 || j.AttemptID != 0 || j.VolumeVerified {
			return nil, errReview
		}
		if bound, held := j.ReviewCopies[j.Volume]; held && (server == nil || server.ID != bound) {
			return nil, errReview
		}
	}
	if j.PendingCopyID != "" && (server == nil || server.ID != j.PendingCopyID) {
		return nil, errInterrupted
	}
	// Keep the store's sole connection through the cutoff recheck. Readers
	// must never see a reservation that is about to be rolled back.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, fail("could not reserve transfer budget")
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, fail("could not reserve transfer budget")
	}
	defer tx.Rollback()
	now := q.now()
	// DNS, TCP and TLS can still delay the POST after the reservation.
	// Allow the full HTTP timeout before the active budget resets.
	var cutoff time.Time
	if q.limits.Daily > 0 {
		cutoff = nextMidnight(now.In(warsaw))
	} else if q.dailyBytes > 0 {
		cutoff = nextMidnight(now.UTC())
	}
	if !cutoff.IsZero() && !now.Add(apiTimeout).Before(cutoff) {
		return nil, &budgetPause{until: cutoff.Unix(), message: rolloverMessage}
	}
	var before reservationSnapshot
	if !cutoff.IsZero() {
		before.job = j
		if err := before.capture(tx, now, src.volume(j.Volume)); err != nil {
			return nil, fail("could not check transfer accounting")
		}
	}
	// Discard pending mirror IDs only with the reservation. A rollback
	// or a midnight deferral must restore the same bindings.
	j.MirrorLookup = nil
	if err := reserveUTC(tx, now, size, q.dailyBytes); err != nil {
		return nil, err
	}
	// Record direct submissions even without GiB limits. A zero-byte entry
	// protects restart recovery without adding unpriced spending to the budget.
	if server == nil || (server.ID == "" && q.limits.requiresQuote()) {
		j.AttemptID, err = reserveTransfer(tx, id, charge, q.limits.Daily, now)
		if err != nil {
			return nil, err
		}
	}
	// The estimate must survive idle workers, failed responses and restarts.
	project := q.limits.Reserve > 0 && charge > 0
	if project {
		var remaining int64
		// A reading taken before this charge cannot confirm its settlement.
		if err := tx.QueryRow(`UPDATE transfer_balance SET available=available-?,
			confirm_at=CASE WHEN pending=0 THEN 0 ELSE confirm_at END
			WHERE id=1 RETURNING available`, charge).Scan(&remaining); err != nil {
			return nil, fail("could not reserve transfer balance")
		}
	}
	if server != nil {
		// Record intent before the POST even when no spending limits are configured.
		server.Submitted = now
		j.PendingCopyID, j.PendingCopyQuote = "", nil
		j.Server = server
	}
	r, err := recordAttempt(tx, now, j, src.volume(j.Volume), server, quoted, charge)
	if err != nil {
		return nil, fail("could not record transfer history")
	}
	if err := recordPurchase(tx, src.volume(j.Volume), id, cost, r.auditID); err != nil {
		return nil, fail("could not record purchase")
	}
	if err := writeJob(tx, j); err != nil {
		return nil, fail("could not record transfer reservation")
	}
	if err := reservationStats(server, quoted).record(tx, now); err != nil {
		return nil, fail("could not record transfer statistics")
	}
	// Clear the stats trigger's hold only for a charge deducted in this transaction.
	if project {
		if _, err := tx.Exec("UPDATE reserve_guard SET needs_review=0 WHERE id=1"); err != nil {
			return nil, fail("could not record transfer balance")
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fail("could not commit transfer reservation")
	}
	// Recheck after a potentially slow commit.
	if !cutoff.IsZero() && !q.now().Add(apiTimeout).Before(cutoff) {
		if err := before.restore(conn, now, r); err != nil {
			return nil, fail("could not defer download")
		}
		return nil, &budgetPause{until: cutoff.Unix(), message: rolloverMessage}
	}
	return r, nil
}

func reserveTransfer(db sqlWriter, id string, charge, daily int64, now time.Time) (int64, error) {
	local := now.In(warsaw)
	day := local.Format(time.DateOnly)
	// One SQLite statement checks and spends atomically. An unanswered request
	// still counts, even if the user later deletes the job.
	result, err := db.Exec(`INSERT INTO transfer_attempts(job_id,day,bytes)
		SELECT ?,?,? WHERE ?=0 OR
		(SELECT COALESCE(SUM(bytes),0) FROM transfer_attempts WHERE day=?) <= ?`,
		id, day, charge, daily, day, daily-charge)
	if err != nil {
		return 0, fail("could not reserve transfer budget")
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if count == 0 {
		return 0, &budgetPause{until: nextMidnight(local).Unix(), message: dailyLimitMessage}
	}
	return result.LastInsertId()
}
