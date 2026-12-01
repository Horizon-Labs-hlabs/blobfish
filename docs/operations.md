# Betrieb

## Täglicher Überblick

- **Übersicht** (Startseite): Warnungen (fehlgeschlagene Backups, unbestätigte Recovery-Kits, fehlender Mount-Helper), Speicherbelegung je Repository, letzter und nächster Lauf je Job.
- **Verlauf**: alle Backups, Restores, Verifikationen und Maintenance-Läufe mit Protokoll. Status *mit Warnungen* heißt: Einzelne Objekte konnten nicht gelesen werden, z. B. weil sie während des Backups gelöscht wurden. Welche, steht im Protokoll.
- **Einstellungen → Audit-Log**: Logins, Konfigurationsänderungen, Restores, Downloads.

blobfish verschickt keine E-Mail- oder Chat-Benachrichtigungen. Für Alarme den Container-Status überwachen (siehe *Monitoring*) und den Verlauf regelmäßig ansehen.

## Zeitpläne und Speicherfreigabe

| Vorgang | Standard | Wirkung |
|---|---|---|
| Backup | je Job (Cron) | neuer Snapshot; danach werden überzählige Snapshots nach den Aufbewahrungsregeln entfernt |
| Maintenance | täglich 02:30 | kopia entscheidet, ob quick oder full fällig ist. **Full** gibt Speicher abgelaufener Snapshots frei, mit Sicherheitsabstand von mehreren Stunden |
| Verifikation | sonntags 03:00, 5 % | prüft alle Snapshots auf Vollständigkeit und liest 5 % der Daten vollständig |

Nach dem Löschen vieler Snapshots wird der Platz also erst nach ein bis zwei Maintenance-Zyklen frei. Das ist gewollt, damit keine Daten gelöscht werden, die ein gerade laufendes Backup noch referenziert.

Geänderte Aufbewahrungsregeln greifen beim nächsten Backup, oder sofort über **Backup-Jobs → Job → „Aufbewahrung jetzt anwenden“** (mit Vorschau).

## Was du sichern musst (blobfish selbst)

| Was | Warum | Wie |
|---|---|---|
| **Recovery-Kit** je Repository | einziges Mittel, ein Repository ohne `/data` wieder zu öffnen | beim Anlegen herunterladen; ausdrucken bzw. in den Passwort-Manager |
| **Master-Key** (`deploy/secrets/master.key`) bzw. die Passphrase | entschlüsselt die gespeicherten S3-Zugangsdaten | Passwort-Manager |
| Volume `blobfish-data` (`/data`) | Konfiguration, Jobs, Verlauf, Audit-Log (optional; ohne geht es per Recovery-Kit + Neukonfiguration) | siehe unten |

```bash
docker compose -f deploy/docker-compose.yml stop blobfish
docker run --rm -v deploy_blobfish-data:/data:ro -v "$PWD":/out alpine tar czf /out/blobfish-data-$(date +%F).tgz -C /data .
docker compose -f deploy/docker-compose.yml start blobfish
```
Die Datenbank enthält keine Secrets im Klartext, aber ohne den Master-Key sind diese Werte unbrauchbar. Archiv und Master-Key getrennt aufbewahren.

## Updates

```bash
git pull
docker build -t blobfish:latest --build-arg VERSION=$(git describe --tags --always) .
docker compose -f deploy/docker-compose.yml up -d
```
- Datenbank-Migrationen laufen beim Start automatisch. Eine ältere Version startet nicht mit einer neueren Datenbank, sie meldet stattdessen einen Fehler im Log.
- Laufende Läufe werden beim Stoppen abgebrochen und als *fehlgeschlagen (Neustart)* markiert. Updates daher außerhalb der Backup-Fenster einspielen.
- Nach einem Update: einen Job manuell sichern und eine Verifikation starten. Nach Updates der kopia-Version zusätzlich einen Probe-Restore durchführen.
- Das Image regelmäßig neu bauen, auch ohne Code-Änderung: `apk upgrade` holt dabei Sicherheits-Updates des Basis-Systems.

## Monitoring

- **Healthcheck**: Der Container meldet `healthy`/`unhealthy` (`docker ps`, bzw. der Docker-Healthcheck in deinem Monitoring). Endpoint: `GET /healthz`.
- **Logs**: JSON auf stdout (`docker compose logs -f blobfish`), geeignet für Loki, ELK und Ähnliches. Fehlgeschlagene Läufe erscheinen mit `"level":"ERROR"` und der Run-ID.
- **Log-Level**: `BLOBFISH_LOG_LEVEL=debug` zeigt zusätzlich jeden S3-Download (nur zur Fehlersuche).

## Fehlersuche

| Symptom | Ursache / Lösung |
|---|---|
| „NFS-Mount-Helper nicht verfügbar“ | Container nicht als root gestartet oder `cap_add: SYS_ADMIN` fehlt |
| `mount fehlgeschlagen: … permission denied` beim Mount | AppArmor blockiert mount(2): `security_opt: apparmor:unconfined`; SELinux: `label=disable` |
| `mount fehlgeschlagen: … access denied by server` | Export nicht für die Host-IP freigegeben oder kein NFSv4 aktiviert |
| Repository anlegen: `permission denied` | Export nicht für UID/GID 10001 beschreibbar (`all_squash,anonuid=10001,anongid=10001`) |
| GUI zeigt „gesperrt“ | Key-Datei-Modus: Datei fehlt, falsche Rechte (muss root gehören, 0400) oder falscher Key, Details im Log. Passphrase-Modus: in der GUI entsperren |
| „CSRF-Token ungültig“ / 403 hinter Proxy | Proxy ändert den `Host`-Header oder setzt einen fremden `Origin`; Seite neu laden |
| S3: `SignatureDoesNotMatch`, `InvalidDigest`, `XAmzContentSHA256Mismatch` | in der Verbindung *Kompatibilitätsmodus* bzw. *Path-Style* aktivieren; Uhrzeit prüfen |
| Backup „mit Warnungen“, Objekte fehlen | Objekte wurden während des Backups geändert oder gelöscht; beim nächsten Lauf werden sie wieder gesichert |
| Restore teilweise fehlgeschlagen | im Lauf „Fehlgeschlagene Objekte erneut wiederherstellen“; Rechte des Ziel-Buckets prüfen |
| Login-Passwort vergessen | `docker exec -it blobfish blobfish reset-password <user>` (deaktiviert auch TOTP) |
| Speicher wird nach Löschen nicht frei | Full-Maintenance braucht Sicherheitsabstand; nach 1–2 Tagen erneut prüfen oder Maintenance „full“ manuell starten |

## Umzug auf einen anderen Host

1. Alten Container stoppen. Wurde der Export als NFS gemountet, wird er dabei ausgehängt.
2. Volume `/data` (siehe oben) und Master-Key auf den neuen Host kopieren, NFS-Export für die neue IP freigeben.
3. Neuen Container starten. Repositories, Jobs und Verlauf sind wieder da.

Ohne `/data` geht es über *Repository einbinden → Bestehendes verbinden* mit dem Recovery-Kit (siehe [disaster-recovery.md](disaster-recovery.md)).
