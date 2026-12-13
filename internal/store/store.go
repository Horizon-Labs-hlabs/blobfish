// Package store persists blobfish configuration, job definitions and run history in SQLite.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver (no CGO)
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// Store wraps the SQLite database.
type Store struct {
	DB *sql.DB
}

// Open opens (and creates/migrates) the database at path.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(FULL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // serialise writers; SQLite is the bottleneck anyway and this avoids SQLITE_BUSY
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	_ = os.Chmod(path, 0o600)
	s := &Store{DB: db}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.DB.Close() }

var migrations = []string{
	// v1: initial schema
	`
CREATE TABLE meta (key TEXT PRIMARY KEY, value BLOB NOT NULL);
CREATE TABLE users (
  id INTEGER PRIMARY KEY,
  username TEXT NOT NULL UNIQUE,
  pw_hash TEXT NOT NULL,
  totp_secret BLOB,
  totp_last_step INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE TABLE sessions (
  id_hash TEXT PRIMARY KEY,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  csrf TEXT NOT NULL,
  mfa_pending INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  last_seen INTEGER NOT NULL,
  ip TEXT NOT NULL DEFAULT '',
  user_agent TEXT NOT NULL DEFAULT ''
);
CREATE TABLE s3_connections (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  endpoint TEXT NOT NULL DEFAULT '',
  region TEXT NOT NULL DEFAULT '',
  access_key BLOB NOT NULL,
  secret_key BLOB NOT NULL,
  path_style INTEGER NOT NULL DEFAULT 0,
  skip_tls_verify INTEGER NOT NULL DEFAULT 0,
  ca_pem TEXT NOT NULL DEFAULT '',
  compat_mode INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE TABLE buckets (
  id INTEGER PRIMARY KEY,
  connection_id INTEGER NOT NULL REFERENCES s3_connections(id) ON DELETE RESTRICT,
  name TEXT NOT NULL,
  use_source INTEGER NOT NULL DEFAULT 1,
  use_target INTEGER NOT NULL DEFAULT 0,
  UNIQUE(connection_id, name)
);
CREATE TABLE repositories (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  kind TEXT NOT NULL CHECK (kind IN ('nfs','local')),
  nfs_server TEXT NOT NULL DEFAULT '',
  nfs_export TEXT NOT NULL DEFAULT '',
  nfs_version TEXT NOT NULL DEFAULT '4.2',
  nfs_options TEXT NOT NULL DEFAULT '',
  local_path TEXT NOT NULL DEFAULT '',
  subdir TEXT NOT NULL DEFAULT 'blobfish-repo',
  password BLOB,
  initialized INTEGER NOT NULL DEFAULT 0,
  kit_confirmed INTEGER NOT NULL DEFAULT 0,
  verify_schedule TEXT NOT NULL DEFAULT '0 3 * * 0',
  verify_percent REAL NOT NULL DEFAULT 5,
  maintenance_schedule TEXT NOT NULL DEFAULT '30 2 * * *',
  next_verify INTEGER,
  next_maintenance INTEGER,
  stats TEXT NOT NULL DEFAULT '{}',
  created_at INTEGER NOT NULL
);
CREATE TABLE jobs (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  bucket_id INTEGER NOT NULL REFERENCES buckets(id) ON DELETE RESTRICT,
  repository_id INTEGER NOT NULL REFERENCES repositories(id) ON DELETE RESTRICT,
  prefix TEXT NOT NULL DEFAULT '',
  includes TEXT NOT NULL DEFAULT '',
  excludes TEXT NOT NULL DEFAULT '',
  schedule TEXT NOT NULL DEFAULT '',
  enabled INTEGER NOT NULL DEFAULT 1,
  keep_latest INTEGER NOT NULL DEFAULT 10,
  keep_hourly INTEGER NOT NULL DEFAULT 0,
  keep_daily INTEGER NOT NULL DEFAULT 14,
  keep_weekly INTEGER NOT NULL DEFAULT 8,
  keep_monthly INTEGER NOT NULL DEFAULT 12,
  keep_annual INTEGER NOT NULL DEFAULT 3,
  compression TEXT NOT NULL DEFAULT 'zstd',
  parallelism INTEGER NOT NULL DEFAULT 8,
  backup_tags INTEGER NOT NULL DEFAULT 0,
  next_run INTEGER,
  created_at INTEGER NOT NULL
);
CREATE TABLE runs (
  id INTEGER PRIMARY KEY,
  kind TEXT NOT NULL,
  job_id INTEGER REFERENCES jobs(id) ON DELETE SET NULL,
  repository_id INTEGER REFERENCES repositories(id) ON DELETE SET NULL,
  title TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL,
  trigger TEXT NOT NULL DEFAULT 'manual',
  queued_at INTEGER NOT NULL,
  started_at INTEGER,
  finished_at INTEGER,
  params TEXT NOT NULL DEFAULT '{}',
  stats TEXT NOT NULL DEFAULT '{}',
  error TEXT NOT NULL DEFAULT '',
  snapshot_id TEXT NOT NULL DEFAULT ''
);
CREATE INDEX runs_job ON runs(job_id, id DESC);
CREATE INDEX runs_status ON runs(status);
CREATE TABLE run_logs (
  id INTEGER PRIMARY KEY,
  run_id INTEGER NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  ts INTEGER NOT NULL,
  level TEXT NOT NULL,
  msg TEXT NOT NULL
);
CREATE INDEX run_logs_run ON run_logs(run_id, id);
CREATE TABLE audit_log (
  id INTEGER PRIMARY KEY,
  ts INTEGER NOT NULL,
  username TEXT NOT NULL,
  ip TEXT NOT NULL,
  action TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT ''
);
`,
	// v2: shrink guard per job
	`ALTER TABLE jobs ADD COLUMN shrink_guard_pct INTEGER NOT NULL DEFAULT 50;`,
	// v3: job ids are never reused. Snapshots are keyed by job id, so a new job with the id of a deleted one would
	// adopt its snapshots and expire them. Ids were handed out as max+1 so far, hence the number of jobs ever created
	// is an upper bound for ids used by jobs that are already deleted.
	`CREATE TABLE job_seq (last INTEGER NOT NULL);
INSERT INTO job_seq(last) SELECT max((SELECT coalesce(max(id), 0) FROM jobs), (SELECT count(*) FROM audit_log WHERE action = 'job_created'));`,
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.DB.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL)`); err != nil {
		return err
	}
	var v int
	err := s.DB.QueryRowContext(ctx, `SELECT version FROM schema_version`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO schema_version(version) VALUES (0)`); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if v > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than this blobfish build supports (%d)", v, len(migrations))
	}
	for i := v; i < len(migrations); i++ {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE schema_version SET version = ?`, i+1); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// GetMeta returns a meta value or nil if missing.
func (s *Store) GetMeta(ctx context.Context, key string) ([]byte, error) {
	var v []byte
	err := s.DB.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return v, err
}

// SetMeta upserts a meta value.
func (s *Store) SetMeta(ctx context.Context, key string, value []byte) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// Audit records a security-relevant action.
func (s *Store) Audit(ctx context.Context, user, ip, action, detail string) {
	_, _ = s.DB.ExecContext(ctx, `INSERT INTO audit_log(ts, username, ip, action, detail) VALUES (?,?,?,?,?)`, time.Now().Unix(), user, ip, action, detail)
}

// AuditEntry is a row of the audit log.
type AuditEntry struct {
	TS       time.Time
	Username string
	IP       string
	Action   string
	Detail   string
}

// ListAudit returns the most recent audit entries.
func (s *Store) ListAudit(ctx context.Context, limit int) ([]AuditEntry, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT ts, username, ip, action, detail FROM audit_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var ts int64
		if err := rows.Scan(&ts, &e.Username, &e.IP, &e.Action, &e.Detail); err != nil {
			return nil, err
		}
		e.TS = time.Unix(ts, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}

func nullTime(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := time.Unix(v.Int64, 0)
	return &t
}

func timePtrToNull(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Unix()
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
