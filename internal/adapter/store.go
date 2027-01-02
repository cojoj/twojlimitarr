package adapter

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)

const (
	errInvalidJobID     clientError = "invalid job identifier"
	errInvalidReleaseID clientError = "invalid release identifier"
	errUnknownRelease   clientError = "release is unknown; search again"
)

type Store struct {
	db         *sql.DB
	signingKey []byte
	mu         sync.Mutex
	lockFile   *os.File
	closeOnce  sync.Once
	closeError error
	recoveries []string
}

// Maintenance commands share the service lock and schema checks without
// running migrations or recovering interrupted downloads.
func openState(path string, create bool) (*Store, int, error) {
	lockFile, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, 0, err
	}
	if err = unix.Flock(int(lockFile.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lockFile.Close()
		return nil, 0, errors.New("another adapter owns this state database")
	}
	keepLock := false
	defer func() {
		if !keepLock {
			lockFile.Close()
		}
	}()
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return nil, 0, err
	}
	f.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, 0, err
	}
	db.SetMaxOpenConns(1)
	fail := func(e error) (*Store, int, error) { db.Close(); return nil, 0, e }
	var app, version, count int
	if err = db.QueryRow("PRAGMA application_id").Scan(&app); err != nil {
		return fail(err)
	}
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return fail(err)
	}
	if err = db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table'").Scan(&count); err != nil {
		return fail(err)
	}
	if ((!create || count > 0) && app != 1414285127) || version > 12 {
		return fail(errors.New("state database belongs to another application or schema; use a new Go state path"))
	}
	keepLock = true
	return &Store{db: db, lockFile: lockFile}, version, nil
}

func OpenStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	s, version, err := openState(path, true)
	if err != nil {
		return nil, err
	}
	fail := func(e error) (*Store, error) { s.Close(); return nil, e }
	_, err = s.db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; PRAGMA application_id=1414285127; PRAGMA secure_delete=ON;
 CREATE TABLE IF NOT EXISTS sources(id TEXT PRIMARY KEY,data TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS jobs(id TEXT PRIMARY KEY,episode_key TEXT NOT NULL,status TEXT NOT NULL,archived INTEGER NOT NULL,data TEXT NOT NULL);
 CREATE UNIQUE INDEX IF NOT EXISTS one_episode ON jobs(episode_key) WHERE archived=0;
 CREATE TABLE IF NOT EXISTS releases(id TEXT PRIMARY KEY,first_seen INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS tvmaze_titles(season INTEGER NOT NULL,title TEXT NOT NULL,tvdb INTEGER NOT NULL,seen INTEGER NOT NULL,PRIMARY KEY(season,title,tvdb));
 CREATE TABLE IF NOT EXISTS checks(episode_key TEXT PRIMARY KEY,checked INTEGER NOT NULL);`)
	if err != nil {
		return fail(err)
	}
	jobs, err := s.Jobs()
	if err != nil {
		return fail(err)
	}
	if err = s.initSecurity(version, jobs); err != nil {
		return fail(err)
	}
	for _, j := range jobs {
		if j.Status == "Downloading" {
			if err = s.recoverDownload(&j, true); err != nil {
				return fail(err)
			}
			if err = s.saveTransition("Downloading", j); err != nil {
				return fail(err)
			}
		}
		if j.RecoveryPending {
			s.recoveries = append(s.recoveries, j.ID)
		}
	}
	return s, nil
}
func (s *Store) recoverDownload(j *Job, notify bool) error {
	// A server job can resume by polling without making another paid request.
	if j.Server != nil || j.AttemptID == 0 {
		j.Status = "Queued"
		return nil
	}
	var accepted int
	err := s.db.QueryRow("SELECT accepted FROM transfer_attempts WHERE id=? AND job_id=?", j.AttemptID, j.ID).Scan(&accepted)
	if err != nil {
		return err
	}
	j.interruptedPurchase()
	j.Status = "Failed"
	j.RecoveryPending = notify
	j.Error = "transfer charge uncertain; check TwojLimit before retrying"
	if accepted != 0 {
		j.Error = "download interrupted after acceptance; check TwojLimit before retrying"
	}
	return nil
}

// Claim only new interruptions after startup succeeds. Historical failures
// must not generate another alert on every restart.
func (s *Store) NotifyRecovered(h *Webhooks) error {
	for _, id := range s.recoveries {
		var recovered Job
		if err := s.Mutate(id, func(j *Job) error {
			if j.RecoveryPending && j.Status == "Failed" && !j.Archived {
				recovered = *j
			}
			j.RecoveryPending = false
			return nil
		}); err != nil {
			return err
		}
		if recovered.ID != "" {
			h.reviewRequired(recovered)
			h.notify(webhookEvent{Event: "download.failed", JobID: id, Message: "Download interrupted. Check TwojLimit before retrying."})
		}
	}
	s.recoveries = nil
	return nil
}

func (s *Store) Close() error {
	s.closeOnce.Do(func() { s.closeError = s.db.Close(); _ = s.lockFile.Close() })
	return s.closeError
}
func (s *Store) SaveSource(v Source) (Source, error) {
	v.ID = ""
	v.Published = time.Time{}
	b, e := json.Marshal(v)
	if e != nil {
		return v, e
	}
	h := sha256.Sum256(b)
	v.ID = hex.EncodeToString(h[:])
	b, _ = json.Marshal(v)
	_, e = s.db.Exec("INSERT INTO sources(id,data,seen) VALUES(?,?,unixepoch()) ON CONFLICT(id) DO UPDATE SET seen=unixepoch() WHERE seen<unixepoch()-59", v.ID, b)
	return v, e
}
func (s *Store) Source(id string) (Source, error) {
	var v Source
	var b []byte
	if !sourceIDPattern.MatchString(id) {
		return v, errInvalidReleaseID
	}
	e := s.db.QueryRow("SELECT data FROM sources WHERE id=?", id).Scan(&b)
	if e != nil {
		return v, errUnknownRelease
	}
	e = json.Unmarshal(b, &v)
	return v, e
}
func (s *Store) Job(id string) (Job, error) {
	var j Job
	var b []byte
	if !jobIDPattern.MatchString(id) {
		return j, errInvalidJobID
	}
	if e := s.db.QueryRow("SELECT data FROM jobs WHERE id=?", id).Scan(&b); e != nil {
		return j, clientError("unknown job")
	}
	e := json.Unmarshal(b, &j)
	return j, e
}

func (s *Store) Jobs() ([]Job, error) {
	return s.readJobs("SELECT data FROM jobs ORDER BY rowid")
}

// Completed jobs still claim their library entries until removed after import.
func (s *Store) unarchivedJobs() ([]Job, error) {
	return s.readJobs("SELECT data FROM jobs WHERE archived=0 ORDER BY rowid")
}

func (s *Store) queueJobs() ([]Job, error) {
	return s.readJobs("SELECT data FROM jobs WHERE archived=0 AND status!='Completed' ORDER BY rowid")
}

func (s *Store) historyJobs() ([]Job, error) {
	return s.readJobs(`SELECT data FROM jobs
		WHERE (archived=0 AND status='Completed') OR (archived=1 AND status='Failed')
		ORDER BY rowid`)
}

func (s *Store) readJobs(query string) ([]Job, error) {
	return scanJobs(s.db.Query(query))
}

func scanJobs(rows *sql.Rows, e error) ([]Job, error) {
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		var b []byte
		var j Job
		if e = rows.Scan(&b); e != nil {
			return nil, e
		}
		if e = json.Unmarshal(b, &j); e != nil {
			return nil, e
		}
		out = append(out, j)
	}
	return out, rows.Err()
}
func (s *Store) Add(v Source, paused bool, category string) (string, error) {
	return s.add(v, paused, category, 0, nil, 0, nil)
}

// Keep newly learned aliases on the job. The source is immutable because
// its ID is also used by signed tickets and restart recovery.
func rememberTitles(db sqlWriter, j *Job, titles []string) error {
	merged := slices.Concat(j.SeasonTitles, titles)
	slices.Sort(merged)
	merged = slices.Compact(merged)
	if slices.Equal(merged, j.SeasonTitles) {
		return nil
	}
	j.SeasonTitles = merged
	return writeJob(db, *j)
}

func (s *Store) claimedSource(j Job) (Source, error) {
	src, err := s.Source(j.SourceID)
	if len(j.SeasonTitles) > 0 {
		src.SeasonTitles = j.SeasonTitles
	}
	return src, err
}

var errQuoteRequired = errors.New("new review requires a transfer quote")

func (s *Store) add(v Source, paused bool, category string, limit int64, index tvIndex, recoveryTime int64, hooks *Webhooks) (string, error) {
	if v.SeriesID > 0 {
		v.SeasonTitles = index.seasonTitles(v.SeriesID, v.Season, v.SeasonTitles)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if v.TVDB > 0 {
		if err := s.includeMazeTitles(&v); err != nil {
			return "", errSonarrCheck
		}
	}
	claimErr := s.checkMazeClaim(v)
	if claimErr != nil && !v.genericEpisode() {
		return "", claimErr
	}
	cat := category
	if cat == "" {
		cat = categoryDirectory(v.CategoryID())
	}
	if !validDownloadCategory(cat) {
		return "", errDownloadCategory
	}
	unavailable, err := s.unavailableFiles(recoveryTime)
	if err != nil {
		return "", err
	}
	if unavailable.contains(v) {
		return "", errRecentlyUnavailable
	}
	var recoveryID string
	if recoveryTime != 0 {
		recoveryID = v.recoveryID(category)
	}
	existing, active, err := s.findDuplicate(v, index, cat, recoveryID, recoveryTime != 0, claimErr)
	if err != nil {
		return "", err
	}
	if existing.ID != "" {
		if v.SeasonPack {
			if err := rememberTitles(s.db, &existing, v.SeasonTitles); err != nil {
				return "", err
			}
		}
		return existing.ID, nil
	}
	if claimErr != nil {
		return "", claimErr
	}
	if limit > 0 && active >= limit {
		return "", clientError("queue limit reached")
	}
	if v.reviewKind() != "" && v.transferCosts == nil {
		return "", errQuoteRequired
	}
	// Retention may have run between request validation and admission.
	if _, err = s.Source(v.ID); err != nil {
		return "", err
	}
	key := v.claimKey()
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	id := "SABnzbd_nzo_" + hex.EncodeToString(b)
	status := "Queued"
	kind := v.reviewKind()
	review := kind != ""
	if paused || review {
		status = "Paused"
	}
	j := Job{Category: cat, ID: id, SourceID: v.ID, EpisodeKey: key, Name: v.jobName(), Size: v.Size, Status: status, Created: time.Now()}
	// A manual single-file preview caps the worker's existing price check.
	if !review && len(v.Parts) == 0 && len(v.transferCosts) == 1 {
		j.lowerCeiling(0, 1, v.transferCosts[0])
	}
	j.TitleReview = review
	j.ReviewEpisodes = v.reviewEpisodes
	if v.correctedEpisode() {
		j.CorrectionFrom = v.Filename
	}
	if review {
		if err := priorPurchases(s.db, &j, v); err != nil {
			return "", err
		}
		if len(v.transferCosts) != max(1, len(v.Parts)) {
			return "", errReview
		}
		ceilings := slices.Clone(v.transferCosts)
		for i, old := range j.TransferCosts {
			if old >= 0 && ceilings[i] > old {
				if j.PreviousCosts == nil {
					j.PreviousCosts = j.TransferCosts
					j.RetryReason, j.RetryVolume = "price_changed", i
				}
				ceilings[i] = old
			}
		}
		j.ReviewKind, j.ReviewRevision, j.TransferCosts = kind, 1, ceilings
		j.MirrorLookup = v.reviewMirrors
		j.QuotedHost = v.quotedHost
		if !j.validReview(v) || !j.quoted(v) {
			return "", errReview
		}
	}
	j.RecoverySourceID = recoveryID
	j.SeasonTitles = v.SeasonTitles
	data, _ := json.Marshal(j)
	if _, e := s.db.Exec("INSERT INTO jobs(id,episode_key,status,archived,data) VALUES(?,?,?,?,?)", id, key, status, 0, data); e != nil {
		return "", e
	}
	hooks.reviewRequired(j)
	log.Printf("job %s %s", id, strings.ToLower(status))
	return id, nil
}

// Include completed jobs awaiting import. The left join makes missing sources
// visible so admission stops if an existing claim cannot be checked.
const jobSources = `SELECT sources.data, jobs.data FROM jobs
 LEFT JOIN sources ON sources.id=json_extract(CAST(jobs.data AS TEXT),'$.SourceID')`
const activeClaims = jobSources + " WHERE jobs.archived=0"

func scanClaim(rows interface{ Scan(...any) error }) (Job, Source, error) {
	var data, jobData []byte
	var src Source
	var job Job
	if err := rows.Scan(&data, &jobData); err != nil {
		return job, src, err
	}
	if err := json.Unmarshal(jobData, &job); err != nil {
		return job, src, err
	}
	if !sourceIDPattern.MatchString(job.SourceID) {
		return job, src, errInvalidReleaseID
	}
	if data == nil {
		return job, src, errUnknownRelease
	}
	if err := json.Unmarshal(data, &src); err != nil {
		return job, src, err
	}
	if len(job.SeasonTitles) > 0 {
		src.SeasonTitles = job.SeasonTitles
	}
	return job, src, nil
}

// Called under the store lock. Close the read cursor before updating aliases
// or inserting a job because the store uses one SQLite connection.
func (s *Store) findDuplicate(v Source, index tvIndex, cat, recoveryID string, recovery bool, claimErr error) (Job, int64, error) {
	rows, err := s.db.Query(activeClaims + " ORDER BY jobs.rowid")
	if err != nil {
		return Job{}, 0, err
	}
	defer rows.Close()
	var active int64
	key := v.claimKey()
	for rows.Next() {
		job, previous, err := scanClaim(rows)
		if err != nil {
			return Job{}, 0, err
		}
		if job.Status != "Completed" {
			active++
		}
		if index.seasonOverlap(previous, v) {
			if previous.SeasonPack && v.SeasonPack && previous.SeriesID == v.SeriesID &&
				previous.TVDB == v.TVDB && slices.Equal(previous.Parts, v.Parts) {
				if !previous.sameMazeClaim(v) || (previous.Variant != nil || v.Variant != nil) && previous.ID != v.ID ||
					(job.ReviewKind == reviewMaze || job.ReviewEpisodes != nil) && !slices.Equal(job.ReviewEpisodes, v.reviewEpisodes) {
					return Job{}, 0, errGrabConflict
				}
				return job, active, nil
			}
			return Job{}, 0, errSeasonOverlap
		}
		// A prior download for the same title cannot stand in for the
		// replacement that Arr selected, even if it is still in history.
		shared := previous.sharesFile(v)
		sameKey := previous.claimKey() == key
		overlap := index.episodeOverlap(previous, v)
		if !shared && !sameKey && !overlap {
			continue
		}
		if (previous.reviewKind() != "" || v.reviewKind() != "") && previous.ID != v.ID {
			return Job{}, 0, errGrabConflict
		}
		if sameKey && previous.SonarrEpisodeID > 0 && v.SonarrEpisodeID > 0 && previous.SonarrEpisodeID != v.SonarrEpisodeID {
			return Job{}, 0, errGrabConflict
		}
		if !previous.sameMazeClaim(v) || previous.VerifiedEpisode != v.VerifiedEpisode {
			return Job{}, 0, errGrabConflict
		}
		if v.isUpgrade() || previous.isUpgrade() {
			if previous.Upgrade != v.Upgrade || previous.releaseKey() != v.releaseKey() || job.DownloadCategory() != cat {
				return Job{}, 0, errUpgradeConflict
			}
		}
		// An old local key or a generic job blocks another purchase but
		// cannot stand in for the new Sonarr grab.
		reuseManaged := shared && v.SeriesID == 0 && previous.SeriesID > 0
		if overlap && !reuseManaged && (!sameKey || previous.SeriesID != v.SeriesID) {
			return Job{}, 0, errGrabConflict
		}
		if shared && previous.TVDB > 0 && v.TVDB > 0 && previous.TVDB != v.TVDB {
			return Job{}, 0, errGrabConflict
		}
		// Arr attributes a failure to the release it grabbed under this ID.
		// A second release or a wildcard grab must not inherit that failure.
		if recovery && job.RecoverySourceID != recoveryID {
			return Job{}, 0, errGrabConflict
		}
		if claimErr != nil {
			return Job{}, 0, claimErr
		}
		if previous.SeasonPack || v.SeasonPack {
			return Job{}, 0, errSeasonOverlap
		}
		if shared && !slices.Equal(previous.Parts, v.Parts) {
			return Job{}, 0, clientError("archive volumes overlap another download")
		}
		return job, active, nil
	}
	return Job{}, active, rows.Err()
}

func (s *Store) hasTVClaims(ctx context.Context, includeSingles bool) (bool, error) {
	var active bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE archived=0 AND
 (episode_key LIKE 'season:%' OR (? AND (episode_key LIKE 'episode:%' OR episode_key GLOB '[0-9]*'))))`, includeSingles).Scan(&active)
	return active, err
}

