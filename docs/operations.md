# Betrieb

## Täglicher Überblick

- **Übersicht** (Startseite): Warnungen (fehlgeschlagene Backups, unbestätigte Recovery-Kits, fehlender Mount-Helper), Speicherbelegung je Repository, letzter und nächster Lauf je Job.
- **Verlauf**: alle Backups, Restores, Verifikationen und Maintenance-Läufe mit Protokoll. Status *mit Warnungen* heißt: Einzelne Objekte konnten nicht gelesen werden, z. B. weil sie während des Backups gelöscht wurden. Welche, steht im Protokoll.
- **Einstellungen → Audit-Log**: Logins, Konfigurationsänderungen, Restores, Downloads.

### Benachrichtigungen

*Einstellungen → Benachrichtigungen*: Webhook (Slack, Mattermost, Discord, Rocket.Chat oder eigener Endpoint) und/oder E-Mail (SMTP mit STARTTLS bzw. TLS). Gemeldet werden:

| Ereignis | Wann |
|---|---|
| Lauf fehlgeschlagen | immer (Backup, Restore, Verifikation, Maintenance) |
| Lauf mit Warnungen | unvollständiger Snapshot, Schrumpf-Schutz ausgelöst (standardmäßig an) |
| Backup überfällig | ein geplantes Backup ist ausgeblieben (Container aus, gesperrt, hängt …); Kulanz: halbes Intervall, mindestens 1 h |
| Verifikation überfällig | zwei Verifikations-Intervalle ohne erfolgreiche Prüfung |
| Erfolg | optional |

Mit „Testnachricht senden“ prüfst du die Einstellungen. Für Links in den Meldungen `BLOBFISH_PUBLIC_URL=https://backup.example.lan:8443` setzen. Im Passphrase-Modus kann blobfish vor dem Entsperren keine Meldungen senden, weil auch die Benachrichtigungs-Zugangsdaten versiegelt sind. Dafür ist `/healthz/backups` da (siehe *Monitoring*).

### Schrumpf-Schutz

Enthält ein Backup keine oder deutlich weniger Objekte als der letzte vertrauenswürdige Snapshot (Schwelle je Job, Standard 50 %), speichert blobfish den Snapshot, **setzt aber die Aufbewahrung aus** und meldet das. Ursachen sind meist ein falscher Prefix, entzogene Rechte oder tatsächlich gelöschte Daten. Prüfe die Quelle; ist die neue Größe korrekt, bestätige sie auf der Job-Seite mit deinem Passwort. Bis dahin werden keine alten Snapshots gelöscht.

### Löschschutz

Snapshots, die jünger als `BLOBFISH_PROTECT_DAYS` Tage sind (Standard 14), entfernt blobfish nie, egal wie die Aufbewahrungsregeln eingestellt sind. Die Frist lässt sich nur auf dem Host ändern und gibt dir nach einem Vorfall Zeit, zu reagieren.

## Zeitpläne und Speicherfreigabe

| Vorgang | Standard | Wirkung |
|---|---|---|
| Backup | je Job (Cron) | neuer Snapshot; danach werden überzählige Snapshots nach den Aufbewahrungsregeln entfernt |
| Maintenance | täglich 02:30 | kopia entscheidet, ob quick oder full fällig ist. **Full** gibt Speicher abgelaufener Snapshots frei, mit Sicherheitsabstand von mehreren Stunden |
| Verifikation | sonntags 03:00, 5 % | prüft alle Snapshots auf Vollständigkeit und liest 5 % der Daten vollständig |

Nach dem Löschen vieler Snapshots wird der Platz also erst nach ein bis zwei Maintenance-Zyklen frei. Das ist gewollt, damit keine Daten gelöscht werden, die ein gerade laufendes Backup noch referenziert.

Geänderte Aufbewahrungsregeln greifen beim nächsten Backup, oder sofort über **Backup-Jobs → Job → „Aufbewahrung jetzt anwenden“** (mit Vorschau).

### Abgebrochene Backups und Bereinigung

Alle Jobs eines Repositories teilen sich dessen Datenblöcke (Deduplizierung); getrennt sind sie über ihre Snapshots, nicht über Unterordner. Wer Daten physisch trennen will, legt ein zweites Repository mit eigenem Unterverzeichnis an.

