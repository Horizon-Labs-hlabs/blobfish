package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ---------- users & sessions ----------

// User is a GUI account.
type User struct {
	ID           int64
	Username     string
	PwHash       string
	TOTPSecret   []byte // sealed
	TOTPLastStep int64
}

// CreateUser inserts a user.
func (s *Store) CreateUser(ctx context.Context, username, pwHash string) (int64, error) {
	r, err := s.DB.ExecContext(ctx, `INSERT INTO users(username, pw_hash, created_at) VALUES (?,?,?)`, username, pwHash, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return r.LastInsertId()
}

func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	u := &User{}
	err := row.Scan(&u.ID, &u.Username, &u.PwHash, &u.TOTPSecret, &u.TOTPLastStep)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return u, err
}

// UserByName loads a user by username.
func (s *Store) UserByName(ctx context.Context, name string) (*User, error) {
	return scanUser(s.DB.QueryRowContext(ctx, `SELECT id, username, pw_hash, totp_secret, totp_last_step FROM users WHERE username = ?`, name))
}

// UserByID loads a user by id.
func (s *Store) UserByID(ctx context.Context, id int64) (*User, error) {
	return scanUser(s.DB.QueryRowContext(ctx, `SELECT id, username, pw_hash, totp_secret, totp_last_step FROM users WHERE id = ?`, id))
}

// SetPassword updates a password hash and invalidates all sessions of that user.
func (s *Store) SetPassword(ctx context.Context, id int64, pwHash string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE users SET pw_hash = ? WHERE id = ?`, pwHash, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// SetTOTP stores (or clears, with nil) the sealed TOTP secret.
func (s *Store) SetTOTP(ctx context.Context, id int64, sealed []byte) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE users SET totp_secret = ?, totp_last_step = 0 WHERE id = ?`, sealed, id)
	return err
}

// ConsumeTOTPStep atomically records a used TOTP time step; returns false on replay.
func (s *Store) ConsumeTOTPStep(ctx context.Context, id, step int64) (bool, error) {
	r, err := s.DB.ExecContext(ctx, `UPDATE users SET totp_last_step = ? WHERE id = ? AND totp_last_step < ?`, step, id, step)
	if err != nil {
		return false, err
	}
	n, _ := r.RowsAffected()
	return n == 1, nil
}

// Session is a server-side login session.
type Session struct {
	IDHash     string
	UserID     int64
	CSRF       string
	MFAPending bool
	CreatedAt  time.Time
	LastSeen   time.Time
	IP         string
	UserAgent  string
}

// CreateSession stores a session.
func (s *Store) CreateSession(ctx context.Context, se *Session) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO sessions(id_hash, user_id, csrf, mfa_pending, created_at, last_seen, ip, user_agent) VALUES (?,?,?,?,?,?,?,?)`,
		se.IDHash, se.UserID, se.CSRF, b2i(se.MFAPending), se.CreatedAt.Unix(), se.LastSeen.Unix(), se.IP, se.UserAgent)
	return err
}

// GetSession loads a session.
func (s *Store) GetSession(ctx context.Context, idHash string) (*Session, error) {
	se := &Session{}
	var c, l int64
	var mfa int
	err := s.DB.QueryRowContext(ctx, `SELECT id_hash, user_id, csrf, mfa_pending, created_at, last_seen, ip, user_agent FROM sessions WHERE id_hash = ?`, idHash).
		Scan(&se.IDHash, &se.UserID, &se.CSRF, &mfa, &c, &l, &se.IP, &se.UserAgent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	se.MFAPending = mfa == 1
	se.CreatedAt, se.LastSeen = time.Unix(c, 0), time.Unix(l, 0)
	return se, nil
}

// TouchSession updates last_seen.
func (s *Store) TouchSession(ctx context.Context, idHash string, t time.Time) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE sessions SET last_seen = ? WHERE id_hash = ?`, t.Unix(), idHash)
	return err
}

// CompleteMFA marks a session as fully authenticated.
func (s *Store) CompleteMFA(ctx context.Context, idHash string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE sessions SET mfa_pending = 0 WHERE id_hash = ?`, idHash)
	return err
}

// DeleteSession removes a session.
func (s *Store) DeleteSession(ctx context.Context, idHash string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE id_hash = ?`, idHash)
	return err
}

