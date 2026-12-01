#!/usr/bin/env sh
# Runs the S3 integration tests against SeaweedFS. COMPAT=1 ./run.sh tests compatibility mode.
set -eu
cd "$(dirname "$0")"
docker volume create blobfish-gomod >/dev/null
docker volume create blobfish-gocache >/dev/null
trap 'docker compose down -v >/dev/null 2>&1' EXIT
docker compose run --rm tests
