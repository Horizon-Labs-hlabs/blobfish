# Deployment

Diese Anleitung führt von einem leeren Linux-Server bis zu einem laufenden blobfish mit NFS-Repository.

## 1. Voraussetzungen

| Bereich | Anforderung |
|---|---|
| Host | Linux (x86_64 oder arm64) mit Docker Engine ≥ 24 und Docker Compose v2 |
| Ressourcen | ab 2 vCPU und 2 GB RAM; je Repository bis zu `BLOBFISH_CACHE_MB` (Standard 2 GB) Platz für den Cache im Volume `/data` |
| Netz – Benutzer | TCP 8443 (HTTPS) vom Admin-Netz zum Host |
| Netz – S3 | ausgehend zu den S3-Endpoints (meist 443) |
| Netz – NFS | ausgehend TCP 2049 zum NFS-Server (nur NFSv4, kein rpcbind/portmapper nötig) |
| Kernel – NFS | Der Container mountet mit dem **Kernel des Docker-Hosts**: Dort muss der NFS-Client verfügbar sein (`sudo modprobe -a nfs nfsv4`, dauerhaft über `/etc/modules-load.d/nfs.conf`). In Proxmox-LXC zusätzlich Feature „NFS“ und privilegierter Container, oder NFS auf dem Host mounten (siehe [operations.md](operations.md#alternative-nfs-auf-dem-host-mounten)) |
| Zeit | NTP-synchronisierte Uhr (S3-Signaturen, TOTP und Zeitpläne hängen davon ab) |

Speicherbedarf auf dem Repository grob abschätzen: Datenmenge der Quellen × Kompressionsfaktor, plus die täglich geänderten Daten × Aufbewahrungsdauer. Bereits komprimierte Daten wie Bilder, Videos und Archive schrumpfen nicht. Das Dashboard zeigt den tatsächlichen Verbrauch und den Ersparnisfaktor.

## 2. NFS-Export vorbereiten

blobfish schreibt als **UID/GID 10001**. Der Export muss für diese ID beschreibbar sein. Am einfachsten ist es, alle Zugriffe des blobfish-Hosts auf diese ID abzubilden:

**Linux (`/etc/exports`)**
```
/srv/backup/blobfish  10.0.0.20(rw,sync,no_subtree_check,all_squash,anonuid=10001,anongid=10001)
```
```bash
sudo mkdir -p /srv/backup/blobfish && sudo chown 10001:10001 /srv/backup/blobfish
sudo exportfs -ra
```

**Synology DSM**: Freigabe anlegen → NFS-Berechtigungen → Hostname/IP des blobfish-Hosts, *Lesen/Schreiben*, Squash: *Alle Benutzer zu admin zuordnen* oder (empfohlen) einen eigenen Benutzer mit UID 10001 anlegen und darauf mappen. NFSv4.1 im Dateidienst aktivieren.

**TrueNAS**: Dataset anlegen, Eigentümer UID/GID 10001 setzen, NFS-Freigabe mit *Mapall User/Group* = 10001, Netzwerk auf den blobfish-Host einschränken, NFSv4 aktivieren.

Hinweise:
- Exporte immer auf die IP des blobfish-Hosts beschränken.
- Kerberos (`sec=krb5*`) wird nicht unterstützt. Die Backup-Daten sind bereits verschlüsselt, bevor sie das Netz verlassen. NFS-Traffic gehört trotzdem in ein eigenes Storage-Netz bzw. VLAN.
- blobfish mountet immer mit `hard,nosuid,nodev,noexec`. Zusätzliche Optionen wie `rsize`, `wsize`, `nconnect` oder `timeo` sind per GUI einstellbar.

## 3. S3-Zugangsdaten mit minimalen Rechten

Lege für blobfish **eigene** Zugangsdaten an, getrennt nach Zweck. Beispiele als AWS-IAM-Policy; bei anderen Anbietern die entsprechenden Rechte vergeben.

**Backup-Quelle (nur lesen)**
```json
{
  "Version": "2012-10-17",
  "Statement": [
    { "Effect": "Allow", "Action": ["s3:ListBucket"], "Resource": "arn:aws:s3:::QUELL-BUCKET" },
    { "Effect": "Allow", "Action": ["s3:GetObject", "s3:GetObjectTagging"], "Resource": "arn:aws:s3:::QUELL-BUCKET/*" }
  ]
}
```

**Restore-Ziel (schreiben)**
```json
{
  "Version": "2012-10-17",
  "Statement": [
    { "Effect": "Allow", "Action": ["s3:ListBucket"], "Resource": "arn:aws:s3:::ZIEL-BUCKET" },
    { "Effect": "Allow", "Action": ["s3:PutObject", "s3:PutObjectTagging", "s3:GetObject", "s3:AbortMultipartUpload"], "Resource": "arn:aws:s3:::ZIEL-BUCKET/*" }
  ]
}
```

Zu den einzelnen Rechten:
- `s3:ListAllMyBuckets` ist optional. Damit kann „Verbindung testen“ die Buckets auflisten, ohne dieses Recht trägst du sie manuell ein.
- `GetObject` auf dem Ziel braucht blobfish für die Konfliktprüfung (HEAD) und die SHA-256-Prüfung nach dem Restore.
- **Empfehlung:** Für Quelle und Ziel unterschiedliche Zugangsdaten verwenden, also zwei Verbindungen in blobfish anlegen. Dann können die Backup-Rechte nichts im Produktiv-Bucket ändern.
- **Nicht-AWS-Speicher:** Bei Fehlern wie `InvalidDigest`, `XAmzContentSHA256Mismatch` oder `NotImplemented` in der Verbindung den *Kompatibilitätsmodus* einschalten. Bei Adressierungsfehlern *Path-Style* aktivieren.

## 4. Installation

**Empfohlen: fertiges Release.** Jedes Release unter *Releases* im GitHub-Repository enthält ein Multi-Arch-Image (amd64/arm64) in der GitHub Container Registry sowie `blobfish-vX.Y.Z-deploy.tar.gz` (Compose-Datei, auf die Version gepinnt, plus Doku).

```bash
mkdir -p /opt/blobfish && cd /opt/blobfish
# Deploy-Bundle des gewünschten Releases herunterladen (Releases-Seite) und entpacken:
tar xzf blobfish-v0.1.0-deploy.tar.gz --strip-components=1
docker compose pull
```

Ist das Repository privat, ist auch das Image privat. Dann vorher einmal anmelden, mit einem GitHub-Token, das nur `read:packages` darf:
```bash
echo "<token>" | docker login ghcr.io -u <github-user> --password-stdin
```

Optional die Herkunft des Images prüfen. Jedes Release ist mit cosign signiert und hat eine Build-Provenance-Attestierung; die genauen Befehle stehen in den Release Notes:
```bash
cosign verify ghcr.io/horizon-labs-hlabs/blobfish:0.1.0 \
  --certificate-identity-regexp '^https://github.com/Horizon-Labs-hlabs/blobfish/.github/workflows/release.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

**Alternative: selbst bauen** (z. B. für eigene Änderungen):
```bash
git clone https://github.com/Horizon-Labs-hlabs/blobfish.git && cd blobfish/deploy
docker compose build
```

Die Compose-Datei verwendet den festen Projektnamen `blobfish`: Die Volumes heißen immer `blobfish_blobfish-data` und `blobfish_blobfish-key`, unabhängig vom Verzeichnis.

**Master-Key erzeugen** (schützt die gespeicherten S3-Zugangsdaten und Repository-Passwörter). Er liegt im Docker-Volume `blobfish-key`, nur für root im Container lesbar. Im Verzeichnis mit der `docker-compose.yml`:
```bash
docker compose run --rm blobfish key init
```
Den ausgegebenen Key (64 Hex-Zeichen) **sofort im Passwort-Manager ablegen**; später anzeigen geht mit `docker compose exec blobfish blobfish key show`. Einen vorhandenen Key übernimmst du mit `docker compose run --rm -T blobfish key import < master.key`. Ein vorhandener Key wird nie überschrieben.

Alternativen:
- `BLOBFISH_KEY_MODE=passphrase`: kein Key auf dem Server; nach jedem Neustart muss die Passphrase in der GUI eingegeben werden.
- Docker Secret statt Volume (Abschnitt `secrets` in der Compose-Datei): Die Host-Datei muss für root **im Container** lesbar sein. Unter SELinux, rootless Docker/userns-remap und Docker Desktop klappt das oft nicht; dann bleibt blobfish gesperrt (siehe [operations.md](operations.md#fehlersuche)).

**Konfiguration** in der `docker-compose.yml` anpassen:
- `TZ`: Zeitzone für die Zeitpläne
- `BLOBFISH_TLS_SANS`: Hostname/IP, unter dem die GUI erreichbar ist (für das selbstsignierte Zertifikat)
- `ports`: ggf. auf eine Admin-IP binden, z. B. `"10.0.0.20:8443:8443"`
- optional ein lokales Verzeichnis als Repository-Speicher unter `/repos` einhängen

**Starten:**
```bash
docker compose up -d
docker compose logs blobfish | grep -E "setup token|cert_sha256"
```
`https://<host>:8443` öffnen und den Zertifikats-Fingerprint mit `cert_sha256` aus dem Log vergleichen. Dann Setup-Token und Admin-Konto eingeben.

**Erste Konfiguration:**
1. *Einstellungen* → Zwei-Faktor-Anmeldung einrichten (empfohlen).
2. *S3-Verbindungen* → Verbindung anlegen → testen → Buckets als Quelle bzw. Ziel registrieren.
3. *Repositories* → NFS-Freigabe einbinden → **Recovery-Kit herunterladen**, sicher ablegen und bestätigen.
4. *Backup-Jobs* → Job anlegen → „Jetzt sichern“ → Lauf prüfen.
5. *Snapshots & Restore* → einen Probelauf in den Ziel-Bucket machen.

## 5. TLS

| Variante | Konfiguration |
|---|---|
| Selbstsigniert (Standard) | nichts tun; Zertifikat liegt in `/data/tls`, Fingerprint steht im Log |
| Eigenes Zertifikat | Dateien einhängen und `BLOBFISH_TLS_CERT=/certs/fullchain.pem`, `BLOBFISH_TLS_KEY=/certs/privkey.pem` setzen (für UID 10001 lesbar) |
| Reverse Proxy | `BLOBFISH_TLS_DISABLE=true` **und** `BLOBFISH_BEHIND_PROXY=true`; blobfish nur im internen Docker-Netz erreichbar machen |

Beispiel Caddy (`Caddyfile`):
```
backup.example.lan {
    reverse_proxy blobfish:8443
}
```
Der Proxy muss `Host` unverändert weitergeben (Caddy und Traefik tun das standardmäßig), sonst greift der Origin-Check und Formulare werden mit 403 abgelehnt. Für große `.tar.gz`-Downloads keine kurzen Proxy-Timeouts setzen.

## 6. Härtungs-Checkliste

- [ ] Port 8443 nur aus dem Admin-Netz erreichbar (Firewall oder Bindung an eine Admin-IP)
- [ ] TOTP für alle Konten aktiviert
- [ ] getrennte, minimale S3-Zugangsdaten für Quelle und Ziel
- [ ] NFS-Export auf die Host-IP beschränkt, eigenes Storage-Netz
- [ ] Master-Key und Recovery-Kits offline gesichert, getrennt vom Backup; Sicherung in der GUI bestätigt
- [ ] **Unveränderliche Snapshots auf dem NAS** für den Export aktiviert (ZFS/TrueNAS-Snapshot-Aufgabe, Synology „Immutable Snapshots“ …) mit einer Aufbewahrung, die der blobfish-Host nicht verkürzen kann. Das ist der einzige Schutz, wenn der blobfish-Host selbst kompromittiert wird (siehe [SECURITY.md](../SECURITY.md#bedrohungsmodell-löschen-von-produktivdaten-und-backups)).
- [ ] Produktiv-Bucket mit Versionierung bzw. Object Lock; blobfish-Quell-Zugangsdaten ohne Löschrechte
- [ ] Benachrichtigungen eingerichtet und Testnachricht empfangen; `/healthz/backups` im Monitoring
- [ ] `BLOBFISH_PROTECT_DAYS` passend zur Reaktionszeit gesetzt (Standard 14 Tage)
- [ ] Verifikation nach Zeitplan aktiv; regelmäßig einen Probe-Restore durchführen
- [ ] Hosts mit AppArmor: `apparmor:unconfined` nur, wenn NFS genutzt wird. Ohne NFS die Zeilen `SYS_ADMIN` und `apparmor:unconfined` aus der Compose-Datei entfernen.
- [ ] SELinux-Hosts (Fedora/RHEL): bei Mount-Fehlern `security_opt: label=disable` ergänzen oder eine passende Policy verwenden
