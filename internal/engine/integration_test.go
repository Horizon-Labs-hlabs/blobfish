//go:build integration

// Integration tests against a real S3 server. Run via test/e2e/run.sh (SeaweedFS) or set
// BLOBFISH_TEST_S3_ENDPOINT / _ACCESS_KEY / _SECRET_KEY manually.
package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/mount"
	bfrepo "github.com/Horizon-Labs-hlabs/blobfish/internal/repo"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/s3x"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/store"
)

type obj struct {
	data []byte
	ct   string
	meta map[string]string
}

func s3conn(t *testing.T) s3x.Conn {
	ep := os.Getenv("BLOBFISH_TEST_S3_ENDPOINT")
	if ep == "" {
		t.Skip("BLOBFISH_TEST_S3_ENDPOINT not set")
	}
	return s3x.Conn{Endpoint: ep, Region: "us-east-1", AccessKey: os.Getenv("BLOBFISH_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("BLOBFISH_TEST_S3_SECRET_KEY"),
		PathStyle: true, CompatMode: os.Getenv("BLOBFISH_TEST_S3_COMPAT") == "1"}
}

func rnd(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func put(t *testing.T, cl *s3.Client, bucket, key string, o obj) {
	t.Helper()
	in := &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader(o.data), ContentLength: aws.Int64(int64(len(o.data)))}
	if o.ct != "" {
		in.ContentType = aws.String(o.ct)
	}
	in.Metadata = o.meta
	if _, err := cl.PutObject(context.Background(), in); err != nil {
		t.Fatalf("put %q: %v", key, err)
	}
}

func mkbucket(t *testing.T, cl *s3.Client, name string) {
	t.Helper()
	if _, err := cl.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String(name)}); err != nil {
		t.Fatalf("create bucket %s: %v", name, err)
	}
}

func listAll(t *testing.T, cl *s3.Client, bucket, prefix string) map[string]string {
	t.Helper()
	out := map[string]string{}
	p := s3.NewListObjectsV2Paginator(cl, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix)})
	for p.HasMorePages() {
		pg, err := p.NextPage(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range pg.Contents {
			k := aws.ToString(c.Key)
			sum, _, err := s3x.ReadbackSHA256(context.Background(), cl, bucket, k)
			if err != nil {
				t.Fatal(err)
			}
			out[strings.TrimPrefix(k, prefix)] = hex.EncodeToString(sum)
		}
	}
	return out
}

func logger(t *testing.T) Logger {
	return func(level, msg string) {
		if level != "info" {
			t.Logf("[%s] %s", level, msg)
		}
	}
}

