// Package repo encapsulates all interaction with the kopia repository library so the
// rest of blobfish does not depend on kopia's (pre-1.0) API directly.
package repo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/filesystem"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/ecc"
	"github.com/kopia/kopia/repo/encryption"
	"github.com/kopia/kopia/repo/format"
	"github.com/kopia/kopia/repo/maintenance"
	"github.com/kopia/kopia/snapshot/policy"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/mount"
	"github.com/Horizon-Labs-hlabs/blobfish/internal/store"
)

// Identity used for kopia client options (also maintenance owner).
const (
	Hostname = "blobfish"
	Username = "blobfish"
)

// Repository format choices for new repositories.
const (
	HashAlgorithm       = "BLAKE3-256"
	EncryptionAlgorithm = encryption.DefaultAlgorithm // AES256-GCM-HMAC-SHA256
	SplitterAlgorithm   = "DYNAMIC-4M-BUZHASH"
	ECCOverheadPercent  = 2
)

// NeverCompress lists already-compressed file extensions (sorted, as kopia requires).
var NeverCompress = func() []string {
	l := []string{".7z", ".aac", ".apk", ".avif", ".br", ".bz2", ".docx", ".flac", ".gif", ".gz", ".heic", ".jar", ".jpeg", ".jpg",
		".lz4", ".m4a", ".m4v", ".mkv", ".mov", ".mp3", ".mp4", ".ogg", ".opus", ".png", ".pptx", ".rar", ".tgz", ".webm",
		".webp", ".xlsx", ".xz", ".zip", ".zst"}
	sort.Strings(l)
	return l
}()

// Manager opens kopia repositories and caches open handles.
type Manager struct {
	ConfigDir string
	CacheDir  string
	CacheMB   int64
	MountRoot string
	Mounter   *mount.Client
	Log       *slog.Logger

	mu      sync.Mutex
	handles map[int64]*handle
	locks   map[int64]*sync.RWMutex
}

type handle struct {
	rep      repo.Repository
	refs     int
	lastUsed time.Time
}

// NewManager creates a manager.
func NewManager(configDir, cacheDir string, cacheMB int64, mountRoot string, m *mount.Client, log *slog.Logger) *Manager {
	return &Manager{ConfigDir: configDir, CacheDir: cacheDir, CacheMB: cacheMB, MountRoot: mountRoot, Mounter: m, Log: log,
		handles: map[int64]*handle{}, locks: map[int64]*sync.RWMutex{}}
}

// Lock returns the per-repository lock: backups/restores/verify take RLock, maintenance takes Lock.
func (m *Manager) Lock(id int64) *sync.RWMutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.locks[id]
	if l == nil {
		l = &sync.RWMutex{}
		m.locks[id] = l
	}
	return l
}

// BasePath returns the directory where the repository's storage is mounted / located.
func (m *Manager) BasePath(r *store.Repository) string {
	if r.Kind == "nfs" {
		return mount.Target(m.MountRoot, r.ID)
	}
	return filepath.Clean(r.LocalPath)
}

// Path returns the kopia repository directory.
func (m *Manager) Path(r *store.Repository) string {
	return filepath.Join(m.BasePath(r), r.Subdir)
}

func (m *Manager) configFile(id int64) string {
	return filepath.Join(m.ConfigDir, strconv.FormatInt(id, 10)+".config")
}

func (m *Manager) cachePath(id int64) string {
	return filepath.Join(m.CacheDir, strconv.FormatInt(id, 10))
}

// EnsureAvailable mounts NFS repositories if needed and checks the base path.
func (m *Manager) EnsureAvailable(ctx context.Context, r *store.Repository) error {
	if r.Kind == "nfs" {
		if !m.Mounter.Mounted(r.ID) {
			opts, err := mount.ParseOptions(r.NFSOptions)
			if err != nil {
				return err
			}
			if err := m.Mounter.Mount(ctx, r.ID, r.NFSServer, r.NFSExport, r.NFSVersion, opts); err != nil {
				return err
			}
		}
	}
	st, err := os.Stat(m.BasePath(r))
	if err != nil {
		return fmt.Errorf("Repository-Speicher nicht erreichbar: %w", err)
	}
	if !st.IsDir() {
		return errors.New("Repository-Pfad ist kein Verzeichnis")
	}
	return nil
}

