<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/blobfish-logo-dark.png">
    <img src="docs/assets/blobfish-logo.png" alt="blobfish – Backup for S3" width="520">
  </picture>
</p>

<h3 align="center">Verschlüsselte, deduplizierte Backups für S3-Buckets – mit Restore auf Ordner-Ebene.</h3>

<p align="center">
  Self-hosted · ein Docker-Container · Web-GUI · NFS oder lokales Repository · basiert auf <a href="https://kopia.io">kopia</a>
</p>

<p align="center">
  <a href="https://github.com/Horizon-Labs-hlabs/blobfish/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/Horizon-Labs-hlabs/blobfish/actions/workflows/ci.yml/badge.svg"></a>
  <a href="https://github.com/Horizon-Labs-hlabs/blobfish/releases"><img alt="Aktuelles Release" src="https://img.shields.io/github/v/release/Horizon-Labs-hlabs/blobfish?sort=semver"></a>
  <a href="LICENSE"><img alt="Lizenz: Apache-2.0" src="https://img.shields.io/badge/license-Apache--2.0-blue"></a>
  <a href="https://github.com/Horizon-Labs-hlabs/blobfish/pkgs/container/blobfish"><img alt="Container-Image auf GHCR" src="https://img.shields.io/badge/image-ghcr.io-2496ED?logo=docker&logoColor=white"></a>
  <img alt="Plattformen" src="https://img.shields.io/badge/platforms-amd64%20%7C%20arm64-555">
  <img alt="Go-Version" src="https://img.shields.io/github/go-mod/go-version/Horizon-Labs-hlabs/blobfish">
</p>

<p align="center">
  <a href="https://hlabs.biz/blobfish.html"><b>Website</b></a> ·
  <a href="#schnellstart"><b>Schnellstart</b></a> ·
  <a href="docs/deployment.md"><b>Deployment-Anleitung</b></a> ·
  <a href="https://github.com/Horizon-Labs-hlabs/blobfish/releases"><b>Releases</b></a> ·
  <a href="README.md"><b>🇬🇧 English</b></a>
</p>

![blobfish-Dashboard](docs/assets/screenshots/dashboard.png)

## Was ist blobfish?

**blobfish** sichert S3-Buckets – aus AWS S3 oder jedem S3-kompatiblen Object Storage – in ein
**verschlüsseltes, dedupliziertes Repository auf NFS oder einem lokalen Volume** und stellt sie
zuverlässig wieder her: ganze Buckets, einzelne Ordner (Prefixe) oder einzelne Objekte, in den
Original-Bucket oder in jeden anderen.

S3-Versionierung und Replikation schützen vor vielem, aber nicht vor allem: Eine falsche
Lifecycle-Regel, geleakte Zugangsdaten oder ein Vorfall auf Account-Ebene treffen auch diese Kopien.
blobfish hält eine **unabhängige, versionierte Kopie außerhalb des Object Storage** vor – mit einer
Web-GUI, in der ein Restore nur ein paar Klicks dauert.

## Highlights

