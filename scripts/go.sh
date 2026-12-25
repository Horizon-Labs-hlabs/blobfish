#!/usr/bin/env sh
# Runs the Go toolchain inside the official golang image so no local Go install is needed.
# Usage: scripts/go.sh build ./...   |   scripts/go.sh test ./...
set -eu
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
exec docker run --rm \
  -v "$ROOT":/src -w /src \
  -v blobfish-gomod:/go/pkg/mod \
  -v blobfish-gocache:/root/.cache/go-build \
  -e CGO_ENABLED=0 -e GOFLAGS="${GOFLAGS:-}" \
  golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa go "$@"
