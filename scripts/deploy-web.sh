#!/usr/bin/env bash
# Atomic, idempotent deployment of xbot Web frontend assets.
# Usage:
#   bash scripts/deploy-web.sh [--skip-build]
#
# Env overrides:
#   XBOT_WEB_DESTS   colon-separated target dirs (default: /home/smith/go/bin/web/dist:/home/smith/.xbot/web/dist)
#   XBOT_HEALTH_URL  URL to verify live index.html bundle hash (default: http://127.0.0.1:16000/)

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SKIP_BUILD=0
for arg in "$@"; do
  case "$arg" in
    --skip-build) SKIP_BUILD=1 ;;
    *) echo "Unknown arg: $arg" >&2; exit 2 ;;
  esac
done

if [ "$SKIP_BUILD" -eq 0 ]; then
  echo "── Building web frontend..."
  (cd "$ROOT/web" && npm run build)
fi

SRC="$ROOT/web/dist"
[ -f "$SRC/index.html" ] || { echo "❌ $SRC/index.html not found" >&2; exit 1; }

DESTS="${XBOT_WEB_DESTS:-/home/smith/go/bin/web/dist:/home/smith/.xbot/web/dist}"
TS="$(date +%Y%m%d%H%M%S)"
IFS=':' read -r -a DEST_ARR <<< "$DESTS"

for DEST in "${DEST_ARR[@]}"; do
  [ -n "$DEST" ] || continue
  PARENT="$(dirname "$DEST")"
  mkdir -p "$PARENT"
  rm -rf "${DEST}.new"
  cp -a "$SRC" "${DEST}.new"
  if [ -d "$DEST" ]; then
    mv "$DEST" "${DEST}.bak-${TS}"
  fi
  mv "${DEST}.new" "$DEST"
  echo "   ✓ Deployed -> $DEST"
done

HEALTH_URL="${XBOT_HEALTH_URL:-http://127.0.0.1:16000/}"
TMP_HTML="$(mktemp /tmp/xbot_deploy_check.XXXXXX.html)"
trap 'rm -f "$TMP_HTML"' EXIT

CODE="$(curl -s -o "$TMP_HTML" -w '%{http_code}' "$HEALTH_URL" || true)"
DIST_HASH="$(grep -o 'assets/index-[^"]*\.js' "$SRC/index.html" | head -n 1 || true)"
LIVE_HASH="$(grep -o 'assets/index-[^"]*\.js' "$TMP_HTML" | head -n 1 || true)"

echo "── Verify $HEALTH_URL: HTTP=$CODE dist=$DIST_HASH live=$LIVE_HASH"
if [ "$CODE" != "200" ] || [ -z "$DIST_HASH" ] || [ "$DIST_HASH" != "$LIVE_HASH" ]; then
  echo "❌ Live verification failed (HTTP=$CODE dist=$DIST_HASH live=$LIVE_HASH)" >&2
  exit 1
fi
echo "✅ Web deploy verified"
