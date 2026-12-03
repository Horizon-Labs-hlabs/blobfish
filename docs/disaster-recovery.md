# Disaster Recovery

## Szenario A: Container oder `/data` verloren, Repository intakt – Konfiguration zurückholen (empfohlen)

blobfish speichert nach jedem erfolgreichen Backup eine Kopie seiner Konfiguration in jedem Repository: Verbindungen, Buckets, Jobs, Benutzer und versiegelte Zugangsdaten. Mit Recovery-Kit **und** Master-Key ist die alte Instanz in wenigen Minuten wieder da:

```bash
# 1. Konfiguration mit dem kopia-CLI aus dem Repository holen (Passwort aus dem Recovery-Kit)
docker volume create blobfish_blobfish-data   # Name, den docker-compose.yml verwendet (Projekt "blobfish")
docker run --rm -it --entrypoint sh -v /mnt/nas/blobfish-repo:/repo:ro -v blobfish_blobfish-data:/out kopia/kopia:0.23.1 -c '
  export KOPIA_CONFIG_PATH=/tmp/k/c KOPIA_CACHE_DIRECTORY=/tmp/k/cache KOPIA_CHECK_FOR_UPDATES=false
  kopia repository connect filesystem --path=/repo --readonly
  kopia snapshot list blobfish-config@blobfish:/blobfish/config
  kopia restore <neueste-snapshot-id> /tmp/cfg
  cp /tmp/cfg/blobfish.db /out/blobfish.db && chown -R 10001:10001 /out && chmod 600 /out/blobfish.db'
# 2. Master-Key ins Key-Volume übernehmen und starten
cd deploy
docker compose run --rm -T blobfish key import < master.key
docker compose up -d
```

Danach sind Login, Verbindungen und Jobs wieder da, und die S3-Zugangsdaten funktionieren (Compose meldet nur, dass das Volume schon existiert). Verpasste Backups holt blobfish direkt nach. Das Repository wird beim ersten Zugriff automatisch neu verbunden. Bei NFS-Repositories ersetzt `/mnt/nas/blobfish-repo` den tatsächlichen Pfad zum Repository-Verzeichnis auf dem NAS. Genau dieser Ablauf wird in `test/e2e/dr.sh` automatisch getestet.

## Szenario A2: ohne Konfigurationssicherung (Master-Key fehlt o. Ä.)

1. blobfish neu installieren ([README.de.md](../README.de.md#schnellstart)) und das Setup durchführen.
2. **Repositories → Repository einbinden → „Bestehendes Repository verbinden“**.
3. Speicherort (NFS-Server, Export, Unterverzeichnis) und **Repository-Passwort aus dem Recovery-Kit** eintragen.
4. Unter **S3-Verbindungen** die Verbindung und den Ziel-Bucket neu anlegen (Ziel freigeben).
5. **Snapshots & Restore** zeigt alle Snapshots wieder an. Die Backup-Jobs sind nicht nötig, um wiederherzustellen.

## Szenario B: Wiederherstellung ganz ohne blobfish

Das Repository ist ein Standard-[kopia](https://kopia.io)-Repository. Getestet mit `kopia/kopia:0.23.1`:

```bash
mount -t nfs4 nas:/export /mnt/x
export KOPIA_PASSWORD='<Repository-Passwort aus dem Recovery-Kit>'
kopia repository connect filesystem --path=/mnt/x/blobfish-repo --readonly
kopia snapshot list --all
kopia restore <snapshot-id> /wiederherstellung
```

Hinweise zur Struktur:

- Jeder Ordner enthält `.blobfish-meta` (JSON) mit dem **Original-S3-Key** und den Metadaten jedes Objekts: Content-Type, Cache-Control, User-Metadata, Tags.
- Dateinamen sind sicher kodiert: `%XX` steht für ein Byte als Hex (z. B. `%25` = `%`), `%-` für ein leeres Key-Segment (`a//b`), `%2E` für einen führenden Punkt bei `.`/`..`. Das Suffix `%!` markiert ein Objekt, das genauso heißt wie ein „Ordner“.
- Mit dem Original-Key aus `.blobfish-meta` lassen sich Objekte z. B. per `aws s3 cp` wieder an ihre exakte Position hochladen.

## Szenario C: Master-Key verloren

Gespeicherte S3-Zugangsdaten und Repository-Passwörter sind dann nicht mehr entschlüsselbar. Vorgehen: `/data` neu aufsetzen, Repositories mit dem Recovery-Kit verbinden (Szenario A), S3-Zugangsdaten neu eintragen.

## Regelmäßig üben

- Die Verifikation läuft standardmäßig wöchentlich und liest 5 % der Daten vollständig. Für kritische Daten den Anteil erhöhen oder gelegentlich 100 % fahren.
- Restores in einen separaten Bucket oder Prefix probehalber durchführen (Probelauf + echter Restore mit SHA-256-Prüfung).
- Das Recovery-Kit nach jeder Repository-Neuanlage aktualisieren.