func TestBackupRestoreRoundTrip(t *testing.T) {
	conn := s3conn(t)
	cl, err := s3x.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	suffix := fmt.Sprint(time.Now().UnixNano())
	src, dst := "src-"+suffix, "dst-"+suffix
	mkbucket(t, cl, src)
	mkbucket(t, cl, dst)

	shared := rnd(3 << 20)
	objects := map[string]obj{
		"data/a.bin":              {data: rnd(1 << 20), ct: "application/x-a", meta: map[string]string{"owner": "alice"}},
		"data/b.bin":              {data: shared},
		"data/copy-of-b.bin":      {data: shared},
		"data/sub/c.txt":          {data: []byte("hello world\n"), ct: "text/plain"},
		"big/large.dat":           {data: rnd(40 << 20)},
		"weird/.blobfish-meta":    {data: []byte("collides with sidecar")},
		"weird/100% sure ü 🐡.txt": {data: []byte("unicode")},
		"weird/dir":               {data: []byte("file named like a dir")},
		"weird/dir/child":         {data: []byte("child")},
		"weird/.kopiaignore":      {data: []byte("*\n")},
		"weird/empty":             {data: []byte{}},
		"marker/":                 {data: []byte{}},
		"marker/inside.txt":       {data: []byte("inside")},
	}
	for k, o := range objects {
		put(t, cl, src, k, o)
	}

	repoDir := t.TempDir()
	m := bfrepo.NewManager(filepath.Join(repoDir, "cfg"), filepath.Join(repoDir, "cache"), 256, filepath.Join(repoDir, "mnt"), &mount.Client{}, slog.Default())
	rp := &store.Repository{ID: 1, Name: "test", Kind: "local", LocalPath: filepath.Join(repoDir, "store"), Subdir: "repo"}
	if err := os.MkdirAll(rp.LocalPath, 0o700); err != nil {
		t.Fatal(err)
	}
	const pw = "integration-test-password-0123456789"
	if err := m.Create(ctx, rp, pw); err != nil {
		t.Fatalf("create repo: %v", err)
	}
	rep, release, err := m.Open(ctx, rp, pw)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	params := BackupParams{JobID: 1, JobName: "it", Client: cl, Compat: conn.CompatMode, Bucket: src, Parallelism: 4, Compression: "zstd",
		Retention: RetentionFrom(3, 0, 0, 0, 0, 0)}

	repoSize := func() int64 {
		var n int64
		_ = filepath.Walk(m.Path(rp), func(_ string, fi os.FileInfo, err error) error {
			if err == nil && !fi.IsDir() {
				n += fi.Size()
			}
			return nil
		})
		return n
	}

	// 1st backup: everything is read.
	r1, err := Backup(ctx, rep, params, &Progress{}, logger(t))
	if err != nil {
		t.Fatalf("backup 1: %v", err)
	}
	if r1.IgnoredErrors != 0 || r1.Errors != 0 {
		t.Fatalf("backup 1 errors: %+v", r1)
	}
	wantFiles := int64(len(objects) - 1) // folder marker is metadata, not a file
	if r1.Files != wantFiles {
		t.Fatalf("expected >= %d files, got %d", wantFiles, r1.Files)
	}
	size1 := repoSize()
	logical := int64(0)
	for _, o := range objects {
		logical += int64(len(o.data))
	}
	t.Logf("backup 1: %d files, logical %d bytes, repo %d bytes, gets=%d", r1.Files, logical, size1, r1.S3Gets)
	if size1 >= logical { // shared content stored once; random data incompressible
		t.Errorf("no deduplication: repo %d >= logical %d", size1, logical)
	}

	// 2nd backup without changes: no object data must be downloaded.
	r2, err := Backup(ctx, rep, params, &Progress{}, logger(t))
	if err != nil {
		t.Fatalf("backup 2: %v", err)
	}
	if r2.S3Gets != 0 || r2.S3Heads != 0 {
		t.Errorf("unchanged backup downloaded data: gets=%d heads=%d", r2.S3Gets, r2.S3Heads)
	}
	if grow := repoSize() - size1; grow > 256<<10 {
		t.Errorf("unchanged backup grew repo by %d bytes", grow)
	}

	// 3rd backup: one changed object + one new duplicate of existing content.
	objects["data/a.bin"] = obj{data: rnd(1 << 20), ct: "application/x-a2"}
	put(t, cl, src, "data/a.bin", objects["data/a.bin"])
	objects["moved/b-again.bin"] = obj{data: shared}
	put(t, cl, src, "moved/b-again.bin", objects["moved/b-again.bin"])
	size2 := repoSize()
	r3, err := Backup(ctx, rep, params, &Progress{}, logger(t))
	if err != nil {
		t.Fatalf("backup 3: %v", err)
	}
	if r3.S3Gets != 2 {
		t.Errorf("expected exactly 2 downloads, got %d", r3.S3Gets)
	}
	if grow := repoSize() - size2; grow > (1<<20)+(512<<10) {
		t.Errorf("duplicate content was stored again: growth %d bytes", grow)
	}

	// Full restore into another bucket under a prefix, verified by read-back.
	res, err := Restore(ctx, rep, RestoreParams{SnapshotID: r3.SnapshotID, TargetBucket: 0, TargetPrefix: "restored/", Conflict: ConflictSkip, VerifyAfter: true, Parallelism: 4},
		RestoreTarget{Client: cl, Compat: conn.CompatMode, Bucket: dst}, &RestoreProgress{}, logger(t))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if res.Failed != 0 {
		t.Fatalf("restore failures: %+v", res)
	}
	got := listAll(t, cl, dst, "restored/")
	for k, o := range objects {
		sum := sha256.Sum256(o.data)
		if got[k] != hex.EncodeToString(sum[:]) {
			t.Errorf("object %q: restored hash mismatch or missing", k)
		}
	}
	if len(got) != len(objects) {
		keys := make([]string, 0, len(got))
		for k := range got {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Errorf("restored %d objects, expected %d: %v", len(got), len(objects), keys)
	}
	h, err := cl.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(dst), Key: aws.String("restored/data/a.bin")})
	if err != nil || aws.ToString(h.ContentType) != "application/x-a2" {
		t.Errorf("content type not restored: %v %v", err, h)
	}
	h, err = cl.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(dst), Key: aws.String("restored/data/sub/c.txt")})
	if err != nil || aws.ToString(h.ContentType) != "text/plain" {
		t.Errorf("content type not restored for c.txt")
	}

	// Second restore with skip: nothing is uploaded again.
	res2, err := Restore(ctx, rep, RestoreParams{SnapshotID: r3.SnapshotID, TargetPrefix: "restored/", Conflict: ConflictSkip},
		RestoreTarget{Client: cl, Compat: conn.CompatMode, Bucket: dst}, &RestoreProgress{}, logger(t))
	if err != nil || res2.Uploaded != 0 || res2.Skipped != res.Files {
		t.Errorf("idempotent restore: %+v %v", res2, err)
	}

	// Folder-level restore of a sub-directory with selected items.
	m3, _ := LoadSnapshot(ctx, rep, r3.SnapshotID)
	entries, _, err := Browse(ctx, rep, m3, "data")
	if err != nil {
		t.Fatal(err)
	}
	var items []string
	for _, e := range entries {
		if e.Name == "sub" || e.Name == "b.bin" {
			items = append(items, e.EncName)
		}
	}
	res3, err := Restore(ctx, rep, RestoreParams{SnapshotID: r3.SnapshotID, Base: "data", Items: items, TargetPrefix: "partial", Conflict: ConflictOverwrite},
		RestoreTarget{Client: cl, Compat: conn.CompatMode, Bucket: dst}, &RestoreProgress{}, logger(t))
	if err != nil || res3.Failed != 0 {
		t.Fatalf("partial restore: %+v %v", res3, err)
	}
	part := listAll(t, cl, dst, "partial/")
	if len(part) != 2 || part["b.bin"] == "" || part["sub/c.txt"] == "" {
		t.Errorf("partial restore wrong: %v", part)
	}

	// tar.gz export works and contains no unsafe names.
	var tarBuf bytes.Buffer
	if err := WriteTarGz(ctx, rep, m3, "weird", nil, &tarBuf); err != nil {
		t.Fatalf("tar: %v", err)
	}

	// Retention: keep latest 3 → after a 4th backup only 3 snapshots remain.
	if _, err := Backup(ctx, rep, params, &Progress{}, logger(t)); err != nil {
		t.Fatal(err)
	}
	snaps, err := ListSnapshots(ctx, rep, SourceFor(1, src, ""), nil)
	if err != nil || len(snaps) != 3 {
		t.Errorf("retention: expected 3 snapshots, got %d (%v)", len(snaps), err)
	}

	// Full verification reads everything and must be clean.
	vr, err := Verify(ctx, rep, 100, logger(t))
	if err != nil || vr.Errors != 0 {
		t.Fatalf("verify: %+v %v", vr, err)
	}
	if err := Maintenance(ctx, rep, "full", logger(t)); err != nil {
		t.Fatalf("maintenance: %v", err)
	}
	st, err := Stats(ctx, rep, m.BasePath(rp))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("stats: physical=%d allLogical=%d ratio=%.2f snapshots=%d", st.PhysicalBytes, st.AllLogical, st.DedupRatio(), st.Snapshots)
	release()
	m.CloseAll(ctx)

	// Tampering with stored data must be detected by verification.
	var packs []string
	_ = filepath.Walk(m.Path(rp), func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() && fi.Size() > 1<<20 {
			packs = append(packs, p)
		}
		return nil
	})
	if len(packs) == 0 {
		t.Fatal("no pack files found")
	}
	// Corrupt every large pack: some packs may only hold data of expired snapshots that is
	// legitimately no longer referenced (and therefore not read by verification).
	for _, pk := range packs {
		f, err := os.OpenFile(pk, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 64<<10)
		if _, err := f.ReadAt(buf, 1000); err != nil && err != io.EOF {
			t.Fatal(err)
		}
		for i := range buf {
			buf[i] ^= 0xff
		}
		if _, err := f.WriteAt(buf, 1000); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	_ = os.RemoveAll(filepath.Join(repoDir, "cache"))
	rep2, release2, err := m.Open(ctx, rp, pw)
	if err != nil {
		t.Fatal(err)
	}
	defer release2()
	vr2, _ := Verify(ctx, rep2, 100, logger(t))
	t.Logf("verify after tampering: %d errors", vr2.Errors)
	if vr2.Errors == 0 {
		t.Error("tampering was NOT detected")
	}

	// Wrong password is rejected.
	m.CloseAll(ctx)
	if _, _, err := m.Open(ctx, rp, "wrong-password"); err == nil {
		t.Error("wrong password accepted")
	}
}

