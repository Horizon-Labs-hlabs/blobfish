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
  golang:1.27-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 go "$@"
