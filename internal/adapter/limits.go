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

const gib = 1 << 30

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

const rolloverMessage = "waiting for the next budget day before requesting a download"

func nextMidnight(local time.Time) time.Time {
	return time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, local.Location())
}

func (q *Queue) resolve(ctx context.Context, id string, src *Source, fresh bool) (string, error) {
	// Serialize the balance check through submission, never the server
	// polling or the local transfer. A cancelled waiter must not spend.
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case q.submitting <- struct{}{}:
	}
	raw, server, err := q.submit(ctx, id, src, fresh)
	<-q.submitting
	if err != nil || server == nil {
		return raw, err
	}
	return q.waitForServer(ctx, id, src, server)
}

func (q *Queue) transferCost(quote FileQuote) (int64, error) {
	if q.limits == (TransferLimits{}) {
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

func (q *Queue) submit(ctx context.Context, id string, src *Source, fresh bool) (string, *ServerTransfer, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	file, err := q.currentVolume(id, *src)
	if err != nil {
		return "", nil, err
	}
	quote, err := q.provider.Check(ctx, file)
	if fresh && errors.Is(err, errFileUnavailable) {
		if len(src.Mirrors) == 0 && q.failureRecovery {
			return "", nil, errHostsUnavailable
		}
		if len(src.Mirrors) > 0 && q.hostFallback {
			file, quote, err = q.checkMirrors(ctx, id, *src)
			if errors.Is(err, errFileUnavailable) {
				return "", nil, errHostsUnavailable
			}
			if err == nil {
				*src = file
			}
		}
	}
	if err != nil {
		return "", nil, fail("TwojLimit could not check selected download")
	}
	if len(src.Parts) > 0 && quote.Server && !q.serverDownloads {
		return "", nil, fail("archive volume requires server downloads")
	}
	var server *ServerTransfer
	var staging serverProvider
	if quote.Server && q.serverDownloads {
		staging, server, err = q.prepareServer(ctx, file)
		if err != nil {
			return "", nil, err
		}
	}
	if src.SeasonPack {
		if err := q.seasonBudget(ctx, id, *src, quote, server != nil && server.ID != ""); err != nil {
			return "", nil, err
		}
	}
	if server != nil && server.ID != "" {
		// A stored copy needs no new charge, but still counts against a local byte cap.
		if _, err := q.reserveDownload(ctx, id, file.Size, 0, server, nil); err != nil {
			return "", nil, err
		}
		return "", server, nil
	}
	charge, err := q.transferCost(quote)
	if err != nil {
		return "", nil, err
	}
	if !src.SeasonPack && q.limits.Reserve > 0 && charge > 0 {
		if err := q.checkBalance(ctx, charge); err != nil {
			return "", nil, err
		}
	}

	var attempt int64
	var reservationErr error
	reserve := func() error {
		if e := q.recheck(ctx, id, src); e != nil {
			reservationErr = fail(e.Error())
			return reservationErr
		}
		// Waiting for the submission slot, login or library may take minutes.
		if reservationErr = q.checkSpace(); reservationErr != nil {
			return reservationErr
		}
		attempt, reservationErr = q.reserveDownload(ctx, id, file.Size, charge, server, quote.Charge)
		return reservationErr
	}
	var raw string
	if staging != nil {
		err = staging.startServer(ctx, quote.Hash, reserve)
	} else {
		raw, err = q.provider.Download(ctx, quote.Hash, reserve)
	}
	if reservationErr != nil {
		return "", nil, reservationErr
	}
	submitted := attempt != 0 || server != nil && !server.Submitted.IsZero()
	if submitted {
		q.Webhooks.refreshBalance()
	}
	if err != nil {
		if errors.Is(err, errServerRequired) && !q.serverDownloads {
			return "", nil, fail("TwojLimit requires a server download; enable SERVER_DOWNLOADS_ENABLED")
		}
		if submitted {
			return "", nil, fail("transfer charge uncertain; check TwojLimit before retrying")
		}
		return "", nil, fail("TwojLimit could not resolve selected download")
	}
	if attempt != 0 {
		if _, err := q.store.db.Exec("UPDATE transfer_attempts SET accepted=1 WHERE id=?", attempt); err != nil {
			return "", nil, fail("could not record download acceptance; check TwojLimit before retrying")
		}
	}
	return raw, server, nil
}

// The submission gate protects the entire read, reconciliation and reservation.
// Only a second, separated reading may raise the spending estimate.
func (q *Queue) checkBalance(ctx context.Context, charge int64) error {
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
	if reading <= reported {
		// The estimate already includes our own submitted charges.
		reported, available = reading, min(available, reading)
		pending, confirmAt = 0, 0
	} else {
		now := q.now()
		if pending == 0 {
			pending, confirmAt = reading, now.Add(30*time.Second).Unix()
			if now.Nanosecond() != 0 {
				confirmAt++ // RetryAt has whole-second precision.
			}
		}
		pending = min(pending, reading)
		if now.Unix() >= confirmAt {
			available += pending - reported
			reported = pending
			pending, confirmAt = 0, 0
		}
	}
	_, err = q.store.db.ExecContext(ctx, `UPDATE transfer_balance SET reported=?,available=?,pending=?,confirm_at=? WHERE id=1`,
		reported, available, pending, confirmAt)
	if err != nil {
		return fail("could not reconcile TwojLimit transfer balance")
	}
	// Leave room for rounding in the provider's displayed standard balance.
	const margin = (gib + 99) / 100
	covers := func(balance int64) bool {
		return balance >= q.limits.Reserve && balance-q.limits.Reserve-margin >= charge
	}
	if covers(available) {
		return nil
	}
	if pending > reported && covers(available+(pending-reported)) {
		return &budgetPause{until: confirmAt, message: "waiting to confirm an increase in TwojLimit transfer balance"}
	}
	return fail("download would breach the minimum remaining transfer")
}

// Reserve only after waiting for the provider and its login. A retry starts
// with no attempt ID until its own reservation and both ledgers commit.
func (q *Queue) reserveDownload(ctx context.Context, id string, size, charge int64, server *ServerTransfer, quoted *int64) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s := q.store
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.Job(id)
	if err != nil || j.Status != "Downloading" || j.Archived || j.Server != nil {
		return 0, errInterrupted
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fail("could not reserve transfer budget")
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
		return 0, &budgetPause{until: cutoff.Unix(), message: rolloverMessage}
	}
	if err := reserveUTC(tx, now, size, q.dailyBytes); err != nil {
		return 0, err
	}
	// Record direct submissions even without GiB limits. A zero-byte entry
	// protects restart recovery without adding unpriced spending to the budget.
	if server == nil || (server.ID == "" && q.limits != (TransferLimits{})) {
		j.AttemptID, err = reserveTransfer(tx, id, charge, q.limits.Daily, now)
		if err != nil {
			return 0, err
		}
	}
	// The estimate must survive idle workers, failed responses and restarts.
	project := q.limits.Reserve > 0 && charge > 0
	if project {
		var remaining int64
		if err := tx.QueryRow("UPDATE transfer_balance SET available=available-? WHERE id=1 RETURNING available", charge).Scan(&remaining); err != nil {
			return 0, fail("could not reserve transfer balance")
		}
	}
	if server != nil {
		// Record intent before the POST even when no spending limits are configured.
		server.Submitted = now
		j.Server = server
	}
	if err := writeJob(tx, j); err != nil {
		return 0, fail("could not record transfer reservation")
	}
	if err := reservationStats(server, quoted).record(tx, now); err != nil {
		return 0, fail("could not record transfer statistics")
	}
	if err := tx.Commit(); err != nil {
		return 0, fail("could not commit transfer reservation")
	}
	// Recheck after a potentially slow commit.
	if !cutoff.IsZero() && !q.now().Add(apiTimeout).Before(cutoff) {
		if project {
			// No POST will be sent for this reservation.
			if _, err := s.db.Exec("UPDATE transfer_balance SET available=available+? WHERE id=1", charge); err != nil {
				return 0, fail("could not release transfer balance")
			}
		}
		if server != nil {
			j.Server = nil
			if err := writeJob(s.db, j); err != nil {
				return 0, fail("could not defer server download")
			}
		}
		return 0, &budgetPause{until: cutoff.Unix(), message: rolloverMessage}
	}
	return j.AttemptID, nil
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
		return 0, &budgetPause{until: nextMidnight(local).Unix(), message: "daily transfer limit reached; retrying at midnight in Warsaw"}
	}
	return result.LastInsertId()
}
