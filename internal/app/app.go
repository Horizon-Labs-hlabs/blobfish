// Package app wires storage, secrets, repositories and the job runner together and
// provides the operations used by the web interface.
package app

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	kopiarepo "github.com/kopia/kopia/repo"

	"github.com/blobfish/blobfish/internal/config"
	"github.com/blobfish/blobfish/internal/mount"
	"github.com/blobfish/blobfish/internal/repo"
	"github.com/blobfish/blobfish/internal/s3x"
	"github.com/blobfish/blobfish/internal/secrets"
	"github.com/blobfish/blobfish/internal/store"
)

// Meta keys.
const (
	MetaKCV       = "kcv"
	MetaKDF       = "kdf"
	MetaSetupDone = "setup_done"
)

// App is the application core.
type App struct {
	Cfg     *config.Config
	Store   *store.Store
	Box     *secrets.Box
	Repos   *repo.Manager
	Mounter *mount.Client
	Log     *slog.Logger
	Runner  *Runner

	SetupToken string

	unlockMu sync.Mutex
}

// New creates the application core.
func New(cfg *config.Config, st *store.Store, log *slog.Logger) *App {
	mc := &mount.Client{Socket: cfg.MountdSocket, Root: cfg.MountRoot}
	a := &App{
		Cfg:     cfg,
		Store:   st,
		Box:     secrets.NewBox(),
		Mounter: mc,
		Log:     log,
		Repos:   repo.NewManager(cfg.KopiaConfigDir(), cfg.CacheDir(), cfg.CacheMB, cfg.MountRoot, mc, log),
	}
	a.Runner = newRunner(a, cfg.MaxConcurrent)
	return a
}

// SetupDone reports whether initial setup has been completed.
func (a *App) SetupDone(ctx context.Context) bool {
	v, _ := a.Store.GetMeta(ctx, MetaSetupDone)
	return string(v) == "1"
}

// UnlockWithKeyFile loads the KEK from the configured key file (file mode).
func (a *App) UnlockWithKeyFile(ctx context.Context) error {
	key, err := secrets.LoadKeyFile(a.Cfg.KeyFile)
	if err != nil {
		return err
	}
	return a.unlock(ctx, key)
}

// UnlockWithKeyFileKey loads an already read key (e.g. passed by the root supervisor via pipe).
func (a *App) UnlockWithKeyFileKey(ctx context.Context, key []byte) error {
	defer func() {
		for i := range key {
			key[i] = 0
		}
	}()
	return a.unlock(ctx, key)
}

// UnlockWithPassphrase derives the KEK from a passphrase (passphrase mode). On a fresh
// installation the KDF parameters are created.
func (a *App) UnlockWithPassphrase(ctx context.Context, passphrase string) error {
	a.unlockMu.Lock()
	defer a.unlockMu.Unlock()
	raw, err := a.Store.GetMeta(ctx, MetaKDF)
	if err != nil {
		return err
	}
	var p secrets.KDFParams
	if raw == nil {
		if p, err = secrets.DefaultKDFParams(); err != nil {
			return err
		}
		b, _ := json.Marshal(p)
		if err := a.Store.SetMeta(ctx, MetaKDF, b); err != nil {
			return err
		}
	} else if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	key := secrets.DeriveKey(passphrase, p)
	defer func() {
		for i := range key {
			key[i] = 0
		}
	}()
	return a.unlock(ctx, key)
}

func (a *App) unlock(ctx context.Context, key []byte) error {
	kcv, err := a.Store.GetMeta(ctx, MetaKCV)
	if err != nil {
		return err
	}
	newKCV, err := a.Box.SetKey(key, kcv)
	if err != nil {
		return err
	}
	if newKCV != nil {
		if err := a.Store.SetMeta(ctx, MetaKCV, newKCV); err != nil {
			a.Box.Lock()
			return err
		}
	}
	return nil
}

// Locked reports whether secrets are unavailable.
func (a *App) Locked() bool { return !a.Box.Unlocked() }

// ---------- secrets helpers ----------