func (m *Manager) storage(ctx context.Context, r *store.Repository, create bool) (blob.Storage, error) {
	return filesystem.New(ctx, &filesystem.Options{Path: m.Path(r), FileMode: 0o600, DirectoryMode: 0o700}, create)
}

func (m *Manager) connectOptions(r *store.Repository) *repo.ConnectOptions {
	total := m.CacheMB << 20
	return &repo.ConnectOptions{
		ClientOptions: repo.ClientOptions{Hostname: Hostname, Username: Username, Description: r.Name},
		CachingOptions: content.CachingOptions{
			CacheDirectory:         m.cachePath(r.ID),
			ContentCacheSizeBytes:  total * 3 / 4,
			MetadataCacheSizeBytes: total / 4,
		},
	}
}

// Create initializes a new repository and connects to it.
func (m *Manager) Create(ctx context.Context, r *store.Repository, password string) error {
	if err := m.EnsureAvailable(ctx, r); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(m.Path(r), format.KopiaRepositoryBlobID+".f")); err == nil {
		return errors.New("am Zielort existiert bereits ein Repository – bitte „Bestehendes verbinden“ verwenden")
	}
	st, err := m.storage(ctx, r, true)
	if err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	defer st.Close(ctx)
	opt := &repo.NewRepositoryOptions{
		BlockFormat: format.ContentFormat{
			Hash:               HashAlgorithm,
			Encryption:         EncryptionAlgorithm,
			ECC:                ecc.AlgorithmReedSolomonWithCrc32,
			ECCOverheadPercent: ECCOverheadPercent,
			MutableParameters:  format.MutableParameters{Version: format.FormatVersion3},
		},
		ObjectFormat: format.ObjectFormat{Splitter: SplitterAlgorithm},
	}
	if err := repo.Initialize(ctx, st, opt, password); err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	return m.connect(ctx, r, st, password)
}

// Connect connects to an existing repository (disaster recovery / re-attach).
func (m *Manager) Connect(ctx context.Context, r *store.Repository, password string) error {
	if err := m.EnsureAvailable(ctx, r); err != nil {
		return err
	}
	st, err := m.storage(ctx, r, false)
	if err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	defer st.Close(ctx)
	return m.connect(ctx, r, st, password)
}

func (m *Manager) connect(ctx context.Context, r *store.Repository, st blob.Storage, password string) error {
	if err := os.MkdirAll(m.ConfigDir, 0o700); err != nil {
		return err
	}
	_ = repo.Disconnect(ctx, m.configFile(r.ID)) // clean stale config
	if err := repo.Connect(ctx, m.configFile(r.ID), st, password, m.connectOptions(r)); err != nil {
		if errors.Is(err, repo.ErrInvalidPassword) {
			return errors.New("falsches Repository-Passwort")
		}
		if errors.Is(err, repo.ErrRepositoryNotInitialized) {
			return errors.New("am angegebenen Ort wurde kein Repository gefunden")
		}
		return fmt.Errorf("connect: %w", err)
	}
	rep, release, err := m.Open(ctx, r, password)
	if err != nil {
		return err
	}
	defer release()
	return repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "blobfish-setup"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		p, err := maintenance.GetParams(ctx, w)
		if err != nil {
			return err
		}
		if p == nil || p.Owner == "" || p.Owner != w.ClientOptions().UsernameAtHost() {
			np := maintenance.DefaultParams()
			if p != nil && p.Owner != "" {
				np = *p
				m.Log.Warn("taking over kopia maintenance ownership", "repo", r.Name, "previous_owner", p.Owner)
			}
			np.Owner = w.ClientOptions().UsernameAtHost()
			if err := maintenance.SetParams(ctx, w, &np); err != nil {
				return err
			}
		}
		return policy.SetPolicy(ctx, w, policy.GlobalPolicySourceInfo, GlobalPolicy())
	})
}