- **Abgebrochener Lauf:** Es wird kein Snapshot gespeichert. Bereits übertragene Pack-Dateien sind von keinem Snapshot und keinem Index referenziert, also weder sichtbar noch wiederherstellbar. Die Full-Maintenance löscht sie mit kopias Sicherheitsabstand (frühestens nach 24 Stunden).
- **Checkpoints:** Läufe über 45 Minuten schreiben Zwischenstände, in der Snapshot-Liste als „unvollständig“ markiert. Sobald ein neuerer vollständiger Snapshot desselben Jobs existiert, entfernt blobfish sie beim nächsten Backup (unabhängig von der Schutzfrist).
- **Kontrolle:** Die Repository-Seite zeigt die letzte Full-Maintenance, nicht referenzierte Daten und zur Freigabe vorgemerkte Daten abgelaufener Snapshots. Eine erfolgreiche **Verifikation** bestätigt, dass alle Snapshots vollständig und lesbar sind.
- Aufbewahrungsregeln wendet ausschließlich blobfish an (mit Schutzfrist und Schrumpf-Schutz); die im Repository hinterlegte kopia-Policy behält alles, damit kopia selbst – etwa beim Schreiben von Checkpoints – nichts löscht.

## Was du sichern musst (blobfish selbst)

| Was | Warum | Wie |
|---|---|---|
| **Recovery-Kit** je Repository | einziges Mittel, ein Repository ohne `/data` wieder zu öffnen | beim Anlegen herunterladen; ausdrucken bzw. in den Passwort-Manager |
| **Master-Key** (Volume `blobfish-key`) bzw. die Passphrase | entschlüsselt die gespeicherten S3-Zugangsdaten | Passwort-Manager; anzeigen mit `docker compose exec blobfish blobfish key show` |
| Volume `blobfish-data` (`/data`) | Verlauf und Audit-Log; die Konfiguration selbst sichert blobfish automatisch in jedes Repository | optional, siehe unten |

```bash
docker compose -f deploy/docker-compose.yml stop blobfish
docker run --rm -v blobfish_blobfish-data:/data:ro -v "$PWD":/out alpine tar czf /out/blobfish-data-$(date +%F).tgz -C /data .
docker compose -f deploy/docker-compose.yml start blobfish
```
Die Datenbank enthält keine Secrets im Klartext, aber ohne den Master-Key sind diese Werte unbrauchbar. Archiv und Master-Key getrennt aufbewahren.

## Updates

Mit Releases (empfohlen): Release Notes lesen, dann im Installationsverzeichnis die Version umstellen und neu starten. Daten und Key bleiben in den Volumes erhalten.
```bash
cd /opt/blobfish
tar xzf blobfish-v0.2.0-deploy.tar.gz --strip-components=1   # oder in docker-compose.yml die Image-Version anpassen
docker compose pull && docker compose up -d
```
Zurück auf die vorige Version geht nur ohne Datenbank-Migration dazwischen (siehe Release Notes).

