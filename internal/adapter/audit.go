package adapter

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// The spending ledger may omit server submissions without limits and never
// counts copy reuse. Keep an independent history, without changing its totals.
func initTransferAudit(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS transfer_audit(
 id INTEGER PRIMARY KEY AUTOINCREMENT, recorded INTEGER NOT NULL,
 job_id TEXT NOT NULL, part INTEGER NOT NULL, filename TEXT NOT NULL,
 size INTEGER NOT NULL, host TEXT NOT NULL, mode TEXT NOT NULL,
 quoted INTEGER, reserved INTEGER NOT NULL, outcome TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS audit_job ON transfer_audit(job_id,id);
 CREATE TABLE IF NOT EXISTS audit_files(
 file TEXT NOT NULL, audit_id INTEGER NOT NULL, PRIMARY KEY(file,audit_id)) WITHOUT ROWID;
 CREATE INDEX IF NOT EXISTS audit_owner ON audit_files(audit_id);
 CREATE TRIGGER IF NOT EXISTS clear_audit_files AFTER DELETE ON transfer_audit
 BEGIN DELETE FROM audit_files WHERE audit_id=OLD.id; END;
 PRAGMA user_version=12;`)
	return err
}

type reservation struct {
	auditID, attemptID int64
}

// A re-grab can refer to an archived job's purchase. Expiring that evidence
// and invalidating the old decision must commit together.
func pruneAudit(tx *sql.Tx, cutoff int64) error {
	const expired = "recorded<? AND job_id NOT IN (SELECT id FROM jobs WHERE archived=0)"
	jobs, err := scanJobs(tx.Query(`SELECT data FROM jobs WHERE archived=0 AND status IN ('Paused','Failed')
 AND EXISTS (SELECT 1 FROM json_each(CAST(jobs.data AS TEXT),'$.PriorAuditIDs') AS prior
 JOIN transfer_audit AS audit ON audit.id=prior.value WHERE `+expired+")", cutoff))
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if j.needsApproval() {
			j.ReviewRevision++
			if err := writeJob(tx, j); err != nil {
				return err
			}
		}
	}
	_, err = tx.Exec("DELETE FROM transfer_audit WHERE "+expired, cutoff)
	return err
}

func recordAttempt(tx *sql.Tx, now time.Time, j Job, file Source, server *ServerTransfer, quote *int64, reserved int64) (*reservation, error) {
	mode, outcome := "direct", "uncertain"
	if server != nil {
		mode = "server"
		if server.ID != "" {
			mode, outcome = "reuse", "reused"
		}
	}
	if quotedCost(quote) < 0 {
		quote = nil
	}
	host := file.primary().domain()
	if len(host) > 253 || !hostName.MatchString(host) {
		host = ""
	}
	r := &reservation{attemptID: j.AttemptID}
	err := tx.QueryRow(`INSERT INTO transfer_audit(recorded,job_id,part,filename,size,host,mode,quoted,reserved,outcome)
 VALUES(?,?,?,?,?,?,?,?,?,?) RETURNING id`, now.Unix(), j.ID, j.Volume+1, file.Filename, file.Size, host, mode, quote, reserved, outcome).Scan(&r.auditID)
	if err != nil {
		return nil, err
	}
	for _, key := range fileKeys(file) {
		if _, err := tx.Exec("INSERT INTO audit_files(file,audit_id) VALUES(?,?) ON CONFLICT DO NOTHING", key, r.auditID); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// An acknowledgement confirms only the reply, never the final account debit.
func (r *reservation) accept(s *Store, jobID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.Job(jobID)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id int64
	if r.attemptID != 0 {
		if err := tx.QueryRow("UPDATE transfer_attempts SET accepted=1 WHERE id=? AND job_id=? RETURNING id", r.attemptID, jobID).Scan(&id); err != nil {
			return err
		}
	}
	if err := tx.QueryRow("UPDATE transfer_audit SET outcome='accepted' WHERE id=? AND job_id=? AND outcome='uncertain' RETURNING id", r.auditID, jobID).Scan(&id); err != nil {
		return err
	}
	// A pause can publish a review while the provider reply is in flight.
	if j.needsApproval() {
		j.ReviewRevision++
		if err := writeJob(tx, j); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type transferAttempt struct {
	ID       int64     `json:"id"`
	Recorded time.Time `json:"recorded_at"`
	JobID    string    `json:"job_id"`
	Part     int       `json:"part"`
	Filename string    `json:"filename"`
	Size     int64     `json:"size_bytes"`
	Host     string    `json:"host"`
	Mode     string    `json:"mode"`
	Quoted   *int64    `json:"quoted_bytes"`
	Reserved int64     `json:"reserved_bytes"`
	Outcome  string    `json:"outcome"`
}

type attemptPage struct {
	Unavailable bool              `json:"unavailable,omitempty"`
	Attempts    []transferAttempt `json:"attempts"`
	Next        int64             `json:"next_before,omitempty"`
}

type attemptFilter struct {
	jobID  string
	part   int
	before int64
	limit  int
	file   *Source
}

func (s *Store) attempts(ctx context.Context, f attemptFilter) (attemptPage, error) {
	var page attemptPage
	query := `SELECT id,recorded,job_id,part,filename,size,host,mode,quoted,reserved,outcome
 FROM transfer_audit WHERE 1=1`
	var args []any
	if f.jobID != "" {
		query += " AND job_id=?"
		args = append(args, f.jobID)
	}
	if f.part != 0 {
		query += " AND part=?"
		args = append(args, f.part)
	}
	if f.before != 0 && f.file == nil {
		query += " AND id<?"
		args = append(args, f.before)
	}
	if f.file != nil {
		if !f.file.validFileIdentity() {
			return page, errUnknownRelease
		}
		keys := fileKeys(*f.file)
		query += " AND id IN (SELECT DISTINCT audit_id FROM audit_files WHERE file IN (?" + strings.Repeat(",?", len(keys)-1) + ")"
		for _, k := range keys {
			args = append(args, k)
		}
		if f.before != 0 {
			query += " AND audit_id<?"
			args = append(args, f.before)
		}
		query += " ORDER BY audit_id DESC LIMIT ?)"
		args = append(args, f.limit+1)
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY id DESC LIMIT ?", append(args, f.limit+1)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	page.Attempts = []transferAttempt{}
	for rows.Next() {
		if len(page.Attempts) == f.limit {
			page.Next = page.Attempts[f.limit-1].ID
			break
		}
		var a transferAttempt
		var recorded int64
		if err := rows.Scan(&a.ID, &recorded, &a.JobID, &a.Part, &a.Filename, &a.Size, &a.Host, &a.Mode, &a.Quoted, &a.Reserved, &a.Outcome); err != nil {
			return attemptPage{}, err
		}
		a.Recorded = time.Unix(recorded, 0).UTC()
		page.Attempts = append(page.Attempts, a)
	}
	return page, rows.Err()
}