// PurgeSessions removes expired sessions.
func (s *Store) PurgeSessions(ctx context.Context, idleBefore, createdBefore time.Time) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE last_seen < ? OR created_at < ?`, idleBefore.Unix(), createdBefore.Unix())
	return err
}

// ---------- S3 connections & buckets ----------

// Connection is an S3 endpoint with credentials (sealed).
type Connection struct {
	ID            int64
	Name          string
	Endpoint      string
	Region        string
	AccessKey     []byte // sealed
	SecretKey     []byte // sealed
	PathStyle     bool
	SkipTLSVerify bool
	CAPEM         string
	CompatMode    bool
}

// SealFunc seals a secret for a row id (used because AAD binds to the row id).
type SealFunc func(id int64) (accessKey, secretKey []byte, err error)

// SaveConnection inserts (ID==0) or updates a connection. When seal is non-nil the
// credentials are (re)written, otherwise existing credentials are kept.
func (s *Store) SaveConnection(ctx context.Context, c *Connection, seal SealFunc) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if c.ID == 0 {
		r, err := tx.ExecContext(ctx, `INSERT INTO s3_connections(name, endpoint, region, access_key, secret_key, path_style, skip_tls_verify, ca_pem, compat_mode, created_at) VALUES (?,?,?,x'',x'',?,?,?,?,?)`,
			c.Name, c.Endpoint, c.Region, b2i(c.PathStyle), b2i(c.SkipTLSVerify), c.CAPEM, b2i(c.CompatMode), time.Now().Unix())
		if err != nil {
			return err
		}
		if c.ID, err = r.LastInsertId(); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE s3_connections SET name=?, endpoint=?, region=?, path_style=?, skip_tls_verify=?, ca_pem=?, compat_mode=? WHERE id=?`,
			c.Name, c.Endpoint, c.Region, b2i(c.PathStyle), b2i(c.SkipTLSVerify), c.CAPEM, b2i(c.CompatMode), c.ID); err != nil {
			return err
		}
	}
	if seal != nil {
		ak, sk, err := seal(c.ID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE s3_connections SET access_key=?, secret_key=? WHERE id=?`, ak, sk, c.ID); err != nil {
			return err
		}
		c.AccessKey, c.SecretKey = ak, sk
	}
	return tx.Commit()
}

const connCols = `id, name, endpoint, region, access_key, secret_key, path_style, skip_tls_verify, ca_pem, compat_mode`

func scanConn(row interface{ Scan(...any) error }) (*Connection, error) {
	c := &Connection{}
	var ps, sk, cm int
	err := row.Scan(&c.ID, &c.Name, &c.Endpoint, &c.Region, &c.AccessKey, &c.SecretKey, &ps, &sk, &c.CAPEM, &cm)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	c.PathStyle, c.SkipTLSVerify, c.CompatMode = ps == 1, sk == 1, cm == 1
	return c, err
}

// GetConnection loads a connection.
func (s *Store) GetConnection(ctx context.Context, id int64) (*Connection, error) {
	return scanConn(s.DB.QueryRowContext(ctx, `SELECT `+connCols+` FROM s3_connections WHERE id = ?`, id))
}

// ListConnections lists all connections.
func (s *Store) ListConnections(ctx context.Context) ([]*Connection, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+connCols+` FROM s3_connections ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Connection
	for rows.Next() {
		c, err := scanConn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteConnection deletes a connection (fails if buckets reference it).
func (s *Store) DeleteConnection(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM s3_connections WHERE id = ?`, id)
	return err
}

// Bucket is a registered bucket.
type Bucket struct {
	ID           int64
	ConnectionID int64
	Name         string
	UseSource    bool
	UseTarget    bool
	ConnName     string
}

const bucketCols = `b.id, b.connection_id, b.name, b.use_source, b.use_target, c.name`

func scanBucket(row interface{ Scan(...any) error }) (*Bucket, error) {
	b := &Bucket{}
	var us, ut int
	err := row.Scan(&b.ID, &b.ConnectionID, &b.Name, &us, &ut, &b.ConnName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	b.UseSource, b.UseTarget = us == 1, ut == 1
	return b, err
}

// SaveBucket inserts or updates a bucket.
func (s *Store) SaveBucket(ctx context.Context, b *Bucket) error {
	if b.ID == 0 {
		r, err := s.DB.ExecContext(ctx, `INSERT INTO buckets(connection_id, name, use_source, use_target) VALUES (?,?,?,?)`, b.ConnectionID, b.Name, b2i(b.UseSource), b2i(b.UseTarget))
		if err != nil {
			return err
		}
		b.ID, err = r.LastInsertId()
		return err
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE buckets SET use_source=?, use_target=? WHERE id=?`, b2i(b.UseSource), b2i(b.UseTarget), b.ID)
	return err
}

// GetBucket loads a bucket.
func (s *Store) GetBucket(ctx context.Context, id int64) (*Bucket, error) {
	return scanBucket(s.DB.QueryRowContext(ctx, `SELECT `+bucketCols+` FROM buckets b JOIN s3_connections c ON c.id = b.connection_id WHERE b.id = ?`, id))
}

// ListBuckets lists buckets, optionally filtered by connection (0 = all).
func (s *Store) ListBuckets(ctx context.Context, connID int64) ([]*Bucket, error) {
	q := `SELECT ` + bucketCols + ` FROM buckets b JOIN s3_connections c ON c.id = b.connection_id`
	var args []any
	if connID > 0 {
		q += ` WHERE b.connection_id = ?`
		args = append(args, connID)
	}
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY c.name, b.name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Bucket
	for rows.Next() {
		b, err := scanBucket(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// DeleteBucket deletes a bucket registration.
func (s *Store) DeleteBucket(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM buckets WHERE id = ?`, id)
	return err
}

// ---------- repositories ----------

// Repository is a backup repository location.
type Repository struct {
	ID                  int64
	Name                string
	Kind                string // nfs | local
	NFSServer           string
	NFSExport           string
	NFSVersion          string
	NFSOptions          string
	LocalPath           string
	Subdir              string
	Password            []byte // sealed
	Initialized         bool
	KitConfirmed        bool
	VerifySchedule      string
	VerifyPercent       float64
	MaintenanceSchedule string
	NextVerify          *time.Time
	NextMaintenance     *time.Time
	Stats               string
	CreatedAt           time.Time
}

const repoCols = `id, name, kind, nfs_server, nfs_export, nfs_version, nfs_options, local_path, subdir, password, initialized, kit_confirmed, verify_schedule, verify_percent, maintenance_schedule, next_verify, next_maintenance, stats, created_at`

func scanRepo(row interface{ Scan(...any) error }) (*Repository, error) {
	r := &Repository{}
	var ini, kit int
	var nv, nm sql.NullInt64
	var created int64
	err := row.Scan(&r.ID, &r.Name, &r.Kind, &r.NFSServer, &r.NFSExport, &r.NFSVersion, &r.NFSOptions, &r.LocalPath, &r.Subdir, &r.Password, &ini, &kit, &r.VerifySchedule, &r.VerifyPercent, &r.MaintenanceSchedule, &nv, &nm, &r.Stats, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	r.Initialized, r.KitConfirmed = ini == 1, kit == 1
	r.NextVerify, r.NextMaintenance = nullTime(nv), nullTime(nm)
	r.CreatedAt = time.Unix(created, 0)
	return r, err
}

// SaveRepository inserts or updates a repository; sealPw (optional) seals the password for the row id.
func (s *Store) SaveRepository(ctx context.Context, r *Repository, sealPw func(id int64) ([]byte, error)) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if r.ID == 0 {
		res, err := tx.ExecContext(ctx, `INSERT INTO repositories(name, kind, nfs_server, nfs_export, nfs_version, nfs_options, local_path, subdir, verify_schedule, verify_percent, maintenance_schedule, created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			r.Name, r.Kind, r.NFSServer, r.NFSExport, r.NFSVersion, r.NFSOptions, r.LocalPath, r.Subdir, r.VerifySchedule, r.VerifyPercent, r.MaintenanceSchedule, time.Now().Unix())
		if err != nil {
			return err
		}
		if r.ID, err = res.LastInsertId(); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE repositories SET name=?, nfs_options=?, verify_schedule=?, verify_percent=?, maintenance_schedule=?, next_verify=?, next_maintenance=? WHERE id=?`,
			r.Name, r.NFSOptions, r.VerifySchedule, r.VerifyPercent, r.MaintenanceSchedule, timePtrToNull(r.NextVerify), timePtrToNull(r.NextMaintenance), r.ID); err != nil {
			return err
		}
	}
	if sealPw != nil {
		ct, err := sealPw(r.ID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE repositories SET password=? WHERE id=?`, ct, r.ID); err != nil {
			return err
		}
		r.Password = ct
	}
	return tx.Commit()
}

// SetRepoFlags updates initialization / kit flags.
func (s *Store) SetRepoFlags(ctx context.Context, id int64, initialized, kitConfirmed bool) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE repositories SET initialized=?, kit_confirmed=? WHERE id=?`, b2i(initialized), b2i(kitConfirmed), id)
	return err
}

// SetRepoStats stores cached statistics JSON.
func (s *Store) SetRepoStats(ctx context.Context, id int64, stats string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE repositories SET stats=? WHERE id=?`, stats, id)
	return err
}

// SetRepoNext updates scheduling timestamps.
func (s *Store) SetRepoNext(ctx context.Context, id int64, nextVerify, nextMaint *time.Time) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE repositories SET next_verify=?, next_maintenance=? WHERE id=?`, timePtrToNull(nextVerify), timePtrToNull(nextMaint), id)
	return err
}

// GetRepository loads a repository.
func (s *Store) GetRepository(ctx context.Context, id int64) (*Repository, error) {
	return scanRepo(s.DB.QueryRowContext(ctx, `SELECT `+repoCols+` FROM repositories WHERE id = ?`, id))
}

// ListRepositories lists all repositories.
func (s *Store) ListRepositories(ctx context.Context) ([]*Repository, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+repoCols+` FROM repositories ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Repository
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteRepository removes a repository registration (data on storage is untouched).
func (s *Store) DeleteRepository(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM repositories WHERE id = ?`, id)
	return err
}

// ---------- jobs ----------

// Job is a backup job definition.
type Job struct {
	ID           int64
	Name         string
	BucketID     int64
	RepositoryID int64
	Prefix       string
	Includes     string // newline separated globs
	Excludes     string // newline separated globs
	Schedule     string
	Enabled      bool
	KeepLatest   int
	KeepHourly   int
	KeepDaily    int
	KeepWeekly   int
	KeepMonthly  int
	KeepAnnual   int
	Compression  string
	Parallelism  int
	BackupTags   bool
	NextRun      *time.Time
	ShrinkGuard  int // percent, 0 = only empty sources trigger
	CreatedAt    time.Time
}

const jobCols = `id, name, bucket_id, repository_id, prefix, includes, excludes, schedule, enabled, keep_latest, keep_hourly, keep_daily, keep_weekly, keep_monthly, keep_annual, compression, parallelism, backup_tags, next_run, shrink_guard_pct, created_at`

func scanJob(row interface{ Scan(...any) error }) (*Job, error) {
	j := &Job{}
	var en, bt int
	var nr sql.NullInt64
	var created int64
	err := row.Scan(&j.ID, &j.Name, &j.BucketID, &j.RepositoryID, &j.Prefix, &j.Includes, &j.Excludes, &j.Schedule, &en,
		&j.KeepLatest, &j.KeepHourly, &j.KeepDaily, &j.KeepWeekly, &j.KeepMonthly, &j.KeepAnnual, &j.Compression, &j.Parallelism, &bt, &nr, &j.ShrinkGuard, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	j.Enabled, j.BackupTags = en == 1, bt == 1
	j.CreatedAt = time.Unix(created, 0)
	j.NextRun = nullTime(nr)
	return j, err
}

// SaveJob inserts or updates a job.
func (s *Store) SaveJob(ctx context.Context, j *Job) error {
	args := []any{j.Name, j.BucketID, j.RepositoryID, j.Prefix, j.Includes, j.Excludes, j.Schedule, b2i(j.Enabled),
		j.KeepLatest, j.KeepHourly, j.KeepDaily, j.KeepWeekly, j.KeepMonthly, j.KeepAnnual, j.Compression, j.Parallelism, b2i(j.BackupTags), timePtrToNull(j.NextRun), j.ShrinkGuard}
	if j.ID == 0 {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback() //nolint:errcheck // no-op after commit
		var id int64
		// never reuse the id of a deleted job: its snapshots are still filed under it
		if err := tx.QueryRowContext(ctx, `UPDATE job_seq SET last = max(last, (SELECT coalesce(max(id), 0) FROM jobs)) + 1 RETURNING last`).Scan(&id); err != nil {
			return fmt.Errorf("allocate job id: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO jobs(name, bucket_id, repository_id, prefix, includes, excludes, schedule, enabled, keep_latest, keep_hourly, keep_daily, keep_weekly, keep_monthly, keep_annual, compression, parallelism, backup_tags, next_run, shrink_guard_pct, created_at, id) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			append(args, time.Now().Unix(), id)...); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		j.ID = id
		return nil
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE jobs SET name=?, bucket_id=?, repository_id=?, prefix=?, includes=?, excludes=?, schedule=?, enabled=?, keep_latest=?, keep_hourly=?, keep_daily=?, keep_weekly=?, keep_monthly=?, keep_annual=?, compression=?, parallelism=?, backup_tags=?, next_run=?, shrink_guard_pct=? WHERE id=?`,
		append(args, j.ID)...)
	return err
}

