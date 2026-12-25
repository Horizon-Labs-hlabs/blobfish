#!/usr/bin/env sh
# Regenerates README screenshots (docs/assets/screenshots) and docs/assets/social-preview.png
# from a populated test instance. Usage: docker build -t blobfish:dev ../.. && ./screenshots.sh
set -eu
cd "$(dirname "$0")"
ROOT="$(cd ../.. && pwd)"
./gui.sh >/dev/null
PW=$(grep password data/gui-test-credentials.txt | cut -d= -f2)
J=$(mktemp -d)
trap 'docker rm -f bf-chrome >/dev/null 2>&1; rm -rf "$J"; docker compose -f docker-compose.app.yml -f docker-compose.nfs.yml down -v >/dev/null 2>&1' EXIT
B=https://127.0.0.1:8443
c() { curl -sk -c "$J/c" -b "$J/c" "$@"; }
csrf() { grep -o 'name="_csrf" value="[^"]*"' | head -1 | cut -d'"' -f4; }
T=$(c $B/login | csrf)
c -o /dev/null --data-urlencode "_csrf=$T" --data-urlencode username=admin --data-urlencode "password=$PW" $B/login
T=$(c $B/ | csrf)
# a healthy-looking dashboard: confirm key material like a real operator would
c -o /dev/null -H "Origin: $B" --data-urlencode "_csrf=$T" $B/settings/masterkey
c -o /dev/null -H "Origin: $B" --data-urlencode "_csrf=$T" $B/repositories/2/kit/confirm
SESSION=$(grep -E "__Host-blobfish_session" "$J/c" | awk '{print $7}' | tail -1)
[ -n "$SESSION" ] || { echo "FAIL: curl login failed"; exit 1; }
SNAP=$(c $B/snapshots/1 | grep -o '/snapshots/1/s/[0-9a-f]*' | head -1 | sed 's#.*/##')
echo "snapshot: ${SNAP:-<none>}"
[ -n "$SNAP" ] || { echo "FAIL: no snapshot id found"; exit 1; }

docker run -d --rm --name bf-chrome --network e2e_default chromedp/headless-shell@sha256:d37e2e4618c3c2616e71c17a22df2689c5c22ce526972fb759b60d009251832b --ignore-certificate-errors --lang=de-DE >/dev/null
sleep 3
CIP=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' bf-chrome)
mkdir -p "$ROOT/docs/assets/screenshots"
docker run --rm --network e2e_default -v "$ROOT/test/e2e/screenshots":/w -w /w -v blobfish-gomod:/go/pkg/mod -v blobfish-gocache:/root/.cache/go-build \
  -v "$ROOT/docs/assets/screenshots":/out -v "$ROOT/web/static":/assets:ro -e CGO_ENABLED=0 \
  -e CHROME_WS="ws://$CIP:9222/" -e SESSION="$SESSION" -e SNAP="$SNAP" golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa go run .
mv "$ROOT/docs/assets/screenshots/social-preview.png" "$ROOT/docs/assets/social-preview.png"
