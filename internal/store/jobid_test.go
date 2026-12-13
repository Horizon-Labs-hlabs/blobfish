package store

import (
	"context"
	"path/filepath"
	"testing"
)

func exec(t *testing.T, s *Store, q string) {
	t.Helper()
	if _, err := s.DB.Exec(q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func seedJobDeps(t *testing.T, s *Store) {
	t.Helper()
	exec(t, s, `INSERT INTO s3_connections(id, name, access_key, secret_key, created_at) VALUES (1, 'c', x'00', x'00', 0)`)
	exec(t, s, `INSERT INTO buckets(id, connection_id, name) VALUES (1, 1, 'b')`)
	exec(t, s, `INSERT INTO repositories(id, name, kind, created_at) VALUES (1, 'r', 'local', 0)`)
}

func newJob(t *testing.T, s *Store, name string) int64 {
	t.Helper()
	j := &Job{Name: name, BucketID: 1, RepositoryID: 1}
	if err := s.SaveJob(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	return j.ID
}

// Snapshots are keyed by job id: a new job must never get the id of a deleted one.
func TestJobIDsAreNotReused(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seedJobDeps(t, s)
	a, b := newJob(t, s, "a"), newJob(t, s, "b")
	if a != 1 || b != 2 {
		t.Fatalf("ids %d, %d", a, b)
	}
	if err := s.DeleteJob(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveJob(ctx, &Job{Name: "a", BucketID: 1, RepositoryID: 1}); err == nil {
		t.Fatal("duplicate name accepted")
	}
	if c := newJob(t, s, "c"); c <= b {
		t.Fatalf("id %d of a deleted job was reused (got %d)", b, c)
	}
}

// Upgrading a v2 database: ids of jobs deleted before the upgrade stay unused as well.
func TestJobIDMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	seedJobDeps(t, s)
	newJob(t, s, "a")
	exec(t, s, `DROP TABLE job_seq`)
	exec(t, s, `UPDATE schema_version SET version = 2`)
	for i := 0; i < 3; i++ { // jobs 1-3 were created, 2 and 3 are deleted
		s.Audit(context.Background(), "admin", "", "job_created", "x")
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if id := newJob(t, s, "d"); id != 4 {
		t.Fatalf("got id %d, want 4", id)
	}
}
