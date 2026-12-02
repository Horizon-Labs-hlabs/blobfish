#!/usr/bin/env sh
# Disaster-recovery test. Run after gui.sh (uses its environment):
#   1. download the recovery kit through the GUI
#   2. with the plain kopia CLI and only the kit password, restore blobfish's configuration
#      backup from the repository into an EMPTY /data volume
#   3. start a fresh blobfish container with that /data and the same master key
#   4. check: login works, jobs are back, S3 credentials decrypt (connection test), snapshots visible
set -eu
cd "$(dirname "$0")"
J=$(mktemp -d)
trap 'docker rm -f bf-dr >/dev/null 2>&1; docker volume rm -f bf-dr bf-dr-key >/dev/null 2>&1; rm -rf "$J"' EXIT
PW=$(grep password data/gui-test-credentials.txt | cut -d= -f2)
c() { curl -sk -c "$J/c" -b "$J/c" "$@"; }
csrf() { grep -o 'name="_csrf" value="[^"]*"' | head -1 | cut -d'"' -f4; }
fail() { echo "FAIL: $*" >&2; exit 1; }
login() {
  rm -f "$J/c"
  T=$(c "$1/login" | csrf)
  c -o /dev/null --data-urlencode "_csrf=$T" --data-urlencode username=admin --data-urlencode "password=$PW" "$1/login"
}

B=https://127.0.0.1:8443
login $B
T=$(c $B/ | csrf)
c -H "Origin: $B" --data-urlencode "_csrf=$T" --data-urlencode "current=$PW" $B/repositories/1/kit -o "$J/kit.txt"
grep -A1 "Repository-Passwort:" "$J/kit.txt" | tail -1 | tr -d ' ' > "$J/pw"
[ -s "$J/pw" ] || fail "recovery kit download"
echo "✔ Recovery-Kit über die GUI heruntergeladen"
docker compose -f docker-compose.app.yml exec -T blobfish blobfish key show > "$J/master.key"
[ -s "$J/master.key" ] || fail "master key backup (key show)"
echo "✔ Master-Key mit 'key show' gesichert"

docker volume create bf-dr >/dev/null
docker run --rm --entrypoint sh -v e2e_bf-repos:/repos:ro -v bf-dr:/out -v "$J/pw:/pw:ro" kopia/kopia:0.23.1 -c '
  export KOPIA_CONFIG_PATH=/tmp/k/c KOPIA_CACHE_DIRECTORY=/tmp/k/cache KOPIA_LOG_DIR=/tmp/k/l KOPIA_CHECK_FOR_UPDATES=false KOPIA_PASSWORD="$(cat /pw)"
  kopia repository connect filesystem --path=/repos/blobfish-repo --readonly >/dev/null
  ID=$(kopia snapshot list blobfish-config@blobfish:/blobfish/config --json | grep -o "\"id\": *\"[0-9a-f]*\"" | tail -1 | cut -d\" -f4)
  kopia restore "$ID" /tmp/cfg >/dev/null
  cp /tmp/cfg/blobfish.db /out/blobfish.db && chown -R 10001:10001 /out && chmod 600 /out/blobfish.db' || fail "kopia CLI restore of configuration"
echo "✔ Konfiguration nur mit kopia-CLI + Recovery-Kit in leeres /data wiederhergestellt"

docker volume create bf-dr-key >/dev/null
docker run --rm -i -v bf-dr-key:/keys blobfish:dev key import < "$J/master.key" 2>/dev/null || fail "key import into fresh key volume"
echo "✔ Master-Key in frisches Key-Volume importiert"
docker compose -f docker-compose.app.yml stop blobfish >/dev/null 2>&1
docker run -d --name bf-dr --network e2e_default -p 127.0.0.1:8444:8443 -v bf-dr:/data -v e2e_bf-repos:/repos \
  -v bf-dr-key:/keys --tmpfs /tmp --tmpfs /run/blobfish --tmpfs /mnt/blobfish \
  --cap-drop ALL --cap-add SYS_ADMIN --cap-add SETUID --cap-add SETGID --cap-add CHOWN --cap-add KILL --cap-add NET_BIND_SERVICE \
  --security-opt apparmor:unconfined blobfish:dev >/dev/null
i=0; until docker logs bf-dr 2>&1 | grep -q "listening (HTTPS)"; do i=$((i+1)); [ $i -lt 30 ] || { docker logs bf-dr; fail "fresh instance did not start"; }; sleep 1; done
B=https://127.0.0.1:8444
login $B
JOBS=$(c $B/jobs | grep -o 'produktion-[a-z]*' | sort -u | tr '\n' ' ')
case "$JOBS" in *produktion-nightly*) ;; *) fail "jobs not restored: '$JOBS'";; esac
echo "✔ Neue Instanz: Login und Jobs wiederhergestellt ($JOBS)"
CID=$(c $B/connections | grep -o '/connections/[0-9][0-9]*' | head -1)
T=$(c "$B$CID" | csrf)
OUT=$(c -L -H "Origin: $B" --data-urlencode "_csrf=$T" "$B$CID/test")
echo "$OUT" | grep -q "Verbindung erfolgreich" || { echo "$OUT" | grep -o 'class="flash[^<]*' >&2; fail "S3 connection with restored credentials"; }
echo "✔ S3-Zugangsdaten mit dem Master-Key entschlüsselt, Verbindungstest erfolgreich"
N=$(c $B/snapshots/1 | grep -c 'Neuesten durchsuchen' || true)
[ "$N" -ge 1 ] || { docker logs bf-dr 2>&1 | tail -5 >&2; fail "snapshots not visible"; }
echo "✔ Repository automatisch neu verbunden, Snapshots sichtbar"
echo "DISASTER-RECOVERY ERFOLGREICH"