Selbst gebaut: `git pull && docker compose -f deploy/docker-compose.yml build && docker compose -f deploy/docker-compose.yml up -d`.
- Datenbank-Migrationen laufen beim Start automatisch. Eine ältere Version startet nicht mit einer neueren Datenbank, sie meldet stattdessen einen Fehler im Log.
- Laufende Läufe werden beim Stoppen abgebrochen und als *fehlgeschlagen (Neustart)* markiert. Updates daher außerhalb der Backup-Fenster einspielen.
- Nach einem Update: einen Job manuell sichern und eine Verifikation starten. Nach Updates der kopia-Version zusätzlich einen Probe-Restore durchführen.
- Sicherheits-Updates des Basis-Systems kommen mit neuen Releases (beim Bau läuft `apk upgrade`). Der Workflow `image-scan` prüft täglich das veröffentlichte Image auf neue Schwachstellen; schlägt er an, ein Patch-Release erstellen (siehe [README.de.md](../README.de.md#releases)).

## Monitoring

- **Healthcheck**: Der Container meldet `healthy`/`unhealthy` (`docker ps`, bzw. der Docker-Healthcheck in deinem Monitoring). Endpoint: `GET /healthz` (Prozess lebt).
- **Backup-Status**: `GET /healthz/backups` liefert `200 errors=0 warnings=0`, wenn alles in Ordnung ist, sonst `503`. Fehlgeschlagen sind dann z. B. ein letztes Backup oder eine Verifikation, ein Backup ist überfällig, oder blobfish ist gesperrt. Die Antwort enthält nur Zahlen, keine Details. Ideal für Uptime Kuma, Zabbix oder Prometheus Blackbox; funktioniert auch, wenn blobfish gesperrt ist und selbst keine Meldungen senden kann.
- **Logs**: JSON auf stdout (`docker compose logs -f blobfish`), geeignet für Loki, ELK und Ähnliches. Fehlgeschlagene Läufe erscheinen mit `"level":"ERROR"` und der Run-ID.
- **Log-Level**: `BLOBFISH_LOG_LEVEL=debug` zeigt zusätzlich jeden S3-Download (nur zur Fehlersuche).

## Fehlersuche

| Symptom | Ursache / Lösung |
|---|---|
| „NFS-Mount-Helper nicht verfügbar“ | Container nicht als root gestartet oder `cap_add: SYS_ADMIN` fehlt |
| `mount fehlgeschlagen: … permission denied` beim Mount | AppArmor blockiert mount(2): `security_opt: apparmor:unconfined`; SELinux: `label=disable` |
| `mount fehlgeschlagen: … failed to prepare mount: No such device` (kommt sofort) | Der **Kernel des Docker-Hosts** hat keinen NFS-Client geladen; der Container nutzt den Host-Kernel. Auf dem Host: `sudo modprobe -a nfs nfsv4` und dauerhaft `printf 'nfs\nnfsv4\n' \| sudo tee /etc/modules-load.d/nfs.conf`. **Docker in Proxmox-LXC:** Module auf dem Proxmox-Host laden, LXC privilegiert betreiben und unter *Optionen → Features* „NFS“ aktivieren, oder die Alternative unten verwenden. Status: *Einstellungen → System → NFS4 im Kernel* |
| `mount fehlgeschlagen: … access denied by server` | Export nicht für die Host-IP freigegeben oder kein NFSv4 aktiviert |
| Repository anlegen: `permission denied` | Export nicht für UID/GID 10001 beschreibbar (`all_squash,anonuid=10001,anongid=10001`) |
| GUI zeigt „gesperrt“ – Ursache steht auf der Seite und im Log | **`… does not exist`**: Key noch nicht angelegt → `docker compose run --rm blobfish key init` (neu) bzw. `… -T blobfish key import < master.key`, dann `docker compose restart blobfish`. **`… not accessible inside the container (stat … permission denied)`** bzw. **`not readable`**: bind-gemountete Key-Datei (Docker Secret), die SELinux, rootless Docker/userns-remap oder Docker Desktop blockieren → Key ins Volume importieren (wie oben) und den `secrets`-Abschnitt entfernen. **`does not match this installation`**: falscher Key für diese Datenbank. Passphrase-Modus: in der GUI entsperren |
| „CSRF-Token ungültig“ / 403 hinter Proxy | Proxy ändert den `Host`-Header oder setzt einen fremden `Origin`; Seite neu laden |
| S3: `SignatureDoesNotMatch`, `InvalidDigest`, `XAmzContentSHA256Mismatch` | in der Verbindung *Kompatibilitätsmodus* bzw. *Path-Style* aktivieren; Uhrzeit prüfen |
| Backup „mit Warnungen“, Objekte fehlen | Objekte wurden während des Backups geändert oder gelöscht; beim nächsten Lauf werden sie wieder gesichert |
| Restore teilweise fehlgeschlagen | im Lauf „Fehlgeschlagene Objekte erneut wiederherstellen“; Rechte des Ziel-Buckets prüfen |
| Login-Passwort vergessen | `docker exec -it blobfish blobfish reset-password <user>` (deaktiviert auch TOTP) |
| Speicher wird nach Löschen nicht frei | Full-Maintenance braucht Sicherheitsabstand; nach 1–2 Tagen erneut prüfen oder Maintenance „full“ manuell starten |

### Alternative: NFS auf dem Host mounten

Kann der Container nicht selbst mounten (LXC, gehärtete Hosts, kein `SYS_ADMIN` erwünscht), mountest du den Export auf dem Docker-Host und bindest ihn als lokales Verzeichnis ein:

```bash
# /etc/fstab auf dem Docker-Host
192.168.178.49:/blobfish  /srv/blobfish-nfs  nfs4  rw,hard,noatime,nosuid,nodev,noexec,_netdev  0 0
```
```yaml
# docker-compose.yml
    volumes:
      - /srv/blobfish-nfs:/repos
```
In blobfish dann *Repository einbinden → Lokales Verzeichnis* mit Pfad `/repos` wählen. `SYS_ADMIN` und `apparmor:unconfined` können dann aus der Compose-Datei entfallen. Der Export muss weiterhin für UID/GID 10001 beschreibbar sein.

## Umzug auf einen anderen Host

1. Alten Container stoppen. Wurde der Export als NFS gemountet, wird er dabei ausgehängt.
2. Volume `/data` (siehe oben) auf den neuen Host kopieren, dort den Master-Key mit `docker compose run --rm -T blobfish key import < master.key` übernehmen, NFS-Export für die neue IP freigeben.
3. Neuen Container starten. Repositories, Jobs und Verlauf sind wieder da.

Ohne `/data` geht es über *Repository einbinden → Bestehendes verbinden* mit dem Recovery-Kit (siehe [disaster-recovery.md](disaster-recovery.md)).