// SetJobNextRun updates the next scheduled run.
func (s *Store) SetJobNextRun(ctx context.Context, id int64, t *time.Time) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE jobs SET next_run=? WHERE id=?`, timePtrToNull(t), id)
	return err
}

// GetJob loads a job.
func (s *Store) GetJob(ctx context.Context, id int64) (*Job, error) {
	return scanJob(s.DB.QueryRowContext(ctx, `SELECT `+jobCols+` FROM jobs WHERE id = ?`, id))
}

// ListJobs lists all jobs.
func (s *Store) ListJobs(ctx context.Context) ([]*Job, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+jobCols+` FROM jobs ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// DeleteJob deletes a job (snapshots in the repository are kept).
func (s *Store) DeleteJob(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM jobs WHERE id = ?`, id)
	return err
}

// ---------- runs ----------

// Run statuses.
const (
	RunQueued   = "queued"
	RunRunning  = "running"
	RunSuccess  = "success"
	RunWarning  = "warning"
	RunFailed   = "failed"
	RunCanceled = "canceled"
)

// Run kinds.
const (
	KindBackup      = "backup"
	KindRestore     = "restore"
	KindVerify      = "verify"
	KindMaintenance = "maintenance"
)

// Run is an execution record.
type Run struct {
	ID           int64
	Kind         string
	JobID        *int64
	RepositoryID *int64
	Title        string
	Status       string
	Trigger      string
	QueuedAt     time.Time
	StartedAt    *time.Time
	FinishedAt   *time.Time
	Params       string
	Stats        string
	Error        string
	SnapshotID   string
}

// Duration returns the run duration (or elapsed time while running).
func (r *Run) Duration() time.Duration {
	if r.StartedAt == nil {
		return 0
	}
	end := time.Now()
	if r.FinishedAt != nil {
		end = *r.FinishedAt
	}
	return end.Sub(*r.StartedAt).Round(time.Second)
}

// Active reports whether the run is queued or running.
func (r *Run) Active() bool { return r.Status == RunQueued || r.Status == RunRunning }

const runCols = `id, kind, job_id, repository_id, title, status, trigger, queued_at, started_at, finished_at, params, stats, error, snapshot_id`

func scanRun(row interface{ Scan(...any) error }) (*Run, error) {
	r := &Run{}
	var job, repo, st, fin sql.NullInt64
	var q int64
	err := row.Scan(&r.ID, &r.Kind, &job, &repo, &r.Title, &r.Status, &r.Trigger, &q, &st, &fin, &r.Params, &r.Stats, &r.Error, &r.SnapshotID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if job.Valid {
		r.JobID = &job.Int64
	}
	if repo.Valid {
		r.RepositoryID = &repo.Int64
	}
	r.QueuedAt = time.Unix(q, 0)
	r.StartedAt, r.FinishedAt = nullTime(st), nullTime(fin)
	return r, err
}

// CreateRun inserts a queued run.
func (s *Store) CreateRun(ctx context.Context, r *Run) error {
	r.Status = RunQueued
	r.QueuedAt = time.Now()
	res, err := s.DB.ExecContext(ctx, `INSERT INTO runs(kind, job_id, repository_id, title, status, trigger, queued_at, params) VALUES (?,?,?,?,?,?,?,?)`,
		r.Kind, r.JobID, r.RepositoryID, r.Title, r.Status, r.Trigger, r.QueuedAt.Unix(), r.Params)
	if err != nil {
		return err
	}
	r.ID, err = res.LastInsertId()
	return err
}

// StartRun marks a run as running.
func (s *Store) StartRun(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE runs SET status=?, started_at=? WHERE id=?`, RunRunning, time.Now().Unix(), id)
	return err
}