- 🧠 **Deduplizierung über alles** – gleiche Daten werden nur einmal gespeichert, über Objekte, Buckets, Jobs und Snapshots hinweg (Content-Defined Chunking).
- ⚡ **Inkrementell ohne Download** – unveränderte Objekte (Größe, Zeitstempel, ETag) werden aus dem vorigen Snapshot übernommen; das spart Zeit und Egress-Kosten.
- 📂 **Restore auf Ordner-Ebene** – Snapshots durchsuchen, einen Prefix oder einzelne Objekte in jeden freigegebenen Bucket zurückspielen, mit Probelauf, Konfliktmodus und SHA-256-Prüfung – oder als `.tar.gz` herunterladen.
- 🔐 **Verschlüsselt, bevor die Daten den Host verlassen** – AES-256-GCM mit eigenem Schlüssel pro Inhalt, Reed-Solomon-Fehlerkorrektur gegen Bit-Rot.
- 🛡️ **Schutz vor Datenverlust** – Vollständigkeitsprüfung, *Schrumpf-Schutz* gegen leere oder abgeschnittene Quellen, Schutzfrist für junge Snapshots, geplante Verifikation.
- 🔔 **Benachrichtigungen** – Webhook (Slack, Mattermost, Discord, …) und E-Mail bei Fehlern, Warnungen und ausgebliebenen Backups; `/healthz/backups` für Uptime-Monitore.
- 🗓️ **Jobs & Aufbewahrung** – Prefixe, Include/Exclude-Muster, Cron-Zeitpläne, GFS-Aufbewahrung (letzte/stündlich/täglich/wöchentlich/monatlich/jährlich).
- 🔓 **Kein Lock-in** – das Repository ist ein Standard-kopia-Repository; ein Restore klappt auch mit dem normalen `kopia`-CLI, ganz ohne blobfish.
- 📦 **Einfacher Betrieb** – ein Container für amd64 und arm64, signierte Images mit SBOM, NFSv4-Einbindung direkt aus der GUI.

## Screenshots

| Snapshot-Browser | Restore auf Ordner-Ebene |
|---|---|
| ![Snapshot-Browser](docs/assets/screenshots/snapshot-browser.png) | ![Restore-Dialog](docs/assets/screenshots/restore.png) |
| **Dark Mode** | **Backup-Job mit Aufbewahrung** |
| ![Dashboard im Dark Mode](docs/assets/screenshots/dashboard-dark.png) | ![Backup-Job](docs/assets/screenshots/job.png) |

## Schnellstart

Voraussetzungen: Linux mit Docker Engine ≥ 24 und Docker Compose v2. Für NFS-Repositories braucht
der Kernel des Docker-Hosts den NFS-Client (`sudo modprobe -a nfs nfsv4`).

```bash
mkdir -p /opt/blobfish && cd /opt/blobfish
curl -fsSLO https://github.com/Horizon-Labs-hlabs/blobfish/releases/latest/download/docker-compose.yml
docker compose pull
docker compose run --rm blobfish key init   # Master-Key erzeugen – ausgegebenen Key im Passwort-Manager ablegen!
docker compose up -d
docker compose logs blobfish | grep -E "setup token|cert_sha256"
```

`https://<host>:8443` öffnen, den Zertifikats-Fingerprint mit `cert_sha256` vergleichen, Setup-Token
eingeben und das Admin-Konto anlegen. Danach:

1. **S3-Verbindungen** → Verbindung anlegen → testen → Buckets als *Backup-Quelle* und/oder *Restore-Ziel* registrieren.
2. **Repositories** → NFS-Freigabe (oder lokales Verzeichnis) einbinden → **Recovery-Kit herunterladen und offline aufbewahren**.
3. **Backup-Jobs** → Job anlegen → „Jetzt sichern“.
4. **Snapshots & Restore** → Snapshot öffnen → Ordner/Objekte wählen → Wiederherstellen.

> ⚠️ Den Master-Key (`docker compose exec blobfish blobfish key show`) und das Recovery-Kit jedes
> Repositories sicher und **getrennt vom Backup** aufbewahren. Ohne das Repository-Passwort aus dem
> Kit ist nach dem Verlust von `/data` keine Wiederherstellung möglich.

Ausführliche Anleitung (NFS-Export, minimale S3-Rechte, TLS/Reverse Proxy, Härtung):
[docs/deployment.md](docs/deployment.md).

## Funktionsweise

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

- Ein Bucket/Prefix wird kopia als Dateibaum präsentiert (verlustfreie Key-Kodierung, Metadaten-Sidecar
  pro Ordner mit Content-Type, User-Metadaten und Tags). kopia zerlegt Objekte per
  **Content-Defined Chunking** (BUZHASH), dedupliziert die Chunks über geschlüsselte Hashes – also
  auch trotz Verschlüsselung –, komprimiert mit **zstd** und legt alles in ~20 MB großen
  Pack-Dateien ab, was NFS-freundlich ist.
