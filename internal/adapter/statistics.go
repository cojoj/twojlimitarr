package adapter

import (
	"context"
	"database/sql"
	"log"
	"math"
	"time"
)

type transferTotals struct {
	Direct         int64 `json:"direct_reservations"`
	Server         int64 `json:"server_reservations"`
	Reused         int64 `json:"server_copies_reused"`
	Unpriced       int64 `json:"unpriced_reservations"`
	Quoted         int64 `json:"quoted_bytes"`
	Completed      int64 `json:"completed_jobs"`
	CompletedBytes int64 `json:"completed_bytes"`
	Failed         int64 `json:"failed_attempts"`
	BytesAtLimit   bool  `json:"bytes_at_limit,omitempty"`
}

// Quotes are useful even when spending limits are off. A stored copy
// can carry its original quote despite requiring no new submission.
func reservationStats(server *ServerTransfer, quoted *int64) transferTotals {
	var t transferTotals
	switch {
	case server == nil:
		t.Direct = 1
	case server.ID != "":
		return transferTotals{Reused: 1}
	default:
		t.Server = 1
	}
	if quoted == nil || *quoted < 0 {
		t.Unpriced = 1
	} else {
		t.Quoted = *quoted
	}
	return t
}

func (t transferTotals) record(tx *sql.Tx, now time.Time) error {
	// SQLite promotes overflowing sums to REAL. Cap before adding so
	// reports keep integer precision even for extreme upstream quotes.
	_, err := tx.Exec(`INSERT INTO transfer_stats
		(day,direct,server,reused,unpriced,quoted,completed,completed_bytes,failed)
		VALUES(?,?,?,?,?,?,?,?,?)
		ON CONFLICT(day) DO UPDATE SET
		direct=direct+excluded.direct, server=server+excluded.server, reused=reused+excluded.reused,
		unpriced=unpriced+excluded.unpriced, quoted=min(quoted,?10-excluded.quoted)+excluded.quoted,
		completed=completed+excluded.completed,
		completed_bytes=min(completed_bytes,?10-excluded.completed_bytes)+excluded.completed_bytes,
		failed=failed+excluded.failed`, now.In(warsaw).Format(time.DateOnly), t.Direct, t.Server, t.Reused,
		t.Unpriced, t.Quoted, t.Completed, t.CompletedBytes, t.Failed, math.MaxInt64)
	return err
}

// Commit the outcome once with the job. A retry or history removal must
// neither erase the earlier outcome nor count a completion twice.
func (s *Store) saveTransition(previous string, j Job) error {
	failed := j.Status == "Failed" && (previous == "Downloading" || previous == "Queued")
	completed := j.Status == "Completed" && previous == "Downloading"
	if !completed && !failed {
		return writeJob(s.db, j)
	}
	if err := s.saveOutcome(j); err != nil {
		// The provider request may already have succeeded. Persist the outcome
		// even when its counter cannot be written, including during recovery.
		log.Printf("job %s could not save transfer statistics, retrying job state alone", j.ID)
		return writeJob(s.db, j)
	}
	return nil
}

func (s *Store) saveOutcome(j Job) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := writeJob(tx, j); err != nil {
		return err
	}
	delta := transferTotals{Failed: 1}
	if j.Status == "Completed" {
		delta = transferTotals{Completed: 1, CompletedBytes: j.Size}
	}
	if err := delta.record(tx, time.Now()); err != nil {
		return err
	}
	return tx.Commit()
}

type transferDay struct {
	Date string `json:"date"`
	transferTotals
}

type dailyBudget struct {
	Basis     string    `json:"basis"`
	Limit     int64     `json:"limit_bytes"`
	Used      int64     `json:"used_bytes"`
	Remaining int64     `json:"remaining_bytes"`
	Reset     time.Time `json:"resets_at"`
}

type transferReport struct {
	Timezone       string         `json:"timezone"`
	From           string         `json:"from"`
	Through        string         `json:"through"`
	Daily          []transferDay  `json:"daily"`
	Totals         transferTotals `json:"totals"`
	Budget         *dailyBudget   `json:"daily_budget"`
	Reserve        int64          `json:"minimum_balance_bytes"`
	Estimated      *int64         `json:"estimated_balance_bytes"`
	ReviewRequired bool           `json:"settlement_review_required"`
}

func (q *Queue) transferReport(ctx context.Context, days int) (transferReport, error) {
	var report transferReport
	tx, err := q.store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return report, err
	}
	defer tx.Rollback()
	now := q.now().In(warsaw)
	report.Timezone = warsaw.String()
	report.From = now.AddDate(0, 0, 1-days).Format(time.DateOnly)
	report.Through = now.Format(time.DateOnly)
	report.Daily = []transferDay{}
	rows, err := tx.QueryContext(ctx, `SELECT day,direct,server,reused,unpriced,cast(quoted AS INTEGER),
		completed,cast(completed_bytes AS INTEGER),failed
		FROM transfer_stats WHERE day BETWEEN ? AND ? ORDER BY day`, report.From, report.Through)
	if err != nil {
		return report, err
	}
	defer rows.Close()
	for rows.Next() {
		var d transferDay
		if err := rows.Scan(&d.Date, &d.Direct, &d.Server, &d.Reused, &d.Unpriced, &d.Quoted, &d.Completed, &d.CompletedBytes, &d.Failed); err != nil {
			return report, err
		}
		d.BytesAtLimit = d.Quoted == math.MaxInt64 || d.CompletedBytes == math.MaxInt64
		report.Daily = append(report.Daily, d)
		t := &report.Totals
		t.Direct += d.Direct
		t.Server += d.Server
		t.Reused += d.Reused
		t.Unpriced += d.Unpriced
		t.Quoted += min(d.Quoted, math.MaxInt64-t.Quoted)
		t.Completed += d.Completed
		t.CompletedBytes += min(d.CompletedBytes, math.MaxInt64-t.CompletedBytes)
		t.Failed += d.Failed
	}
	if err := rows.Err(); err != nil {
		return report, err
	}
	report.Totals.BytesAtLimit = report.Totals.Quoted == math.MaxInt64 || report.Totals.CompletedBytes == math.MaxInt64

	// Read the actual spending ledgers, including pre-upgrade reservations.
	report.Reserve = q.limits.Reserve
	if report.Reserve > 0 {
		if err := tx.QueryRowContext(ctx, `SELECT needs_review, CASE WHEN NOT needs_review THEN available END
			FROM transfer_balance JOIN reserve_guard USING(id) WHERE id=1`).Scan(&report.ReviewRequired, &report.Estimated); err != nil {
			return report, err
		}
	}
	if q.limits.Daily > 0 || q.dailyBytes > 0 {
		b := &dailyBudget{Basis: "quoted_bytes", Limit: q.limits.Daily}
		query := "SELECT coalesce(sum(bytes),0) FROM transfer_attempts WHERE day=?"
		if q.limits.Daily == 0 {
			now = now.UTC()
			b.Basis, b.Limit = "file_bytes", q.dailyBytes
			query = "SELECT coalesce(sum(used),0) FROM budget WHERE day=?"
		}
		if err := tx.QueryRowContext(ctx, query, now.Format(time.DateOnly)).Scan(&b.Used); err != nil {
			return report, err
		}
		b.Remaining = max(0, b.Limit-b.Used)
		b.Reset = nextMidnight(now)
		report.Budget = b
	}
	return report, nil
}
