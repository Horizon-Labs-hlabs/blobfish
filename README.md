<p align="center">
  <img src="docs/assets/blobfish-logo.png" alt="blobfish – Backup for S3" width="560">
</p>

<p align="center"><strong>Verschlüsselte, deduplizierte Backups für S3 – mit Restore auf Ordner-Ebene.</strong><br>
Ein Produkt von <a href="https://hlabs.biz">Horizon Labs</a></p>

# blobfish

**blobfish** sichert Daten aus S3-Buckets verschlüsselt, dedupliziert und komprimiert in ein Backup-Repository (NFS oder lokales Volume) und stellt sie zuverlässig wieder her, auch ordnerweise und in beliebige andere Buckets. Bedient wird es über eine schlanke Web-GUI mit Login. blobfish läuft als einzelner Docker-Container (≈ 60 MB).

- **S3-Verbindungen einmal anlegen** und Buckets je Bucket als *Backup-Quelle* und/oder *Restore-Ziel* freigeben. Unterstützt werden AWS S3 und S3-kompatible Speicher; automatisiert getestet wird gegen SeaweedFS, für andere Anbieter gibt es Path-Style und einen Kompatibilitätsmodus.
- **Backup-Jobs** mit Prefix, Include/Exclude-Mustern, Cron-Zeitplan, GFS-Aufbewahrung und manuellem Start.
- **Snapshots durchsuchen**, einzelne Objekte herunterladen oder als `.tar.gz` exportieren.
- **Restore auf Ordner-Ebene** in jeden freigegebenen Bucket und Prefix, mit Probelauf, Konfliktmodus und SHA-256-Prüfung nach dem Upload.
- **NFS-Repository per GUI einbinden** (NFSv4.x). Verifikation und Maintenance laufen nach Zeitplan, ein Speicher-Dashboard zeigt den Platzverbrauch.

## Dokumentation

| Dokument | Inhalt |
|---|---|
| [docs/deployment.md](docs/deployment.md) | Voraussetzungen, NFS-Export, minimale S3-Rechte, Installation, TLS/Reverse Proxy, Härtung |
| [docs/operations.md](docs/operations.md) | Zeitpläne, Speicherfreigabe, blobfish selbst sichern, Updates, Monitoring, Fehlersuche, Umzug |
| [docs/disaster-recovery.md](docs/disaster-recovery.md) | Wiederherstellung nach Verlust von Container, `/data` oder Master-Key; Restore ohne blobfish |
| [SECURITY.md](SECURITY.md) | Sicherheitsmodell, Kryptografie, Abhängigkeiten |

## Schnellstart

Kurzfassung; die ausführliche Anleitung inklusive NFS-Export und S3-Rechten steht in [docs/deployment.md](docs/deployment.md).

```bash
# Deploy-Bundle des aktuellen Releases (GitHub → Releases) entpacken, dann:
docker compose pull
docker compose run --rm blobfish key init   # Master-Key erzeugen – ausgegebenen Key im Passwort-Manager ablegen!
docker compose up -d
docker compose logs blobfish | grep -E "setup token|cert_sha256"
```

Dann `https://<host>:8443` öffnen. Der Fingerprint des selbstsignierten Zertifikats steht im Log (`cert_sha256`); ein eigenes Zertifikat lässt sich per `BLOBFISH_TLS_CERT`/`BLOBFISH_TLS_KEY` einbinden. In der GUI Setup-Token und Admin-Konto eingeben, danach:

1. **S3-Verbindungen** → Verbindung anlegen → testen → Buckets registrieren (Quelle/Ziel).
2. **Repositories** → NFS-Freigabe (oder lokales Volume) einbinden → **Recovery-Kit herunterladen und offline aufbewahren**.
3. **Backup-Jobs** → Job anlegen → „Jetzt sichern“.
4. **Snapshots & Restore** → Snapshot öffnen → Ordner/Objekte wählen → Wiederherstellen.

> ⚠️ Den Master-Key (Ausgabe von `key init`, jederzeit über `docker compose exec blobfish blobfish key show`) und das Recovery-Kit jedes Repositories sicher und **getrennt vom Backup** aufbewahren. Ohne das Repository-Passwort aus dem Kit ist nach dem Verlust von `/data` keine Wiederherstellung möglich.

