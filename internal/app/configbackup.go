package app

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	kopiarepo "github.com/kopia/kopia/repo"

	"github.com/Horizon-Labs-hlabs/blobfish/internal/engine"
)

const configReadme = `blobfish – Konfigurationssicherung
==================================

blobfish.db ist eine konsistente Kopie der blobfish-Datenbank: S3-Verbindungen, Buckets,
Repositories, Backup-Jobs, Benutzer (nur Passwort-Hashes), Verlauf und Audit-Log.
Zugangsdaten darin sind mit dem MASTER-KEY versiegelt (XChaCha20-Poly1305) – ohne den
Master-Key bzw. die Master-Passphrase sind sie unbrauchbar.

Wiederherstellung (neuer Host, leeres /data):
  1. Repository mit dem Recovery-Kit per kopia-CLI verbinden (siehe docs/disaster-recovery.md)
  2. kopia snapshot list blobfish-config@blobfish:/blobfish/config
  3. kopia restore <snapshot-id> /tmp/blobfish-config
  4. blobfish.db nach /data/blobfish.db kopieren (Eigentümer 10001:10001, Rechte 0600)
  5. blobfish mit DEMSELBEN Master-Key (bzw. derselben Passphrase) starten
`

// BackupConfig stores a consistent copy of the configuration database in the repository.
// Sessions are removed from the copy.
func (a *App) BackupConfig(ctx context.Context, rep kopiarepo.Repository) (string, error) {
	dir := filepath.Join(a.Cfg.CacheDir(), "config-export")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	dbPath := filepath.Join(dir, "blobfish.db")
	_ = os.Remove(dbPath)
	if _, err := a.Store.DB.ExecContext(ctx, `VACUUM INTO ?`, dbPath); err != nil {
		return "", fmt.Errorf("export config: %w", err)
	}
	cp, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		return "", err
	}
	_, err = cp.ExecContext(ctx, `DELETE FROM sessions`)
	if err == nil {
		_, err = cp.ExecContext(ctx, `VACUUM`)
	}
	cp.Close()
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dbPath, 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "README.txt"), []byte(configReadme), 0o600); err != nil {
		return "", err
	}
	return engine.SnapshotConfig(ctx, rep, dir)
}