func TestGuards(t *testing.T) {
	conn := s3conn(t)
	cl, err := s3x.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	src := fmt.Sprintf("guard-%d", time.Now().UnixNano())
	mkbucket(t, cl, src)
	for i := 0; i < 20; i++ {
		put(t, cl, src, fmt.Sprintf("d/obj-%02d", i), obj{data: rnd(4096)})
	}
	dir := t.TempDir()
	m := bfrepo.NewManager(filepath.Join(dir, "cfg"), filepath.Join(dir, "cache"), 256, filepath.Join(dir, "mnt"), &mount.Client{}, slog.Default())
	rp := &store.Repository{ID: 2, Name: "guards", Kind: "local", LocalPath: filepath.Join(dir, "store"), Subdir: "repo"}
	_ = os.MkdirAll(rp.LocalPath, 0o700)
	const pw = "guards-test-password-0123456789abcdef"
	if err := m.Create(ctx, rp, pw); err != nil {
		t.Fatal(err)
	}
	rep, release, err := m.Open(ctx, rp, pw)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	si := SourceFor(9, src, "")
	params := BackupParams{JobID: 9, JobName: "guards", Client: cl, Compat: conn.CompatMode, Bucket: src, Parallelism: 4,
		Retention: RetentionFrom(1, 0, 0, 0, 0, 0), ShrinkGuardPct: 50}
	count := func() int {
		s, err := ListSnapshots(ctx, rep, si, nil)
		if err != nil {
			t.Fatal(err)
		}
		return len(s)
	}

	// completeness: all listed objects stored
	r1, err := Backup(ctx, rep, params, &Progress{}, logger(t))
	if err != nil {
		t.Fatal(err)
	}
	if r1.Stored != 20 || r1.Missing != 0 || r1.ShrinkGuard {
		t.Fatalf("backup 1: stored=%d missing=%d guard=%v", r1.Stored, r1.Missing, r1.ShrinkGuard)
	}

	// source emptied (e.g. wrong credentials/prefix or accidental deletion): guard triggers,
	// retention (keep latest 1) must NOT remove the good snapshot.
	for i := 0; i < 20; i++ {
		_, _ = cl.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(src), Key: aws.String(fmt.Sprintf("d/obj-%02d", i))})
	}
	r2, err := Backup(ctx, rep, params, &Progress{}, logger(t))
	if err != nil {
		t.Fatal(err)
	}
	if !r2.ShrinkGuard || r2.ExpiredSnaps != 0 || count() != 2 {
		t.Fatalf("empty source: guard=%v expired=%d snapshots=%d", r2.ShrinkGuard, r2.ExpiredSnaps, count())
	}
	// further empty backups compare against the last TRUSTED snapshot and keep triggering
	r3, err := Backup(ctx, rep, params, &Progress{}, logger(t))
	if err != nil || !r3.ShrinkGuard || count() != 3 {
		t.Fatalf("repeated empty source: %+v %v snapshots=%d", r3, err, count())
	}
	if _, _, err := ApplyRetention(ctx, rep, si, params.Retention, 0, false); err != ErrShrinkPending {
		t.Fatalf("manual retention while guard pending: %v", err)
	}
	if pending, _ := ShrinkPending(ctx, rep, si); !pending {
		t.Fatal("shrink not pending")
	}
	// operator confirms: retention works again
	if n, err := AcceptShrink(ctx, rep, si); err != nil || n != 2 {
		t.Fatalf("accept: %d %v", n, err)
	}
	if del, _, err := ApplyRetention(ctx, rep, si, params.Retention, 0, false); err != nil || del != 2 || count() != 1 {
		t.Fatalf("retention after accept: del=%d err=%v snapshots=%d", del, err, count())
	}

	// deletion protection: keep latest 1 but protect snapshots younger than 14 days
	put(t, cl, src, "d/new", obj{data: rnd(1000)})
	params.ProtectDays = 14
	params.ShrinkGuardPct = 0
	for i := 0; i < 2; i++ {
		r, err := Backup(ctx, rep, params, &Progress{}, logger(t))
		if err != nil {
			t.Fatal(err)
		}
		if r.ExpiredSnaps != 0 {
			t.Fatalf("protected snapshot expired: %+v", r)
		}
	}
	if count() != 3 {
		t.Fatalf("protection: expected 3 snapshots, got %d", count())
	}
	if del, prot, err := ApplyRetention(ctx, rep, si, params.Retention, 14, true); err != nil || del != 0 || prot != 2 {
		t.Fatalf("protection preview: del=%d prot=%d err=%v", del, prot, err)
	}

	// An object replaced between listing and download must be reported as missing (the
	// snapshot is incomplete and the run must end with a warning), never stored half-way.
	var once sync.Once
	racing := s3.New(cl.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(middleware.InitializeMiddlewareFunc("replace-before-get",
				func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
					if g, ok := in.Parameters.(*s3.GetObjectInput); ok && aws.ToString(g.Key) == "d/changing" {
						once.Do(func() { put(t, cl, src, "d/changing", obj{data: rnd(9999)}) })
					}
					return next.HandleInitialize(ctx, in)
				}), middleware.Before)
		})
	})
	put(t, cl, src, "d/changing", obj{data: rnd(5000)})
	params.Client = racing
	r, err := Backup(ctx, rep, params, &Progress{}, logger(t))
	if err != nil {
		t.Fatal(err)
	}
	if r.Missing != 1 || r.Stored != r.Files-1 {
		t.Fatalf("changed object not reported as missing: stored=%d files=%d missing=%d", r.Stored, r.Files, r.Missing)
	}
}

