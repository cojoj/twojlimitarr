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

type dailyPause struct {
	until    int64
	rollover bool
}

func (p *dailyPause) Error() string {
	if p.rollover {
		return "waiting for the next budget day before requesting a download"
	}
	return "daily transfer limit reached; retrying at midnight in Warsaw"
}

func nextMidnight(local time.Time) time.Time {
	return time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, local.Location())
}

func (q *Queue) resolve(ctx context.Context, id string, src *Source, allowFallback bool) (string, error) {
	quote, err := q.provider.Check(ctx, *src)
	if allowFallback && errors.Is(err, errFileUnavailable) && len(src.Mirrors) > 0 {
		*src, quote, err = q.checkMirrors(ctx, id, *src)
		if errors.Is(err, errFileUnavailable) {
			return "", fail("TwojLimit rejected all matching hosts")
		}
	}
	if err != nil {
		return "", fail("TwojLimit could not check selected download")
	}
	var server *ServerTransfer
	var staging serverProvider
	if quote.Server && q.serverDownloads {
		staging, server, err = q.prepareServer(ctx, *src)
		if err != nil {
			return "", err
		}
		if server.ID != "" {
			// A stored copy needs no new charge, but still counts against a local byte cap.
			if _, err := q.reserveDownload(ctx, id, src.Size, 0, server); err != nil {
				return "", err
			}
			return q.waitForServer(ctx, id, src, server)
		}
	}
	var charge int64
	if q.limits != (TransferLimits{}) {
		if quote.Charge == nil || *quote.Charge < 0 {
			return "", fail("TwojLimit did not provide a valid transfer cost")
		}
		charge = *quote.Charge
		if q.limits.Daily > 0 && charge > q.limits.Daily {
			return "", fail("file exceeds the entire daily transfer limit")
		}
		if q.limits.Reserve > 0 && charge > 0 {
			balance, err := q.Webhooks.readBalance(ctx, q.provider)
			if err != nil {
				return "", fail("could not verify TwojLimit transfer balance")
			}
			// Leave room for rounding in the provider's displayed standard balance.
			const margin = (gib + 99) / 100
			if balance < q.limits.Reserve || balance-q.limits.Reserve-margin < charge {
				return "", fail("download would breach the minimum remaining transfer")
			}
		}
	}

	var attempt int64
	var reservationErr error
	reserve := func() error {
		if src.SeriesID != 0 || src.MovieID != 0 || q.unmatchedMovie(*src) {
			if e := q.recheck(ctx, id, src); e != nil {
				reservationErr = fail(e.Error())
				return reservationErr
			}
		}
		attempt, reservationErr = q.reserveDownload(ctx, id, src.Size, charge, server)
		return reservationErr
	}
	var raw string
	if staging != nil {
		err = staging.startServer(ctx, quote.Hash, reserve)
	} else {
		raw, err = q.provider.Download(ctx, quote.Hash, reserve)
	}
	if reservationErr != nil {
		return "", reservationErr
	}
	submitted := attempt != 0 || server != nil && !server.Submitted.IsZero()
	if submitted {
		q.Webhooks.refreshBalance()
	}
	if err != nil {
		if errors.Is(err, errServerRequired) && !q.serverDownloads {
			return "", fail("TwojLimit requires a server download; enable SERVER_DOWNLOADS_ENABLED")
		}
		if submitted {
			return "", fail("transfer charge uncertain; check TwojLimit before retrying")
		}
		return "", fail("TwojLimit could not resolve selected download")
	}
	if attempt != 0 {
		if _, err := q.store.db.Exec("UPDATE transfer_attempts SET accepted=1 WHERE id=?", attempt); err != nil {
			return "", fail("could not record download acceptance; check TwojLimit before retrying")
		}
	}
	if server != nil {
		return q.waitForServer(ctx, id, src, server)
	}
	return raw, nil
}

// Reserve only after waiting for the provider and its login. A retry starts
// with no attempt ID until its own reservation and both ledgers commit.
func (q *Queue) reserveDownload(ctx context.Context, id string, size, charge int64, server *ServerTransfer) (int64, error) {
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
		return 0, &dailyPause{until: cutoff.Unix(), rollover: true}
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
	if server != nil {
		// Record intent before the POST even when no spending limits are configured.
		server.Submitted = now
		j.Server = server
	}
	if err := writeJob(tx, j); err != nil {
		return 0, fail("could not record transfer reservation")
	}
	if err := tx.Commit(); err != nil {
		return 0, fail("could not commit transfer reservation")
	}
	// Recheck after a potentially slow commit.
	if !cutoff.IsZero() && !q.now().Add(apiTimeout).Before(cutoff) {
		if server != nil {
			j.Server = nil
			if err := writeJob(s.db, j); err != nil {
				return 0, fail("could not defer server download")
			}
		}
		return 0, &dailyPause{until: cutoff.Unix(), rollover: true}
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
		return 0, &dailyPause{until: nextMidnight(local).Unix()}
	}
	return result.LastInsertId()
}