- Unveränderte Objekte erkennt blobfish an Größe, Zeitstempel und ETag und lädt sie **nicht erneut** herunter.
- Die Aufbewahrung folgt pro Job dem GFS-Schema; die Speicherfreigabe übernimmt kopias Full-Maintenance
  mit Sicherheitsabständen – gelöscht wird nur, was kein Snapshot mehr referenziert.
- Ein Restore liest über kopia (authentifizierte Entschlüsselung) und lädt mit **SHA-256-Prüfsumme pro
  Teil** hoch, die der S3-Server prüft; optional wird jedes Objekt zurückgelesen und verglichen.
- Nach jedem Backup legt blobfish eine Kopie seiner eigenen Konfiguration im Repository ab. Eine neue
  Instanz lässt sich so aus *Repository + Recovery-Kit + Master-Key* wieder aufbauen.

| Paket | Aufgabe |
|---|---|
| `internal/s3fs` | stellt Bucket/Prefix als Dateibaum für kopia bereit; verlustfreie Namenskodierung, Metadaten-Sidecar |
| `internal/engine` | Backup, Restore (S3 / tar.gz), Browse, Verifikation, Maintenance, Statistik |
| `internal/repo` | Kapselung der kopia-Library (Repository anlegen/verbinden/öffnen, Policies) |
| `internal/s3x` | S3-Client (aws-sdk-go-v2), Multipart-Upload mit SHA-256- bzw. MD5-Prüfsummen |
| `internal/mount` | privilegierter NFS-Mount-Helper mit Allow-List und Client |
| `internal/secrets`, `internal/auth` | Envelope-Verschlüsselung, Argon2id, TOTP, Sessions, Throttling |
| `internal/app`, `internal/web` | Runner/Scheduler und Web-Oberfläche |

## Datensicherheit

| Anforderung | Umsetzung |
|---|---|
| Kein unbemerkt unvollständiges Backup | Abgleich „gelistet vs. gespeichert“ nach jedem Lauf; Warnungen, Benachrichtigungen, Meldung bei ausgebliebenen Backups, `/healthz/backups` |
| Beschädigte Snapshots erkennen | geplante Verifikation (alle Snapshots + einstellbarer Anteil vollständig gelesen), Reed-Solomon-ECC, Alarm bei Fehlschlag oder überfälliger Prüfung |
| Restore nach Jahren | offenes kopia-Format, Recovery-Kit, Konfigurationssicherung im Repository, getesteter Restore mit dem Standard-`kopia`-CLI |
| Fehlerhafte S3-Verbindung beschädigt nichts | schreibt nie in Quellen; `If-Match`, Längen- und MD5-Prüfung; Schrumpf-Schutz gegen leere oder abgeschnittene Listen |
| Schlüssel gehen nicht verloren | Recovery-Kit-Pflicht, Master-Key-Bestätigung, automatische Konfigurationssicherung |
| Kein gleichzeitiges Löschen von Produktion *und* Backups | Quell-Zugangsdaten nur lesend, keine Löschfunktion in der GUI, Schutzfrist für junge Snapshots, Passwortpflicht für destruktive Aktionen; gegen Host-Kompromittierung: unveränderliche NAS-Snapshots ([Bedrohungsmodell](docs/security.de.md)) |

Jedes Release muss Unit-Tests, S3-Integrationstests, einen kompletten GUI-Durchlauf (inkl. NFS) und
einen automatisierten **Disaster-Recovery-Test** bestehen, der eine Instanz allein aus dem Repository
wiederherstellt.

## Sicherheit