// FinishRun stores the final state of a run.
func (s *Store) FinishRun(ctx context.Context, id int64, status, stats, errMsg, snapshotID string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE runs SET status=?, finished_at=?, stats=?, error=?, snapshot_id=? WHERE id=?`, status, time.Now().Unix(), stats, errMsg, snapshotID, id)
	return err
}

// GetRun loads a run.
func (s *Store) GetRun(ctx context.Context, id int64) (*Run, error) {
	return scanRun(s.DB.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE id = ?`, id))
}

// RunFilter selects runs.
type RunFilter struct {
	JobID        int64
	RepositoryID int64
	Kind         string
	ActiveOnly   bool
	Limit        int
}

// ListRuns lists runs, newest first.
func (s *Store) ListRuns(ctx context.Context, f RunFilter) ([]*Run, error) {
	q := `SELECT ` + runCols + ` FROM runs WHERE 1=1`
	var args []any
	if f.JobID > 0 {
		q += ` AND job_id = ?`
		args = append(args, f.JobID)
	}
	if f.RepositoryID > 0 {
		q += ` AND repository_id = ?`
		args = append(args, f.RepositoryID)
	}
	if f.Kind != "" {
		q += ` AND kind = ?`
		args = append(args, f.Kind)
	}
	if f.ActiveOnly {
		q += ` AND status IN ('queued','running')`
	}
	if f.Limit <= 0 {
		f.Limit = 100
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, f.Limit)
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LastRunForJob returns the newest run of a job or nil.
func (s *Store) LastRunForJob(ctx context.Context, jobID int64) (*Run, error) {
	r, err := scanRun(s.DB.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE job_id = ? ORDER BY id DESC LIMIT 1`, jobID))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return r, err
}

// FailInterruptedRuns marks runs left running/queued by a previous process as failed.
func (s *Store) FailInterruptedRuns(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE runs SET status=?, error='interrupted by restart', finished_at=? WHERE status IN ('queued','running')`, RunFailed, time.Now().Unix())
	return err
}

const maxLogLinesPerRun = 5000

// AppendRunLog appends a log line (capped per run).
func (s *Store) AppendRunLog(ctx context.Context, runID int64, level, msg string) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO run_logs(run_id, ts, level, msg) SELECT ?,?,?,? WHERE (SELECT COUNT(*) FROM run_logs WHERE run_id = ?) < ?`,
		runID, time.Now().Unix(), level, msg, runID, maxLogLinesPerRun)
	return err
}

// LogLine is a run log entry.
type LogLine struct {
	TS    time.Time
	Level string
	Msg   string
}

// RunLogs returns log lines of a run.
func (s *Store) RunLogs(ctx context.Context, runID int64, limit int) ([]LogLine, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT ts, level, msg FROM (SELECT id, ts, level, msg FROM run_logs WHERE run_id = ? ORDER BY id DESC LIMIT ?) ORDER BY id`, runID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LogLine
	for rows.Next() {
		var l LogLine
		var ts int64
		if err := rows.Scan(&ts, &l.Level, &l.Msg); err != nil {
			return nil, err
		}
		l.TS = time.Unix(ts, 0)
		out = append(out, l)
	}
	return out, rows.Err()
}

