#!/usr/bin/env sh
# Full GUI journey test: fresh blobfish (image blobfish:dev) + SeaweedFS (+ NFS server), seed data,
# drive the web UI.
#
# The NFS server container uses the host kernel's nfsd; the blobfish container uses the host's NFS
# client. On Linux hosts load the modules first:  sudo modprobe -a nfsd nfs nfsv4
# NFS=0 ./gui.sh skips the NFS part (e.g. on hosts without NFS kernel support).
set -eu
cd "$(dirname "$0")"
ROOT="$(cd ../.. && pwd)"
NFS="${NFS:-1}"
FILES="-f docker-compose.app.yml"
[ "$NFS" = 1 ] && FILES="$FILES -f docker-compose.nfs.yml"
DC="docker compose $FILES"

mkdir -p data
# The master key must be owned by root (0400) like in production: root in the container has no
# CAP_DAC_OVERRIDE and cannot read a key owned by the CI/host user. Fresh key per run (DB is reset too).
rm -f data/master.key
docker run --rm -v "$PWD/data:/d" --entrypoint sh blobfish:dev -c \
  '/usr/local/bin/blobfish genkey > /d/master.key && chown 0:0 /d/master.key && chmod 400 /d/master.key'
[ -f data/gui-test-credentials.txt ] || { printf 'user=admin\npassword=%s\n' "$(openssl rand -base64 18)" > data/gui-test-credentials.txt; chmod 600 data/gui-test-credentials.txt; }
docker volume create blobfish-gomod >/dev/null; docker volume create blobfish-gocache >/dev/null
docker compose -f docker-compose.app.yml -f docker-compose.nfs.yml down -v >/dev/null 2>&1 || true
$DC up -d >/dev/null

# wait_for <service> <log pattern> <what>: fail with the service logs if it does not become ready
wait_for() {
  i=0
  while [ $i -lt 60 ]; do
    if [ -z "$($DC ps --status running -q "$1")" ]; then
      echo "FAIL: service '$1' exited ($3). Logs:" >&2; $DC logs --tail 50 "$1" >&2; exit 1
    fi
    if $DC logs "$1" 2>/dev/null | grep -q "$2"; then return 0; fi
    i=$((i + 1)); sleep 2
  done
  echo "FAIL: service '$1' not ready after 120s ($3). Logs:" >&2; $DC logs --tail 50 "$1" >&2; exit 1
}

wait_for blobfish "setup token" "blobfish"
wait_for s3 "Starting S3 API Server" "SeaweedFS S3"
NFS_ENV=""
if [ "$NFS" = 1 ]; then
  wait_for nfs "READY AND WAITING" "NFS server – are the nfsd kernel modules loaded? (sudo modprobe -a nfsd nfs nfsv4)"
  $DC exec -T nfs chown 10001:10001 /export
  NFS_ENV="-e BF_NFS_SERVER=nfs"
fi

GO="docker run --rm --network e2e_default -v $ROOT:/src -w /src -v blobfish-gomod:/go/pkg/mod -v blobfish-gocache:/root/.cache/go-build -e CGO_ENABLED=0"
$GO -e S3_ENDPOINT=http://s3:8333 golang:1.27-alpine go run ./test/e2e/seed
TOKEN=$($DC logs blobfish | grep -o 'setup token: [0-9a-f]*' | tail -1 | cut -d' ' -f3)
PW=$(grep password data/gui-test-credentials.txt | cut -d= -f2)
# shellcheck disable=SC2086
$GO -e BF_TOKEN="$TOKEN" -e BF_PASSWORD="$PW" $NFS_ENV golang:1.27-alpine go run ./test/e2e/guiflow
