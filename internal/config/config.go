// Package config loads blobfish runtime configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// KeyMode selects how the master key (KEK) protecting stored secrets is obtained.
type KeyMode string

const (
	KeyModeFile       KeyMode = "file"
	KeyModePassphrase KeyMode = "passphrase"
)

// Config holds all runtime settings.
type Config struct {
	DataDir       string
	Listen        string
	TLSCert       string
	TLSKey        string
	TLSDisable    bool // only allowed together with BehindProxy
	BehindProxy   bool
	TLSExtraSANs  []string
	KeyMode       KeyMode
	KeyFile       string
	MountdSocket  string
	MountRoot     string
	LocalRoot     string // local (non-NFS) repositories must live below this directory
	CacheMB       int64
	SessionIdle   time.Duration
	SessionMax    time.Duration
	MaxConcurrent int
	LogLevel      string
	AppUID        int
	AppGID        int
	// ProtectDays: snapshots younger than this are never deleted by retention. Only settable on
	// the host (env), so a compromised GUI account cannot wipe recent backups.
	ProtectDays int
	// PublicURL is used for links in notifications (optional).
	PublicURL string
}

// Load reads configuration from the environment and validates it.
func Load() (*Config, error) {
	c := &Config{
		DataDir:       env("BLOBFISH_DATA_DIR", "/data"),
		Listen:        env("BLOBFISH_LISTEN", ":8443"),
		TLSCert:       os.Getenv("BLOBFISH_TLS_CERT"),
		TLSKey:        os.Getenv("BLOBFISH_TLS_KEY"),
		TLSDisable:    envBool("BLOBFISH_TLS_DISABLE"),
		BehindProxy:   envBool("BLOBFISH_BEHIND_PROXY"),
		KeyMode:       KeyMode(env("BLOBFISH_KEY_MODE", string(KeyModeFile))),
		KeyFile:       defaultKeyFile(),
		MountdSocket:  env("BLOBFISH_MOUNTD_SOCKET", "/run/blobfish/mountd.sock"),
		MountRoot:     env("BLOBFISH_MOUNT_ROOT", "/mnt/blobfish"),
		LocalRoot:     env("BLOBFISH_LOCAL_REPO_ROOT", "/repos"),
		LogLevel:      env("BLOBFISH_LOG_LEVEL", "info"),
		SessionIdle:   envDuration("BLOBFISH_SESSION_IDLE", 30*time.Minute),
		SessionMax:    envDuration("BLOBFISH_SESSION_MAX", 12*time.Hour),
		CacheMB:       int64(envInt("BLOBFISH_CACHE_MB", 2048)),
		MaxConcurrent: envInt("BLOBFISH_MAX_CONCURRENT_RUNS", 2),
		AppUID:        envInt("BLOBFISH_APP_UID", 10001),
		AppGID:        envInt("BLOBFISH_APP_GID", 10001),
		ProtectDays:   envInt("BLOBFISH_PROTECT_DAYS", 14),
		PublicURL:     strings.TrimRight(os.Getenv("BLOBFISH_PUBLIC_URL"), "/"),
	}
	if s := os.Getenv("BLOBFISH_TLS_SANS"); s != "" {
		for _, p := range strings.Split(s, ",") {
			if p = strings.TrimSpace(p); p != "" {
				c.TLSExtraSANs = append(c.TLSExtraSANs, p)
			}
		}
	}
	switch c.KeyMode {
	case KeyModeFile, KeyModePassphrase:
	default:
		return nil, fmt.Errorf("BLOBFISH_KEY_MODE must be %q or %q", KeyModeFile, KeyModePassphrase)
	}
	if c.TLSDisable && !c.BehindProxy {
		return nil, fmt.Errorf("BLOBFISH_TLS_DISABLE requires BLOBFISH_BEHIND_PROXY=true (TLS must be terminated by a reverse proxy)")
	}
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return nil, fmt.Errorf("BLOBFISH_TLS_CERT and BLOBFISH_TLS_KEY must be set together")
	}
	for k, id := range map[string]int{"BLOBFISH_APP_UID": c.AppUID, "BLOBFISH_APP_GID": c.AppGID} {
		if id < 0 || id > math.MaxInt32 { // larger values would wrap around, 1<<32 to root
			return nil, fmt.Errorf("%s=%d is not a valid id", k, id)
		}
	}
	if c.MaxConcurrent < 1 {
		c.MaxConcurrent = 1
	}
	if c.ProtectDays < 0 {
		c.ProtectDays = 0
	}
	if c.CacheMB < 128 {
		c.CacheMB = 128
	}
	c.DataDir = filepath.Clean(c.DataDir)
	c.MountRoot = filepath.Clean(c.MountRoot)
	c.LocalRoot = filepath.Clean(c.LocalRoot)
	return c, nil
}

// DBPath returns the SQLite database location.
func (c *Config) DBPath() string { return filepath.Join(c.DataDir, "blobfish.db") }

// KopiaConfigDir returns the directory holding kopia connection configs.
func (c *Config) KopiaConfigDir() string { return filepath.Join(c.DataDir, "kopia") }

// CacheDir returns the kopia cache root.
func (c *Config) CacheDir() string { return filepath.Join(c.DataDir, "cache") }

// TLSDir returns the directory for auto-generated TLS material.
func (c *Config) TLSDir() string { return filepath.Join(c.DataDir, "tls") }

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return def
}

func envBool(k string) bool {
	v := strings.ToLower(os.Getenv(k))
	return v == "1" || v == "true" || v == "yes"
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envDuration(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return def
}

// Key file locations: the key volume (recommended) and a Docker secret (alternative).
const (
	KeyVolumeFile = "/keys/master.key"
	KeySecretFile = "/run/secrets/blobfish_master_key" //nolint:gosec // path, not a secret
)

// defaultKeyFile prefers BLOBFISH_KEY_FILE, then the key volume, then a Docker secret.
func defaultKeyFile() string {
	if v := os.Getenv("BLOBFISH_KEY_FILE"); v != "" {
		return v
	}
	if _, err := os.Stat(KeyVolumeFile); err != nil {
		// a secret that exists but is not accessible must be reported as such, not as "missing"
		if _, err2 := os.Lstat(KeySecretFile); err2 == nil || !errors.Is(err2, os.ErrNotExist) {
			return KeySecretFile
		}
	}
	return KeyVolumeFile
}