## Architektur

```
            ┌──────────────── Container ───────────────────────────────────────┐
 Browser ──▶│ blobfish serve (UID 10001, ohne Capabilities)                    │
  HTTPS     │  ├─ Web-GUI (Go html/template, eigenes JS, strikte CSP)          │
            │  ├─ Job-Runner + Scheduler (Cron, Catch-up, Locks pro Repo)      │
            │  ├─ Secret-Store (SQLite, XChaCha20-Poly1305, Argon2id)          │
            │  ├─ Engine: S3 ⇄ kopia (Dedup, AES-256-GCM, zstd, ECC)          │──▶ S3 (Quelle/Ziel)
            │  └─ Unix-Socket ─▶ blobfish mountd (root, nur mount/umount NFS)  │──▶ NFSv4 Repository
            └──────────────────────────────────────────────────────────────────┘
```

| Paket | Aufgabe |
|---|---|
| `internal/s3fs` | stellt Bucket/Prefix als Dateibaum für kopia bereit; verlustfreie Namenskodierung, Metadaten-Sidecar |
| `internal/engine` | Backup, Restore (S3 / tar.gz), Browse, Verifikation, Maintenance, Statistik |
| `internal/repo` | Kapselung der kopia-Library (Repository anlegen/verbinden/öffnen, Policies) |
| `internal/s3x` | S3-Client (aws-sdk-go-v2), Multipart-Upload mit SHA-256- bzw. MD5-Prüfsummen |
| `internal/mount` | privilegierter NFS-Mount-Helper mit Allow-List und Client |
| `internal/secrets`, `internal/auth` | Envelope-Verschlüsselung, Argon2id, TOTP, Sessions, Throttling |
| `internal/app`, `internal/web` | Runner/Scheduler und Web-Oberfläche |

## Speicherstrategie (Deduplizierung)

- **Content-Defined Chunking** (kopia `DYNAMIC-4M-BUZHASH`): Gleiche Daten werden nur einmal gespeichert, egal ob sie in mehreren Objekten, Buckets, Jobs oder Snapshots vorkommen. Mehrere Jobs können sich ein Repository teilen und profitieren dann gegenseitig. Die Chunk-IDs sind mit einem HMAC geschlüsselt, Deduplizierung funktioniert also auch mit Verschlüsselung.
- **Inkrementell ohne Download**: Unveränderte Objekte (gleiche Größe, gleicher Zeitstempel, **gleiche ETag**) werden aus dem vorigen Snapshot übernommen, ohne sie aus S3 zu lesen. Das spart Zeit und Egress-Kosten. Die ETag ist Teil des Vergleichs, deshalb wird auch ein Überschreiben innerhalb derselben Sekunde erkannt.
- **zstd-Kompression**, ohne bereits komprimierte Formate (jpg, mp4, zip …). Die Daten liegen in ~20 MB großen Pack-Dateien, was NFS-freundlich ist.
- **Aufbewahrung nach GFS** (letzte/stündlich/täglich/wöchentlich/monatlich/jährlich) je Job. Die Speicherfreigabe übernimmt die Full-Maintenance mit kopias Sicherheitsabständen: Gelöscht werden nur Daten, die kein Snapshot mehr referenziert.
- Das Dashboard zeigt den belegten Platz, die logische Datenmenge und den Ersparnisfaktor.

## Sicherheit

Kurzfassung (Details in [SECURITY.md](SECURITY.md)):