// SealConn returns a SealFunc for connection credentials.
func (a *App) SealConn(accessKey, secretKey string) store.SealFunc {
	return func(id int64) ([]byte, []byte, error) {
		ak, err := a.Box.SealString(secrets.AAD("s3_connections", "access_key", id), accessKey)
		if err != nil {
			return nil, nil, err
		}
		sk, err := a.Box.SealString(secrets.AAD("s3_connections", "secret_key", id), secretKey)
		return ak, sk, err
	}
}

// ConnParams decrypts a connection.
func (a *App) ConnParams(c *store.Connection) (s3x.Conn, error) {
	ak, err := a.Box.OpenString(secrets.AAD("s3_connections", "access_key", c.ID), c.AccessKey)
	if err != nil {
		return s3x.Conn{}, fmt.Errorf("Zugangsdaten nicht entschlüsselbar: %w", err)
	}
	sk, err := a.Box.OpenString(secrets.AAD("s3_connections", "secret_key", c.ID), c.SecretKey)
	if err != nil {
		return s3x.Conn{}, fmt.Errorf("Zugangsdaten nicht entschlüsselbar: %w", err)
	}
	return s3x.Conn{Endpoint: c.Endpoint, Region: c.Region, AccessKey: ak, SecretKey: sk, PathStyle: c.PathStyle,
		SkipTLSVerify: c.SkipTLSVerify, CAPEM: c.CAPEM, CompatMode: c.CompatMode}, nil
}

// ClientForConnection builds an S3 client.
func (a *App) ClientForConnection(c *store.Connection) (*s3.Client, error) {
	p, err := a.ConnParams(c)
	if err != nil {
		return nil, err
	}
	return s3x.NewClient(p)
}

// ClientForBucket returns client, connection and bucket.
func (a *App) ClientForBucket(ctx context.Context, bucketID int64) (*s3.Client, *store.Connection, *store.Bucket, error) {
	b, err := a.Store.GetBucket(ctx, bucketID)
	if err != nil {
		return nil, nil, nil, err
	}
	c, err := a.Store.GetConnection(ctx, b.ConnectionID)
	if err != nil {
		return nil, nil, nil, err
	}
	cl, err := a.ClientForConnection(c)
	return cl, c, b, err
}

// NewRepoPassword generates a 256-bit random repository password.
func NewRepoPassword() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// SealRepoPassword returns a sealer for repositories.password.
func (a *App) SealRepoPassword(pw string) func(int64) ([]byte, error) {
	return func(id int64) ([]byte, error) {
		return a.Box.SealString(secrets.AAD("repositories", "password", id), pw)
	}
}

// RepoPassword decrypts a repository password.
func (a *App) RepoPassword(r *store.Repository) (string, error) {
	if len(r.Password) == 0 {
		return "", errors.New("kein Passwort gespeichert")
	}
	return a.Box.OpenString(secrets.AAD("repositories", "password", r.ID), r.Password)
}

// SealTOTP seals a TOTP secret for a user.
func (a *App) SealTOTP(userID int64, secret string) ([]byte, error) {
	return a.Box.SealString(secrets.AAD("users", "totp_secret", userID), secret)
}

// OpenTOTP decrypts a TOTP secret.
func (a *App) OpenTOTP(u *store.User) (string, error) {
	return a.Box.OpenString(secrets.AAD("users", "totp_secret", u.ID), u.TOTPSecret)
}

// OpenRepo opens a repository with its stored password; call release when done.
func (a *App) OpenRepo(ctx context.Context, r *store.Repository) (kopiarepo.Repository, func(), error) {
	if !r.Initialized {
		return nil, nil, errors.New("Repository ist nicht initialisiert/verbunden")
	}
	pw, err := a.RepoPassword(r)
	if err != nil {
		return nil, nil, err
	}
	return a.Repos.Open(ctx, r, pw)
}

// Housekeeping runs periodic cleanup until ctx ends.
func (a *App) Housekeeping(ctx context.Context) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			now := time.Now()
			_ = a.Store.PurgeSessions(ctx, now.Add(-a.Cfg.SessionIdle), now.Add(-a.Cfg.SessionMax))
			_ = a.Store.PruneRuns(ctx, now.AddDate(0, 0, -180))
			a.Repos.CloseIdle(ctx, 15*time.Minute)
		}
	}
}
