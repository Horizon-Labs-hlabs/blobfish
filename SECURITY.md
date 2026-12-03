# Security Policy

## Reporting a vulnerability

Please **do not open public issues** for security problems. Report them privately via
[GitHub → Security → Report a vulnerability](https://github.com/Horizon-Labs-hlabs/blobfish/security/advisories/new)
or by e-mail to [hello@hlabs.biz](mailto:hello@hlabs.biz) (subject: "blobfish security").
We acknowledge reports within 3 working days and coordinate a fix and disclosure with you.

## Supported versions

| Version | Supported |
|---|---|
| latest 0.x release | ✅ security fixes |
| older 0.x releases | ❌ please update |

The security model below is written in German; an English summary is part of the [README](README.md#security).

---

# Sicherheitsmodell von blobfish

## Schutzziele

1. **Vertraulichkeit der Backup-Daten**: auch gegenüber dem Betreiber des NFS-Speichers.
2. **Integrität und Wiederherstellbarkeit**: Manipulation, Bit-Rot und unvollständige Backups werden erkannt.
3. **Schutz der Zugangsdaten** (S3-Keys, Repository-Passwörter) in der Konfigurationsdatenbank.
4. **Zugriffsschutz der Web-GUI**.

## Kryptografie

| Zweck | Verfahren |
|---|---|
| Backup-Inhalte | AES-256-GCM, Schlüssel je Inhalt per HMAC-SHA256 abgeleitet (kopia `AES256-GCM-HMAC-SHA256`) |
| Inhalts-IDs / Dedup | BLAKE3-256, mit Repository-Geheimnis geschlüsselt (verhindert Rückschlüsse auf bekannte Dateien) |
| Fehlerkorrektur | Reed-Solomon mit CRC32, 2 % Overhead |
| Repository-Passwort | 256 Bit Zufall, kopia-KDF scrypt (65536, 8, 1) |
| Secrets in SQLite | XChaCha20-Poly1305, 192-Bit-Zufallsnonce, AAD = `tabelle\|spalte\|zeilen-id` |
| Master-Key (Passphrase-Modus) | Argon2id (64 MiB, t=3, p=4), Key-Check-Value erkennt falsche Passphrasen |
| Login-Passwörter | Argon2id (64 MiB, t=3, p=4), PHC-Format, konstante Laufzeit auch bei unbekannten Benutzern |
| Session-Token | 256 Bit Zufall; in der DB nur als SHA-256 gespeichert |
| TLS | TLS 1.2+ (nur ECDHE + AEAD), bevorzugt TLS 1.3; selbstsigniert ECDSA P-256 oder eigenes Zertifikat |

## Master-Key

- **Key-Datei-Modus** (Standard): Der Key liegt im Volume `blobfish-key` (`/keys`, Verzeichnis 0700, Datei 0400, root), erzeugt mit `blobfish key init` bzw. übernommen mit `key import`. Ein Docker Secret ist als Alternative möglich. Der root-Supervisor liest den Key und übergibt ihn per Pipe an den unprivilegierten App-Prozess. Die App (UID 10001) kann `/keys` nicht einmal öffnen. Ein vorhandener Key wird nie überschrieben.
- **Passphrase-Modus**: Der Key existiert nur im RAM. Nach jedem Neustart ist blobfish gesperrt, bis ein angemeldeter Benutzer die Passphrase eingibt; geplante Läufe pausieren so lange.
- Den Master-Key bzw. die Passphrase getrennt sichern. Geht er verloren, sind nur die *gespeicherten Zugangsdaten* unbrauchbar. Die Backups selbst bleiben mit dem **Recovery-Kit** wiederherstellbar.

## Web-Oberfläche

- Ersteinrichtung nur mit dem Setup-Token aus dem Container-Log, damit niemand anders die Instanz übernehmen kann.
- Cookies: `__Host-`-Präfix, `Secure`, `HttpOnly`, `SameSite=Strict`. Nach Login und 2FA wird eine neue Session-ID vergeben; die Sessions laufen nach Inaktivität bzw. einer Maximaldauer ab.
- CSRF-Token für alle zustandsändernden Requests, zusätzlich Prüfung von `Sec-Fetch-Site` und `Origin`.
- Throttling mit exponentiellem Backoff für Login, TOTP, Entsperren und erneute Passworteingaben.
- Erneute Passworteingabe ist nötig für: Recovery-Kit-Download, Entfernen eines Repositories, Deaktivieren von TOTP.
- CSP `default-src 'none'; script-src 'self'; style-src 'self'`, kein Inline-Script und keine Drittanbieter-Skripte. Alle Ausgaben werden kontextsensitiv escaped (`html/template`). S3-Keys gelten als feindliche Eingabe.
- Gesicherte Dateien werden nur als `application/octet-stream`-Download ausgeliefert und nie im Origin der App gerendert.
- Das Audit-Log protokolliert alle sicherheitsrelevanten Aktionen. Secrets landen nie in Logs oder HTML.

## Prozess- und Container-Härtung

- Die App läuft als UID 10001 ohne Capabilities. Root führt nur den Mount-Helper aus, der über einen Unix-Socket (0600, Peer-UID-Prüfung) genau drei Operationen kennt: mount, unmount, status.
- Für Mounts gilt eine Allow-List für Server, Export, Version und Optionen. `nosuid,nodev,noexec,hard` werden erzwungen, Ziel ist immer `/mnt/blobfish/<id>`. Aufgerufen wird ohne Shell.
- `mount.nfs` liegt ohne setuid-Bit im Image. Python, rpcbind und NFS-Server-Daemons sind nicht enthalten.
- Compose-Vorgaben: `read_only`, `cap_drop: ALL` plus minimale Capabilities, `no-new-privileges`.
- Lokale Repositories sind auf `BLOBFISH_LOCAL_REPO_ROOT` beschränkt.

## Integrität der Backups

- Jeder gelesene Inhalt wird authentifiziert entschlüsselt (GCM-Tag + Hash).
- S3-Quelle: GET mit `If-Match` (ETag); bei einfachen ETags wird das MD5 gegengeprüft, außerdem die Länge.
- S3-Ziel: SHA-256-Prüfsumme pro Request/Part (serverseitig geprüft) bzw. Content-MD5 im Kompatibilitätsmodus, optional Rücklesen und Vergleich.
- Verifikations-Jobs prüfen alle Snapshots und lesen einen einstellbaren Anteil vollständig. Manipulierte Pack-Dateien werden erkannt (siehe Integrationstest).
- Objekte, deren Namen kopia sonst als Steuerdateien interpretieren würde (`.kopiaignore`, `CACHEDIR.TAG`), werden als normale Daten behandelt.
- **Vollständigkeit:** Nach jedem Backup vergleicht blobfish die Zahl der gelisteten mit der Zahl der gespeicherten Objekte. Abweichungen machen den Lauf zu „mit Warnungen“, werden im Protokoll aufgeführt und gemeldet.
- **Fehlerhafte Quellen:** blobfish schreibt nie in Quell-Buckets. Ändert sich ein Objekt während des Downloads, wird es abgelehnt (412/Längenprüfung) und als fehlend gezählt, nie halb gesichert. Eine leere oder stark geschrumpfte Quelle (falscher Prefix, entzogene Rechte) löst den **Schrumpf-Schutz** aus: Der Snapshot wird gespeichert, die Aufbewahrung aber ausgesetzt, bis ein Benutzer die neue Größe mit Passwort bestätigt. So verdrängen leere Snapshots keine guten.

## Bedrohungsmodell: Löschen von Produktivdaten *und* Backups

| Angreifer hat … | Was blobfish verhindert | Was zusätzlich nötig ist |
|---|---|---|
| die S3-Zugangsdaten der **Quelle** (z. B. aus blobfish ausgelesen) | blobfish braucht nur Leserechte (siehe [docs/deployment.md](docs/deployment.md)); mit diesen Zugangsdaten lässt sich nichts löschen | Leserechte-Policy tatsächlich verwenden; Versionierung/Object Lock im Produktiv-Bucket |
| Produktiv-Zugangsdaten und löscht alle Objekte | Die Backups bleiben unberührt. Der Schrumpf-Schutz verhindert, dass leere Snapshots die guten verdrängen, und meldet den Vorfall | – |
| eine **GUI-Sitzung** von blobfish | Es gibt keine Funktion zum Löschen von Snapshots oder Repository-Daten. Aufbewahrung „jetzt anwenden“, überschreibende Restores, Bestätigen einer Verkleinerung und das Ändern der Benachrichtigungen verlangen das Passwort (bei aktivem TOTP reicht eine gestohlene Session allein nicht). Snapshots jünger als `BLOBFISH_PROTECT_DAYS` (Standard 14) entfernt die Aufbewahrung nie; die Frist ist nur auf dem Host änderbar | TOTP aktivieren; Benachrichtigungen einrichten (jede Änderung steht im Audit-Log) |
| **root auf dem blobfish-Host** | nichts: Das NFS-Repository ist beschreibbar eingehängt | **Unveränderliche Snapshots auf dem Speicher** (ZFS/TrueNAS-Snapshots, Synology „Immutable Snapshots“, NetApp SnapLock …), deren Löschung der blobfish-Host nicht steuern kann; idealerweise zusätzlich eine Offline- oder Zweitkopie |

Kurz: blobfish schützt vor Fehlbedienung, kompromittierten S3-Zugangsdaten und übernommenen GUI-Sitzungen. Gegen einen kompromittierten Backup-Host helfen nur Schutzmechanismen **im Speichersystem selbst**. Die gehören zu jedem produktiven Deployment dazu.

## Nicht verlierbare Schlüssel

| Was | Wo gesichert | Wiederherstellung |
|---|---|---|
| Repository-Passwort | Recovery-Kit (Pflicht beim Anlegen, Warnung bis zur Bestätigung) | Repository verbinden, kopia-CLI |
| Master-Key / Passphrase | vom Betreiber (Warnung im Dashboard bis zur Bestätigung) | entschlüsselt die Zugangsdaten in der DB und in Konfigurationssicherungen |
| Konfiguration inkl. versiegelter S3-Zugangsdaten | automatisch nach jedem Backup in jedem Repository (Quelle `blobfish-config`) | [docs/disaster-recovery.md](docs/disaster-recovery.md), im CI getestet (`test/e2e/dr.sh`) |

## Abhängigkeiten & Updates

- Go 1.27, kopia v0.23.1 (Library, hinter `internal/repo` gekapselt), aws-sdk-go-v2, modernc.org/sqlite (pure Go), golang.org/x/crypto. Kein eigener Cron-, TOTP- oder JS-Framework-Code von Dritten.
- Prüfung zum Stand 01.12.2026: `govulncheck`: keine Befunde; Trivy-Image-Scan: 0 Schwachstellen.
- **Bekannter Hinweis:** CVE-2026-124029 (Path Traversal in kopias *lokalem* Restore, „bis 0.23.1“) betrifft blobfish nicht. blobfish nutzt diese Funktion nicht, schreibt nur nach S3 bzw. in einen tar-Stream und validiert alle Entry-Namen. kopia wird aktualisiert, sobald ein Fix erscheint.
- Update-Prozess: Dependabot-PRs → CI (Unit-, Integrations- und GUI-Tests, govulncheck, Trivy) → bei kopia-Updates zusätzlich die Restore-Suite (`test/e2e/run.sh`, `COMPAT=1`) und der kopia-CLI-Fallback-Test.

## Schwachstellen melden

Siehe oben (*Reporting a vulnerability*): vertraulich über GitHub Security Advisories oder per E-Mail an hello@hlabs.biz, nie als öffentliches Issue.