- **Backup-Daten:** kopia-Format v3, AES-256-GCM mit eigenem Schlüssel pro Inhalt (HMAC-SHA256), BLAKE3-256, Reed-Solomon-ECC; zufälliges 256-Bit-Repository-Passwort.
- **Gespeicherte Secrets** (S3-Keys, Repo-Passwörter, TOTP, Zugangsdaten für Benachrichtigungen): XChaCha20-Poly1305, an Tabelle, Spalte und Zeile gebunden. Der Master-Key liegt in einem root-only Volume und wird per Pipe an die App übergeben – oder per Argon2id aus einer Passphrase abgeleitet (`BLOBFISH_KEY_MODE=passphrase`, Entsperren nach jedem Start).
- **Login & Web:** Argon2id, optional TOTP-2FA, serverseitige Sessions mit `__Host-`-Cookies (Secure, HttpOnly, SameSite=Strict), CSRF-Token plus Fetch-Metadata-Prüfung, exponentielles Throttling (ein Browser, der sich schon angemeldet hat, zählt getrennt, damit Fremde niemanden aussperren können), Audit-Log, erneute Passworteingabe für kritische Aktionen; HTTPS (TLS 1.2+, AEAD-Suiten), HSTS, strikte CSP ohne Inline-Script.
- **Least Privilege:** Die App läuft als UID 10001 ohne Capabilities; nur ein kleiner Mount-Helper ist root und akzeptiert ausschließlich validierte NFS-Mounts (`nosuid,nodev,noexec,hard` erzwungen); schreibgeschütztes Root-Dateisystem.
- **Lieferkette:** wenige Abhängigkeiten, per Digest gepinnte Basis-Images, govulncheck, golangci-lint mit gosec und Trivy in der CI, mit cosign signierte Multi-Arch-Images mit SBOM und Build-Provenance.