- **Backup-Daten**: kopia-Format v3, AES-256-GCM mit eigenem Schlüssel pro Inhalt (HMAC-SHA256), BLAKE3-256, Reed-Solomon-ECC gegen Bit-Rot. Das Repository-Passwort hat 256 Bit und ist zufällig erzeugt.
- **Gespeicherte Secrets** (S3-Keys, Repo-Passwörter, TOTP): XChaCha20-Poly1305, an Tabelle, Spalte und Zeile gebunden. Der Master-Key liegt in einem root-only Volume (wird per Pipe an die App übergeben) **oder** wird per Argon2id aus einer Passphrase abgeleitet (`BLOBFISH_KEY_MODE=passphrase`, Entsperren nach jedem Start).
- **Login**: Argon2id, optional TOTP-2FA, serverseitige Sessions mit `__Host-`-Cookies (Secure, HttpOnly, SameSite=Strict), CSRF-Token plus Fetch-Metadata-Prüfung, exponentielles Throttling, Audit-Log. Für kritische Aktionen ist eine erneute Passworteingabe nötig.
- **Web**: HTTPS (TLS 1.2+, AEAD-Suiten), HSTS, strikte CSP ohne Inline-Script, `X-Frame-Options: DENY`. Downloads werden immer als `application/octet-stream` ausgeliefert.
- **Least Privilege**: Die App läuft als UID 10001 ohne Capabilities. Nur der Mount-Helper ist root und akzeptiert ausschließlich validierte Mount-Requests; `nosuid,nodev,noexec,hard` sind erzwungen. Das Root-Dateisystem ist schreibgeschützt.
- **Lieferkette**: wenige Abhängigkeiten, gepinnte Images, `govulncheck` und Trivy in der CI. Aktueller Stand: **0 bekannte Schwachstellen**.

## Restore-Sicherheit

- Jeder Restore liest die Daten über kopia, also authentifiziert entschlüsselt. Hochgeladen wird mit **SHA-256-Prüfsumme pro Teil**, die S3 serverseitig prüft (im Kompatibilitätsmodus Content-MD5). Optional liest blobfish das Objekt danach zurück und vergleicht es.
- Ein **Probelauf** zeigt Umfang und Konflikte. Fehlgeschlagene Objekte lassen sich gezielt wiederholen.
- Die **Verifikation** (geplant oder manuell) prüft alle Snapshots auf Vollständigkeit und liest einen einstellbaren Anteil der Daten vollständig.
- **Notfall ohne blobfish**: Das Repository ist ein Standard-kopia-Repository. Siehe [docs/disaster-recovery.md](docs/disaster-recovery.md).

## Zuverlässigkeit & Schutz vor Datenverlust

| Anforderung | Umsetzung |
|---|---|
| Kein unbemerkt unvollständiges Backup | Abgleich „gelistet vs. gespeichert“ nach jedem Lauf; Warnung bzw. Fehler im Dashboard, Benachrichtigung per Webhook/E-Mail, Meldung bei ausgebliebenen Backups, `/healthz/backups` für Monitoring |
| Beschädigte Snapshots erkennen | geplante Verifikation (alle Snapshots + Stichprobe vollständig gelesen), Fehlerkorrektur (Reed-Solomon), Alarm bei Fehlschlag oder überfälliger Prüfung |
| Restore nach Jahren | offenes kopia-Format, Recovery-Kit, Konfigurationssicherung im Repository, getesteter Restore mit dem Standard-kopia-CLI |
| Fehlerhafte S3-Verbindung beschädigt nichts | blobfish schreibt nie in Quellen; `If-Match`, Längen- und MD5-Prüfung; Schrumpf-Schutz gegen leere oder abgeschnittene Listen |
| Schlüssel gehen nicht verloren | Recovery-Kit-Pflicht, Master-Key-Bestätigung, automatische Konfigurationssicherung in jedes Repository |
| Kein gleichzeitiges Löschen von Produktion und Backups | Quell-Zugangsdaten nur lesend, keine Löschfunktion in der GUI, Schutzfrist für junge Snapshots, Passwortpflicht für destruktive Aktionen; gegen Host-Kompromittierung: unveränderliche NAS-Snapshots (siehe [SECURITY.md](SECURITY.md)) |

## Konfiguration (Umgebungsvariablen)