// GlobalPolicy is the repository-wide default policy written by blobfish.
func GlobalPolicy() *policy.Policy {
	p := *policy.DefaultPolicy
	t, f := policy.OptionalBool(true), policy.OptionalBool(false)
	p.CompressionPolicy = policy.CompressionPolicy{CompressorName: "zstd", NeverCompress: NeverCompress}
	p.MetadataCompressionPolicy = policy.MetadataCompressionPolicy{CompressorName: "zstd-fastest"}
	p.ErrorHandlingPolicy = policy.ErrorHandlingPolicy{IgnoreFileErrors: &t, IgnoreDirectoryErrors: &f}
	p.FilesPolicy = policy.FilesPolicy{DotIgnoreFiles: []string{"%none"}, IgnoreCacheDirectories: &f, NoParentDotIgnoreFiles: true, NoParentIgnoreRules: true}
	p.Actions = policy.ActionsPolicy{}
	return &p
}

// Open returns an open repository handle (cached) and a release function.
func (m *Manager) Open(ctx context.Context, r *store.Repository, password string) (repo.Repository, func(), error) {
	m.mu.Lock()
	h := m.handles[r.ID]
	if h != nil {
		h.refs++
		h.lastUsed = time.Now()
		m.mu.Unlock()
		if err := h.rep.Refresh(ctx); err != nil {
			m.Log.Warn("repository refresh failed", "repo", r.Name, "err", err)
		}
		return h.rep, m.releaser(r.ID), nil
	}
	m.mu.Unlock()

	if err := m.EnsureAvailable(ctx, r); err != nil {
		return nil, nil, err
	}
	// The kopia connection file lives in /data and is not part of the configuration backup.
	// If it is missing (restored configuration, partially lost /data), reconnect from the
	// stored location and password.
	if _, err := os.Stat(m.configFile(r.ID)); errors.Is(err, os.ErrNotExist) {
		m.Log.Warn("kopia connection config missing – reconnecting repository", "repo", r.Name)
		st, err := m.storage(ctx, r, false)
		if err != nil {
			return nil, nil, fmt.Errorf("storage: %w", err)
		}
		cerr := m.connect(ctx, r, st, password)
		st.Close(ctx)
		if cerr != nil {
			return nil, nil, fmt.Errorf("reconnect repository: %w", cerr)
		}
		return m.Open(ctx, r, password)
	}
	rep, err := repo.Open(ctx, m.configFile(r.ID), password, &repo.Options{
		OnFatalError: func(err error) { m.Log.Error("kopia fatal error", "repo", r.Name, "err", err) },
	})
	if err != nil {
		if errors.Is(err, repo.ErrInvalidPassword) {
			return nil, nil, errors.New("Repository-Passwort ungültig")
		}
		return nil, nil, fmt.Errorf("open repository: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing := m.handles[r.ID]; existing != nil { // lost a race; use the existing handle
		_ = rep.Close(ctx)
		existing.refs++
		existing.lastUsed = time.Now()
		return existing.rep, m.releaser(r.ID), nil
	}
	m.handles[r.ID] = &handle{rep: rep, refs: 1, lastUsed: time.Now()}
	return rep, m.releaser(r.ID), nil
}

func (m *Manager) releaser(id int64) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if h := m.handles[id]; h != nil {
				h.refs--
				h.lastUsed = time.Now()
			}
		})
	}
}

// CloseIdle closes handles unused for longer than idle.
func (m *Manager) CloseIdle(ctx context.Context, idle time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, h := range m.handles {
		if h.refs <= 0 && time.Since(h.lastUsed) > idle {
			_ = h.rep.Close(ctx)
			delete(m.handles, id)
		}
	}
}

// Close closes the cached handle of a repository if it is not in use.
func (m *Manager) Close(ctx context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.handles[id]
	if h == nil {
		return nil
	}
	if h.refs > 0 {
		return errors.New("Repository wird gerade verwendet")
	}
	delete(m.handles, id)
	return h.rep.Close(ctx)
}

// Forget closes the handle and removes local config/cache of a repository (data untouched).
func (m *Manager) Forget(ctx context.Context, id int64) {
	m.mu.Lock()
	if h := m.handles[id]; h != nil {
		_ = h.rep.Close(ctx)
		delete(m.handles, id)
	}
	m.mu.Unlock()
	_ = repo.Disconnect(ctx, m.configFile(id))
	_ = os.RemoveAll(m.cachePath(id))
}

// CloseAll closes all handles (shutdown).
func (m *Manager) CloseAll(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, h := range m.handles {
		_ = h.rep.Close(ctx)
		delete(m.handles, id)
	}
}

