package adapter

import (
	"database/sql"
	"errors"
	"time"
)

// A slow commit can miss the submission cutoff. Store.mu spans both
// transactions, so only this reservation can have changed these values.
type reservationSnapshot struct {
	guard     bool
	available sql.NullInt64
	confirmAt int64
	used      sql.NullInt64
	totals    transferTotals
	hasStats  bool
	files     []retryRecord
}

type retryRecord struct {
	key, owner string
	cost       int64
	free       bool
}

func (b *reservationSnapshot) capture(tx *sql.Tx, now time.Time, file Source) error {
	err := tx.QueryRow(`SELECT needs_review,available,confirm_at,(SELECT used FROM budget WHERE day=?)
 FROM reserve_guard JOIN transfer_balance USING(id) WHERE id=1`, now.UTC().Format(time.DateOnly)).Scan(&b.guard, &b.available, &b.confirmAt, &b.used)
	if err != nil {
		return err
	}
	t := &b.totals
	err = tx.QueryRow("SELECT direct,server,reused,unpriced,quoted FROM transfer_stats WHERE day=?", now.In(warsaw).Format(time.DateOnly)).Scan(&t.Direct, &t.Server, &t.Reused, &t.Unpriced, &t.Quoted)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	b.hasStats = err == nil
	for _, key := range fileKeys(file) {
		row := retryRecord{key: key}
		err := tx.QueryRow("SELECT job_id,cost,free FROM retry_files WHERE file=?", key).Scan(&row.owner, &row.cost, &row.free)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		b.files = append(b.files, row)
	}
	return nil
}

// Only undo a reservation known to have stopped before the provider call.
// A crash or failed rollback leaves the conservative reservation in place.
func (b reservationSnapshot) restore(s *Store, j Job, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if j.AttemptID != 0 {
		if _, err = tx.Exec("DELETE FROM transfer_attempts WHERE id=? AND job_id=?", j.AttemptID, j.ID); err != nil {
			return err
		}
	}
	for _, row := range b.files {
		if row.owner == "" {
			_, err = tx.Exec("DELETE FROM retry_files WHERE file=?", row.key)
		} else {
			_, err = tx.Exec("UPDATE retry_files SET job_id=?,cost=?,free=? WHERE file=?", row.owner, row.cost, row.free, row.key)
		}
		if err != nil {
			return err
		}
	}
	day := now.UTC().Format(time.DateOnly)
	if b.used.Valid {
		_, err = tx.Exec("UPDATE budget SET used=? WHERE day=?", b.used, day)
	} else {
		_, err = tx.Exec("DELETE FROM budget WHERE day=?", day)
	}
	if err != nil {
		return err
	}
	day = now.In(warsaw).Format(time.DateOnly)
	if b.hasStats {
		t := b.totals
		_, err = tx.Exec("UPDATE transfer_stats SET direct=?,server=?,reused=?,unpriced=?,quoted=? WHERE day=?", t.Direct, t.Server, t.Reused, t.Unpriced, t.Quoted, day)
	} else {
		_, err = tx.Exec("DELETE FROM transfer_stats WHERE day=?", day)
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE reserve_guard SET needs_review=? WHERE id=1", b.guard); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE transfer_balance SET available=?,confirm_at=? WHERE id=1", b.available, b.confirmAt); err != nil {
		return err
	}
	if j.Server != nil {
		j.PendingCopyID = j.Server.ID
		j.Server = nil
	}
	j.AttemptID = 0
	if err := writeJob(tx, j); err != nil {
		return err
	}
	return tx.Commit()
}
