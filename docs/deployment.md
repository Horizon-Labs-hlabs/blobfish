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

```bash
git clone <repo-url> blobfish && cd blobfish
docker build -t blobfish:latest --build-arg VERSION=$(git describe --tags --always) .
```

**Master-Key erzeugen** (schützt die gespeicherten S3-Zugangsdaten und Repository-Passwörter):
```bash
mkdir -p deploy/secrets
docker run --rm blobfish:latest genkey > deploy/secrets/master.key
sudo chown root:root deploy/secrets/master.key && sudo chmod 400 deploy/secrets/master.key
```
Den Inhalt der Datei zusätzlich in einem Passwort-Manager ablegen. Alternativ `BLOBFISH_KEY_MODE=passphrase` setzen; dann gibt es keine Datei, und nach jedem Neustart muss die Passphrase in der GUI eingegeben werden.

**Konfiguration** in `deploy/docker-compose.yml` anpassen:
- `TZ`: Zeitzone für die Zeitpläne
- `BLOBFISH_TLS_SANS`: Hostname/IP, unter dem die GUI erreichbar ist (für das selbstsignierte Zertifikat)
- `ports`: ggf. auf eine Admin-IP binden, z. B. `"10.0.0.20:8443:8443"`
- optional ein lokales Verzeichnis als Repository-Speicher unter `/repos` einhängen

**Starten:**
```bash
cd deploy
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
- [ ] Master-Key und Recovery-Kits offline gesichert, getrennt vom Backup
- [ ] Verifikation nach Zeitplan aktiv; regelmäßig einen Probe-Restore durchführen
- [ ] Hosts mit AppArmor: `apparmor:unconfined` nur, wenn NFS genutzt wird. Ohne NFS die Zeilen `SYS_ADMIN` und `apparmor:unconfined` aus der Compose-Datei entfernen.
- [ ] SELinux-Hosts (Fedora/RHEL): bei Mount-Fehlern `security_opt: label=disable` ergänzen oder eine passende Policy verwenden
