#!/usr/bin/env sh
# Full GUI journey test: fresh blobfish (image blobfish:dev) + SeaweedFS, seed data, drive the web UI.
set -eu
cd "$(dirname "$0")"
ROOT="$(cd ../.. && pwd)"
mkdir -p data
[ -f data/master.key ] || { docker run --rm blobfish:dev genkey > data/master.key; chmod 400 data/master.key; }
[ -f data/gui-test-credentials.txt ] || { printf 'user=admin\npassword=%s\n' "$(openssl rand -base64 18)" > data/gui-test-credentials.txt; chmod 600 data/gui-test-credentials.txt; }
docker volume create blobfish-gomod >/dev/null; docker volume create blobfish-gocache >/dev/null
docker compose -f docker-compose.app.yml -f docker-compose.nfs.yml down -v >/dev/null 2>&1 || true
docker compose -f docker-compose.app.yml -f docker-compose.nfs.yml up -d >/dev/null
GO="docker run --rm --network e2e_default -v $ROOT:/src -w /src -v blobfish-gomod:/go/pkg/mod -v blobfish-gocache:/root/.cache/go-build -e CGO_ENABLED=0"
sleep 6
docker compose -f docker-compose.app.yml -f docker-compose.nfs.yml exec -T nfs chown 10001:10001 /export
$GO -e S3_ENDPOINT=http://s3:8333 golang:1.27-alpine go run ./test/e2e/seed
TOKEN=$(docker compose -f docker-compose.app.yml logs blobfish | grep -o 'setup token: [0-9a-f]*' | tail -1 | cut -d' ' -f3)
PW=$(grep password data/gui-test-credentials.txt | cut -d= -f2)
$GO -e BF_TOKEN="$TOKEN" -e BF_PASSWORD="$PW" -e BF_NFS_SERVER=nfs golang:1.27-alpine go run ./test/e2e/guiflow