Details: [Sicherheitsmodell](docs/security.de.md). Sicherheitslücken bitte vertraulich über
[GitHub Security Advisories](https://github.com/Horizon-Labs-hlabs/blobfish/security/advisories/new) melden.

## Kompatibilität

- **Object Storage:** AWS S3 und S3-kompatible Dienste wie Hetzner Object Storage, Ceph RGW, Garage, SeaweedFS, Wasabi oder MinIO-kompatible Server. Die CI testet gegen SeaweedFS; *Path-Style* und ein *Kompatibilitätsmodus* (Content-MD5 statt SHA-256-Prüfsummen-Header) lassen sich pro Verbindung aktivieren.
- **Repository-Speicher:** NFSv4.0/4.1/4.2 (bindet blobfish selbst ein) oder jedes lokale Verzeichnis / Docker-Volume – z. B. eine bereits auf dem Host gemountete NFS- oder SMB-Freigabe.
- **Hosts:** Linux auf amd64 oder arm64 mit Docker; Hinweise für NAS- und Proxmox-LXC-Setups stehen in der [Deployment-Anleitung](docs/deployment.md).

## Abgrenzung

| | S3-Versionierung / Replikation | `rclone sync` | restic / kopia CLI | **blobfish** |
|---|---|---|---|---|
| Kopie außerhalb des Storage-Accounts | nur Replikation | ✅ | ✅ | ✅ |
| Zeitpunkt-Snapshots & Aufbewahrung | Versionierung | ❌ | ✅ | ✅ GFS |
| Deduplizierung + Kompression | ❌ | ❌ | ✅ | ✅ |
| Liest S3 direkt *als Quelle* | – | ✅ | über Mounts/Skripte | ✅ inkrementell per ETag |
| Restore auf Ordner-Ebene in anderen Bucket | manuell | manuell | manuell | ✅ Web-GUI, Probelauf, Prüfung |
| Web-GUI, Zeitpläne, Benachrichtigungen | Konsole | ❌ | ❌ / KopiaUI für lokale Dateien | ✅ |

blobfish will diese Werkzeuge nicht ersetzen – es baut auf kopia auf und konzentriert sich auf eine
Aufgabe: **S3 → unabhängiges, verschlüsseltes Backup → stressfreier Restore.**

## Konfiguration (Umgebungsvariablen)

| Variable | Standard | Bedeutung |
|---|---|---|
| `BLOBFISH_KEY_MODE` | `file` | `file` (Key-Volume / Docker Secret) oder `passphrase` |
| `BLOBFISH_KEY_FILE` | `/keys/master.key` | Pfad des Master-Keys (Fallback: `/run/secrets/blobfish_master_key`) |
| `BLOBFISH_LISTEN` | `:8443` | Listen-Adresse |
| `BLOBFISH_TLS_CERT` / `_KEY` | – | eigenes Zertifikat (sonst selbstsigniert) |
| `BLOBFISH_TLS_SANS` | – | zusätzliche Namen/IPs für das selbstsignierte Zertifikat |
| `BLOBFISH_TLS_DISABLE` + `BLOBFISH_BEHIND_PROXY` | `false` | nur hinter TLS-terminierendem Reverse Proxy |
| `BLOBFISH_PROTECT_DAYS` | `14` | Snapshots jünger als N Tage werden nie gelöscht (nur auf dem Host änderbar) |
| `BLOBFISH_PUBLIC_URL` | – | Basis-URL für Links in Benachrichtigungen |
| `BLOBFISH_LOCAL_REPO_ROOT` | `/repos` | erlaubter Bereich für lokale Repositories |
| `BLOBFISH_MAX_CONCURRENT_RUNS` | `2` | parallele Läufe |
| `BLOBFISH_CACHE_MB` | `2048` | kopia-Cache pro Repository |
| `BLOBFISH_SESSION_IDLE` / `_MAX` | `30m` / `12h` | Session-Timeouts |
| `TZ` | UTC | Zeitzone für Zeitpläne |

**NFS-Voraussetzungen:** NFSv4.x-Export, beschreibbar für UID/GID 10001 (z. B.
`rw,all_squash,anonuid=10001,anongid=10001`). Der Container braucht `cap_add: SYS_ADMIN` und auf Hosts
mit AppArmor `apparmor:unconfined`, siehe [`deploy/docker-compose.yml`](deploy/docker-compose.yml).

**Notfall-Login:** `docker exec -it blobfish blobfish reset-password admin` (deaktiviert TOTP und beendet alle Sessions).

## Dokumentation

| Dokument | Inhalt |
|---|---|
| [docs/deployment.md](docs/deployment.md) | Voraussetzungen, NFS-Export, minimale S3-Rechte, Installation, TLS/Reverse Proxy, Härtung |
| [docs/operations.md](docs/operations.md) | Zeitpläne, Speicherfreigabe, Benachrichtigungen, Updates, Monitoring, Fehlersuche, Umzug |
| [docs/disaster-recovery.md](docs/disaster-recovery.md) | Wiederherstellung nach Verlust von Container, `/data` oder Master-Key; Restore ohne blobfish |
| [docs/security.de.md](docs/security.de.md) | Sicherheitsmodell, Bedrohungsmodell, Kryptografie, Abhängigkeiten |
| [SECURITY.md](SECURITY.md) | Meldeweg für Schwachstellen, unterstützte Versionen (englisch) |
| [CHANGELOG.md](CHANGELOG.md) | Versionshistorie |

## FAQ

<details>
<summary><b>Kann ich auch ohne blobfish wiederherstellen?</b></summary>

Ja. Das Repository ist ein Standard-kopia-Repository. Mit dem Passwort aus dem Recovery-Kit lässt
sich das normale `kopia`-CLI verbinden und wiederherstellen; jeder Ordner enthält eine
`.blobfish-meta`-Datei mit den originalen S3-Keys und Metadaten. Siehe
[docs/disaster-recovery.md](docs/disaster-recovery.md).
</details>

<details>
<summary><b>Verändert oder löscht blobfish etwas in meinen Quell-Buckets?</b></summary>

Nein. Ein Backup listet und liest nur, lesende Zugangsdaten reichen also (und sind empfohlen). Ein
Restore schreibt nur in Buckets, die ausdrücklich als Restore-Ziel freigegeben sind, und überschreibt
standardmäßig nichts.
</details>

<details>
<summary><b>Wie viel Speicher brauche ich?</b></summary>

Etwa die Datenmenge nach Deduplizierung und Kompression plus die Änderungen innerhalb der
Aufbewahrungsdauer. Das Dashboard zeigt den belegten Platz und den Ersparnisfaktor pro Repository.
Bereits komprimierte Formate (Bilder, Videos, Archive) werden nicht kleiner.
</details>

<details>
<summary><b>Kann ich die Backups statt auf NFS in S3 ablegen?</b></summary>

Noch nicht. Repositories liegen auf NFSv4 oder einem lokalen Verzeichnis – so bleiben die Backups
unabhängig vom Object Storage, den sie schützen.
</details>

<details>
<summary><b>Funktioniert das mit MinIO, Ceph, Hetzner, Wasabi …?</b></summary>

blobfish nutzt nur die Standard-S3-API (ListObjectsV2, GetObject, PutObject, Multipart-Upload).
*Path-Style* für Endpunkte ohne Virtual-Host-Buckets aktivieren, den *Kompatibilitätsmodus*, falls
ein Anbieter SHA-256-Prüfsummen-Header ablehnt.
</details>

<details>
<summary><b>Was passiert, wenn sich Objekte während des Backups ändern?</b></summary>

S3 kennt kein zeitpunktgenaues Listing; ein Snapshot zeigt die Objekte so, wie sie während des Laufs
gelesen wurden, der Listing-Zeitpunkt wird am Snapshot vermerkt. Objekte, die sich während des
Lesens ändern, werden erkannt (`If-Match`) und gemeldet, statt halb geschrieben gespeichert zu werden.
</details>

## Entwicklung & Mitwirken

Lokal wird nur Docker gebraucht – Go läuft im Container:

```bash
make test          # vet + Unit-Tests (inkl. Fuzz-Seeds)
make integration   # S3-Integrationstests gegen SeaweedFS (normal + Kompatibilitätsmodus)
make gui           # baut das Image und führt den kompletten GUI-Durchlauf inkl. NFS aus
make dr            # Disaster-Recovery-Test allein aus dem Repository
```

Nach `make gui` läuft eine befüllte Testinstanz. Zum Ansehen im Browser ohne vertrauenswürdiges
Zertifikat lässt sie sich auf `http://localhost:8090` umschalten (Zugangsdaten in
`test/e2e/data/gui-test-credentials.txt`):

```bash
cd test/e2e && docker compose -f docker-compose.app.yml -f docker-compose.gui.yml up -d blobfish
```

Aufräumen: `docker compose -f docker-compose.app.yml -f docker-compose.nfs.yml down -v`.
Projektstruktur und Regeln für Pull Requests: [CONTRIBUTING.md](CONTRIBUTING.md),
[CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md).

### Releases

Ein gepushter SemVer-Tag (`git tag -a v0.2.0 -m "blobfish v0.2.0" && git push origin v0.2.0`) startet
die komplette CI, baut `linux/amd64` + `linux/arm64`, prüft mit Trivy, veröffentlicht
`ghcr.io/horizon-labs-hlabs/blobfish` (`X.Y.Z`, `X.Y`, `latest`), signiert mit cosign, hängt eine
Build-Provenance an und erstellt das GitHub Release mit gepinnter `docker-compose.yml`,
Deploy-Bundle, SBOM und `SHA256SUMS`. Tags wie `v0.2.0-rc.1` erscheinen als Pre-Release ohne `latest`.
Vor 1.0 können Minor-Versionen Breaking Changes enthalten (stehen im [Changelog](CHANGELOG.md)).

## Lizenz

blobfish ist Open Source unter der [Apache License 2.0](LICENSE). Drittkomponenten sind in [NOTICE](NOTICE) aufgeführt.

---

<p align="center">
  Ein Produkt von <a href="https://hlabs.biz"><b>Horizon Labs</b></a> ·
  <a href="https://hlabs.biz/blobfish.html">blobfish-Website</a> ·
  <a href="https://hlabs.biz/blobfish.html#kontakt">Kontakt</a>
</p>