// The snapshot comes from Sonarr before taking the store lock. Never let
// an uncertain match clear an earlier claim on a title.
func (s *Store) recheckTVClaim(id string, src Source, index tvIndex) error {
	if src.SeriesID > 0 {
		src.SeasonTitles = index.seasonTitles(src.SeriesID, src.Season, src.SeasonTitles)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.Job(id)
	if err != nil || j.Archived || j.SourceID != src.ID || j.Status != "Downloading" {
		return errInterrupted
	}
	if err := s.checkMazeClaim(src); err != nil {
		return err
	}
	return s.checkTVClaimLocked(&j, src, index)
}

func (s *Store) checkTVClaimLocked(j *Job, src Source, index tvIndex) error {
	if src.SeriesID > 0 {
		if src.TVDB > 0 {
			if err := s.includeMazeTitles(&src); err != nil {
				return errSonarrCheck
			}
		}
		if err := rememberTitles(s.db, j, src.SeasonTitles); err != nil {
			return errSonarrCheck
		}
		src.SeasonTitles = j.SeasonTitles
	}
	// Check completed jobs awaiting import too. Read the active sources in
	// one query so the reservation never needs a database round trip per job.
	rows, err := s.db.Query(activeClaims+` AND jobs.id<>? AND jobs.episode_key NOT LIKE 'movie:%'`, j.ID)
	if err != nil {
		return errSonarrCheck
	}
	defer rows.Close()
	for rows.Next() {
		_, other, err := scanClaim(rows)
		if err != nil {
			return errSonarrCheck
		}
		if index.seasonOverlap(src, other) {
			return errSeasonOverlap
		}
		if index.episodeOverlap(src, other) {
			return errGrabConflict
		}
	}
	if rows.Err() != nil {
		return errSonarrCheck
	}
	return nil
}

func (s *Store) Mutate(id string, fn func(*Job) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, e := s.Job(id)
	if e != nil {
		return e
	}
	previous := j.Status
	previousCosts := j.PreviousCosts
	if e = fn(&j); e != nil {
		return e
	}
	if j.Status == "Deleted" && previous != "Completed" && j.hasCopyEvidence() {
		return s.saveWithCopyEvidence(j, j.PreviousCosts)
	}
	// Approval only authorizes this job. Preserve the free-copy ceiling
	// for a future grab until the actual reservation replaces it.
	if j.Status == "Queued" && j.PreviousCosts == nil && slices.Contains(previousCosts, int64(0)) {
		return s.saveWithCopyEvidence(j, previousCosts)
	}
	return s.saveTransition(previous, j)
}

type sqlWriter interface {
	Exec(string, ...any) (sql.Result, error)
}

func writeJob(db sqlWriter, j Job) error {
	b, e := json.Marshal(j)
	if e != nil {
		return e
	}
	_, e = db.Exec("UPDATE jobs SET episode_key=?,status=?,archived=?,data=?,updated=unixepoch() WHERE id=?", j.EpisodeKey, j.Status, j.Archived, b, j.ID)
	return e
}

type pendingJobs struct {
	keys  map[string]bool
	packs []Source
}

func (p pendingJobs) covers(src Source) bool {
	if p.keys[src.claimKey()] {
		return true
	}
	if src.SeriesID > 0 {
		for _, pack := range p.packs {
			if pack.overlapsSeason(src, nil) {
				return true
			}
		}
	}
	return false
}

func (s *Store) Pending() (pendingJobs, error) {
	jobs, e := s.unarchivedJobs()
	out := pendingJobs{keys: make(map[string]bool)}
	for _, j := range jobs {
		// Older single jobs use Sonarr's local ID in the stored key.
		if j.EpisodeKey != "" && j.EpisodeKey[0] >= '0' && j.EpisodeKey[0] <= '9' {
			src, err := s.Source(j.SourceID)
			if err != nil {
				return pendingJobs{}, err
			}
			out.keys[src.claimKey()] = true
			continue
		}
		out.keys[j.EpisodeKey] = true
		if !strings.HasPrefix(j.EpisodeKey, "season:") {
			continue
		}
		src, err := s.claimedSource(j)
		if err != nil {
			return pendingJobs{}, err
		}
		out.packs = append(out.packs, src)
	}
	return out, e
}
func (s *Store) Checks() (map[string]time.Time, error) {
	r, e := s.db.Query("SELECT episode_key,checked FROM checks")
	if e != nil {
		return nil, e
	}
	defer r.Close()
	out := map[string]time.Time{}
	for r.Next() {
		var key string
		var n int64
		if e = r.Scan(&key, &n); e != nil {
			return nil, e
		}
		out[key] = time.Unix(n, 0)
	}
	return out, r.Err()
}
func (s *Store) Record(key string, sources []Source, now time.Time) error {
	tx, e := s.db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	for _, v := range sources {
		first := now
		if !v.Published.IsZero() && v.Published.Before(now) {
			first = v.Published
		}
		if _, e = tx.Exec(`INSERT INTO releases(id,first_seen,last_seen) VALUES(?,?,?)
 ON CONFLICT(id) DO UPDATE SET first_seen=min(first_seen,excluded.first_seen),last_seen=excluded.last_seen`, v.ID, first.Unix(), now.Unix()); e != nil {
			return e
		}
	}
	if _, e = tx.Exec("INSERT INTO checks VALUES(?,?) ON CONFLICT(episode_key) DO UPDATE SET checked=excluded.checked", key, now.Unix()); e != nil {
		return e
	}
	return tx.Commit()
}
func (s *Store) Releases() ([]Source, error) {
	r, e := s.db.Query("SELECT s.data,r.first_seen,r.last_seen FROM releases r JOIN sources s ON r.id=s.id ORDER BY r.first_seen DESC,r.id")
	if e != nil {
		return nil, e
	}
	defer r.Close()
	out := []Source{}
	for r.Next() {
		var b []byte
		var n int64
		var v Source
		if e = r.Scan(&b, &n, &v.lastSeen); e != nil {
			return nil, e
		}
		if e = json.Unmarshal(b, &v); e != nil {
			return nil, e
		}
		v.Published = time.Unix(n, 0)
		out = append(out, v)
	}
	return out, r.Err()
}

// Give legacy records a full retention period from the upgrade date.
func (s *Store) initSecurity(version int, jobs []Job) error {
	tx, e := s.db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if version < 3 {
		_, e = tx.Exec(`
 ALTER TABLE sources ADD COLUMN seen INTEGER NOT NULL DEFAULT 0;
 ALTER TABLE jobs ADD COLUMN updated INTEGER NOT NULL DEFAULT 0;
 UPDATE sources SET seen=unixepoch();
 UPDATE jobs SET updated=unixepoch();
 CREATE TABLE IF NOT EXISTS instance(id INTEGER PRIMARY KEY CHECK(id=1),secret BLOB NOT NULL);
 CREATE TABLE IF NOT EXISTS budget(day TEXT PRIMARY KEY,used INTEGER NOT NULL);
 PRAGMA user_version=3;`)
		if e != nil {
			return e
		}
		key := make([]byte, 32)
		if _, e = rand.Read(key); e != nil {
			return e
		}
		if _, e = tx.Exec("INSERT OR IGNORE INTO instance VALUES(1,?)", key); e != nil {
			return e
		}
	}
	if version < 4 {
		if _, e = tx.Exec(`
 CREATE TABLE IF NOT EXISTS transfer_attempts(id INTEGER PRIMARY KEY, job_id TEXT NOT NULL, day TEXT NOT NULL, bytes INTEGER NOT NULL CHECK(bytes>=0), accepted INTEGER NOT NULL DEFAULT 0);
 CREATE INDEX IF NOT EXISTS transfer_day ON transfer_attempts(day);
 PRAGMA user_version=4;`); e != nil {
			return e
		}
	}
	if version < 5 {
		// Before schema 5, a direct request without GiB limits left no attempt ID.
		// A graceful shutdown requeued it, while a crash left it downloading.
		for i := range jobs {
			j := &jobs[i]
			if j.Archived || j.Server != nil || j.AttemptID != 0 {
				continue
			}
			if j.Status == "Downloading" || (j.Status == "Queued" && !j.Started.IsZero()) {
				j.Status = "Failed"
				j.Error = "transfer charge uncertain after upgrade; check TwojLimit before retrying"
				if err := writeJob(tx, *j); err != nil {
					return err
				}
			}
		}
		if _, e = tx.Exec(`
 ALTER TABLE releases ADD COLUMN last_seen INTEGER NOT NULL DEFAULT 0;
 UPDATE releases SET last_seen=first_seen;
 PRAGMA user_version=5;`); e != nil {
			return e
		}
	}
	if version < 6 {
		if _, e = tx.Exec(`
 CREATE TABLE IF NOT EXISTS transfer_balance(
   id INTEGER PRIMARY KEY CHECK(id=1),
   reported INTEGER,
   available INTEGER CHECK(available BETWEEN 0 AND reported),
   pending INTEGER NOT NULL DEFAULT 0,
   confirm_at INTEGER NOT NULL DEFAULT 0);
 INSERT OR IGNORE INTO transfer_balance(id) VALUES(1);
 PRAGMA user_version=6;`); e != nil {
			return e
		}
	}
	// Older adapters allow unversioned approvals and unpaid-to-paid retries.
	if version < 10 {
		if e = migrateReviews(tx, jobs); e != nil {
			return e
		}
		if _, e = tx.Exec("PRAGMA user_version=10"); e != nil {
			return e
		}
	}
	if version < 11 {
		if e = migrateRetries(tx, jobs, version); e != nil {
			return e
		}
	}
	if version == 11 {
		if _, e = tx.Exec("ALTER TABLE retry_files ADD COLUMN audit_id INTEGER NOT NULL DEFAULT 0"); e != nil {
			return e
		}
	}
	if version < 12 {
		if e = initTransferAudit(tx); e != nil {
			return e
		}
	}
	// Aggregates have their own retention, independent of job removal.
	if _, e = tx.Exec(`CREATE TABLE IF NOT EXISTS transfer_stats(
 day TEXT PRIMARY KEY, direct INTEGER NOT NULL, server INTEGER NOT NULL, reused INTEGER NOT NULL,
 unpriced INTEGER NOT NULL, quoted INTEGER NOT NULL, completed INTEGER NOT NULL,
 completed_bytes INTEGER NOT NULL, failed INTEGER NOT NULL)`); e != nil {
		return e
	}
	if e = initReserveGuard(tx); e != nil {
		return e
	}
	if e = tx.QueryRow("SELECT secret FROM instance WHERE id=1").Scan(&s.signingKey); e != nil || len(s.signingKey) != 32 {
		return errors.New("invalid state signing key")
	}
	return tx.Commit()
}

// Legacy ledgers record submissions, not settlement. Seed this once so
// pruning history cannot clear a hold or resurrect a confirmed charge.
// Capture each stats upsert even if an older binary runs after rollback.
func initReserveGuard(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS reserve_guard(
 id INTEGER PRIMARY KEY CHECK(id=1), needs_review INTEGER NOT NULL);
 INSERT INTO reserve_guard(id,needs_review)
 SELECT 1, EXISTS(SELECT 1 FROM transfer_attempts WHERE bytes>0)
        OR EXISTS(SELECT 1 FROM transfer_stats WHERE quoted>0 OR unpriced>0)
 WHERE NOT EXISTS(SELECT 1 FROM reserve_guard);
 CREATE TRIGGER IF NOT EXISTS track_unsettled_transfer BEFORE INSERT ON transfer_stats
 WHEN NEW.quoted>0 OR NEW.unpriced>0
 BEGIN UPDATE reserve_guard SET needs_review=1 WHERE id=1; END`)
	return err
}

func reserveUTC(db sqlWriter, now time.Time, size, limit int64) error {
	if limit == 0 {
		return nil
	}
	if size <= 0 || size > limit {
		return fail("daily transfer limit reached")
	}
	result, e := db.Exec(`INSERT INTO budget VALUES(?,?)
 ON CONFLICT(day) DO UPDATE SET used=used+excluded.used WHERE used<=?`,
		now.UTC().Format(time.DateOnly), size, limit-size)
	if e != nil {
		return fail("could not reserve transfer budget")
	}
	n, e := result.RowsAffected()
	if e != nil || n != 1 {
		return fail("daily transfer limit reached")
	}
	return nil
}

func (s *Store) prune(cutoff time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.retainMazeTitles(cutoff); err != nil {
		return err
	}
	tx, e := s.db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if err := pruneAudit(tx, cutoff.Unix()); err != nil {
		return err
	}
	for _, stmt := range []string{
		"DELETE FROM jobs WHERE archived=1 AND updated<?",
		"DELETE FROM checks WHERE checked<?",
		"DELETE FROM tvmaze_titles WHERE seen<?",
		"DELETE FROM sources WHERE seen<? AND id NOT IN (SELECT json_extract(CAST(data AS TEXT),'$.SourceID') FROM jobs)",
		"DELETE FROM releases WHERE first_seen<? AND NOT EXISTS (SELECT 1 FROM sources WHERE sources.id=releases.id)",
		"DELETE FROM budget WHERE day<date(?,'unixepoch')",
		"DELETE FROM transfer_attempts WHERE day<date(?,'unixepoch') AND job_id NOT IN (SELECT id FROM jobs WHERE archived=0)",
	} {
		if _, e = tx.Exec(stmt, cutoff.Unix()); e != nil {
			return e
		}
	}
	if _, e = tx.Exec("DELETE FROM transfer_stats WHERE day<?", cutoff.In(warsaw).Format(time.DateOnly)); e != nil {
		return e
	}
	return tx.Commit()
}
func (s *Store) RunRetention(ctx context.Context, retention time.Duration) {
	if retention <= 0 {
		return
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		if e := s.prune(time.Now().Add(-retention)); e != nil {
			log.Print("state retention failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