// PruneRuns deletes finished runs older than the cutoff.
func (s *Store) PruneRuns(ctx context.Context, before time.Time) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM runs WHERE finished_at IS NOT NULL AND finished_at < ?`, before.Unix())
	return err
}

// LastFinished returns the finish time of the newest run of a kind with one of the given
// statuses for a job (jobID > 0) or repository (repoID > 0); nil if none.
func (s *Store) LastFinished(ctx context.Context, kind string, jobID, repoID int64, statuses ...string) (*time.Time, error) {
	q := `SELECT MAX(finished_at) FROM runs WHERE kind = ?`
	args := []any{kind}
	if jobID > 0 {
		q += ` AND job_id = ?`
		args = append(args, jobID)
	}
	if repoID > 0 {
		q += ` AND repository_id = ?`
		args = append(args, repoID)
	}
	if len(statuses) > 0 {
		q += ` AND status IN (?` + strings.Repeat(",?", len(statuses)-1) + `)`
		for _, st := range statuses {
			args = append(args, st)
		}
	}
	var v sql.NullInt64
	if err := s.DB.QueryRowContext(ctx, q, args...).Scan(&v); err != nil {
		return nil, err
	}
	return nullTime(v), nil
}

// LastRunOfKind returns the newest finished run of a kind for a repository (nil if none).
func (s *Store) LastRunOfKind(ctx context.Context, kind string, repoID int64) (*Run, error) {
	r, err := scanRun(s.DB.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE kind = ? AND repository_id = ? AND finished_at IS NOT NULL ORDER BY id DESC LIMIT 1`, kind, repoID))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return r, err
}