| Variable | Standard | Bedeutung |
|---|---|---|
| `BLOBFISH_KEY_MODE` | `file` | `file` (Docker Secret) oder `passphrase` |
| `BLOBFISH_KEY_FILE` | `/keys/master.key` (Volume), sonst `/run/secrets/blobfish_master_key` | Pfad des Master-Keys |
| `BLOBFISH_LISTEN` | `:8443` | Listen-Adresse |
| `BLOBFISH_TLS_CERT` / `_KEY` | – | eigenes Zertifikat (sonst selbstsigniert) |
| `BLOBFISH_TLS_SANS` | – | zusätzliche Namen/IPs für das selbstsignierte Zertifikat |
| `BLOBFISH_TLS_DISABLE` + `BLOBFISH_BEHIND_PROXY` | `false` | nur hinter TLS-terminierendem Reverse Proxy |
| `BLOBFISH_LOCAL_REPO_ROOT` | `/repos` | erlaubter Bereich für lokale Repositories |
| `BLOBFISH_MAX_CONCURRENT_RUNS` | `2` | parallele Läufe |
| `BLOBFISH_CACHE_MB` | `2048` | kopia-Cache pro Repository |
| `BLOBFISH_SESSION_IDLE` / `_MAX` | `30m` / `12h` | Session-Timeouts |
| `BLOBFISH_PROTECT_DAYS` | `14` | Snapshots jünger als N Tage werden nie gelöscht (nur auf dem Host änderbar) |
| `BLOBFISH_PUBLIC_URL` | – | Basis-URL für Links in Benachrichtigungen |
| `TZ` | UTC | Zeitzone für Zeitpläne |

**NFS-Voraussetzungen:** NFSv4.x-Export, beschreibbar für UID/GID 10001 (z. B. `rw,all_squash,anonuid=10001,anongid=10001`). Der Container braucht `cap_add: SYS_ADMIN` und auf Hosts mit AppArmor `apparmor:unconfined`, siehe `deploy/docker-compose.yml`. Die Backup-Daten sind schon vor dem Versand Ende-zu-Ende verschlüsselt; Kerberos (`sec=krb5*`) wird nicht unterstützt.

**Notfall-Login:** `docker exec -it blobfish blobfish reset-password admin`. Das deaktiviert TOTP und beendet alle Sessions.

## Entwicklung & Tests

Go muss lokal nicht installiert sein, alles läuft in Containern:

```bash
scripts/go.sh test ./...          # Unit-Tests (inkl. Fuzz-Seeds)
test/e2e/run.sh                   # S3-Integrationstests gegen SeaweedFS
COMPAT=1 test/e2e/run.sh          # dito im Kompatibilitätsmodus
docker build -t blobfish:dev . && test/e2e/gui.sh   # kompletter GUI-Durchlauf inkl. NFS
test/e2e/dr.sh                    # danach: Disaster Recovery aus dem Repository
```

Nach `gui.sh` läuft eine befüllte Testinstanz. Zum Ansehen im Browser ohne vertrauenswürdiges Zertifikat lässt sie sich auf `http://localhost:8090` umschalten (Zugangsdaten in `test/e2e/data/gui-test-credentials.txt`):

```bash
cd test/e2e && docker compose -f docker-compose.app.yml -f docker-compose.gui.yml up -d blobfish
```

Aufräumen: `docker compose -f docker-compose.app.yml -f docker-compose.nfs.yml down -v`. Abkürzungen für alle Schritte stehen im `Makefile`.

## Releases

Releases entstehen automatisch, sobald ein SemVer-Tag gepusht wird:
```bash
git tag -a v0.2.0 -m "blobfish v0.2.0" && git push origin v0.2.0
```
Der Workflow [.github/workflows/release.yml](.github/workflows/release.yml) führt zuerst die komplette CI aus (Unit-, Integrations-, GUI- und Disaster-Recovery-Tests). Danach baut er das Multi-Arch-Image (amd64/arm64), prüft es mit Trivy und veröffentlicht es unter `ghcr.io/horizon-labs-hlabs/blobfish` mit den Tags `X.Y.Z`, `X.Y` und `latest`. Das Image wird mit cosign signiert und mit einer Build-Provenance-Attestierung versehen. Zum GitHub Release gehören Release Notes, das Deploy-Bundle, eine gepinnte `docker-compose.yml`, die SBOM und `SHA256SUMS`. Tags wie `v0.2.0-rc.1` werden als Pre-Release ohne `latest` veröffentlicht. Versionierung nach [SemVer](https://semver.org/lang/de/); vor 1.0 können Minor-Versionen Breaking Changes enthalten (stehen in den Release Notes).


---

© 2026 Horizon Labs