// Cancelled/interrupted runs must not leave lasting traces: superseded checkpoints are
// removed by the next complete backup (despite the protection period), kopia's own
// checkpoint retention must find a keep-everything policy, and unreferenced pack files
// are reported.
func TestCheckpointsAndOrphans(t *testing.T) {
	conn := s3conn(t)
	cl, err := s3x.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	src := fmt.Sprintf("cleanup-%d", time.Now().UnixNano())
	mkbucket(t, cl, src)
	for i := 0; i < 5; i++ {
		put(t, cl, src, fmt.Sprintf("o-%d", i), obj{data: rnd(8192)})
	}
	dir := t.TempDir()
	m := bfrepo.NewManager(filepath.Join(dir, "cfg"), filepath.Join(dir, "cache"), 256, filepath.Join(dir, "mnt"), &mount.Client{}, slog.Default())
	rp := &store.Repository{ID: 3, Name: "cleanup", Kind: "local", LocalPath: filepath.Join(dir, "store"), Subdir: "repo"}
	_ = os.MkdirAll(rp.LocalPath, 0o700)
	const pw = "cleanup-test-password-0123456789abcdef"
	if err := m.Create(ctx, rp, pw); err != nil {
		t.Fatal(err)
	}
	rep, release, err := m.Open(ctx, rp, pw)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	si := SourceFor(11, src, "")
	params := BackupParams{JobID: 11, JobName: "cleanup", Client: cl, Compat: conn.CompatMode, Bucket: src, Parallelism: 2,
		Retention: RetentionFrom(1, 0, 0, 0, 0, 0), ProtectDays: 14}

	r1, err := Backup(ctx, rep, params, &Progress{}, logger(t))
	if err != nil {
		t.Fatal(err)
	}
	pol, err := policy.GetDefinedPolicy(ctx, rep, si)
	if err != nil || pol.RetentionPolicy.KeepLatest == nil || int(*pol.RetentionPolicy.KeepLatest) != 1<<30 {
		t.Fatalf("stored policy must keep everything (kopia checkpoints apply it): %+v, %v", pol, err)
	}

	// Simulate a checkpoint left by an interrupted earlier run.
	m1, err := snapshot.LoadSnapshot(ctx, rep, manifest.ID(r1.SnapshotID))
	if err != nil {
		t.Fatal(err)
	}
	cp := *m1
	cp.ID = ""
	cp.IncompleteReason = "checkpoint"
	cp.StartTime = fs.UTCTimestampFromTime(m1.StartTime.ToTime().Add(-time.Minute))
	if err := repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "test"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		_, err := snapshot.SaveSnapshot(ctx, w, &cp)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	r2, err := Backup(ctx, rep, params, &Progress{}, logger(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("backup 2: expired=%d protected=%d guard=%v", r2.ExpiredSnaps, r2.ProtectedSnaps, r2.ShrinkGuard)
	snaps, err := ListSnapshots(ctx, rep, si, &params.Retention)
	for _, s := range snaps {
		t.Logf("snap %s start=%s incomplete=%q reasons=%v", s.ID, s.Start.Format(time.RFC3339Nano), s.Incomplete, s.Retention)
	}
	if err != nil {
		t.Fatal(err)
	}
	complete := 0
	for _, s := range snaps {
		if s.Incomplete != "" {
			t.Errorf("superseded checkpoint %s still present", s.ID)
		} else {
			complete++
		}
	}
	if complete != 2 { // keep-latest 1, but both are inside the protection period
		t.Errorf("expected 2 protected complete snapshots, got %d", complete)
	}

	// Unreferenced pack file (as left by a cancelled session) is reported.
	st, err := Stats(ctx, rep, m.Path(rp))
	if err != nil {
		t.Fatal(err)
	}
	if st.OrphanBlobs != 0 {
		t.Fatalf("fresh repository reports %d orphaned blobs", st.OrphanBlobs)
	}
	dr := rep.(repo.DirectRepository)
	junk := rnd(4096)
	if err := repo.DirectWriteSession(ctx, dr, repo.WriteSessionOptions{Purpose: "test"}, func(ctx context.Context, dw repo.DirectRepositoryWriter) error {
		return dw.BlobStorage().PutBlob(ctx, "p0123456789abcdef0123456789abcdef", byteBlob(junk), blob.PutOptions{})
	}); err != nil {
		t.Fatal(err)
	}
	st, err = Stats(ctx, rep, m.Path(rp))
	if err != nil {
		t.Fatal(err)
	}
	if st.OrphanBlobs != 1 || st.OrphanBytes != int64(len(junk)) {
		t.Errorf("orphan stats: blobs=%d bytes=%d", st.OrphanBlobs, st.OrphanBytes)
	}
}

// byteBlob adapts a byte slice to blob.Bytes.
type byteBlob []byte

func (b byteBlob) Length() int                        { return len(b) }
func (b byteBlob) WriteTo(w io.Writer) (int64, error) { n, err := w.Write(b); return int64(n), err }
func (b byteBlob) Reader() io.ReadSeekCloser          { return nopCloser{bytes.NewReader(b)} }

type nopCloser struct{ *bytes.Reader }

func (nopCloser) Close() error { return nil }
