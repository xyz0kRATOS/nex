#!/usr/bin/env bash
# Dashboard walkthrough end to end: the compose stack with the demo shop and
# a webhook receiver (project "nexui", server on 127.0.0.1:18080), then
# headless Chromium (the Playwright image) runs ui/ui.mjs: sign-in, every
# page, incidents, alerts, uptime, SLOs, dashboards, the admin pages, a
# viewer account and a 390px-wide screen. See README.md.
#
#   scripts/e2e/ui.sh            # build, start, walk through, tear down
#   KEEP=1 scripts/e2e/ui.sh     # keep the stack running afterwards
set -euo pipefail
# Git Bash on Windows: keep container paths in docker arguments as they are.
docker() { MSYS_NO_PATHCONV=1 command docker "$@"; }

HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../.." && pwd)
HOST_HERE=$(cd "$HERE" && (pwd -W 2>/dev/null || pwd)) # docker -v path (C:/... on Windows)
PW_VERSION=${PLAYWRIGHT_VERSION:-1.49.1}
PROJECT=${NEX_E2E_PROJECT:-nexui}
PORT=${NEX_E2E_PORT:-18080}
FAULT_PORT=${NEX_E2E_FAULT_PORT:-18082}
PASSWORD=e2e-admin-password
SHOTS=${SHOTS:-$ROOT/.e2e-shots}
HOST_SHOTS=$(mkdir -p "$SHOTS" && cd "$SHOTS" && (pwd -W 2>/dev/null || pwd))
WARMUP=${WARMUP:-240}

export NEX_VERSION=ui-e2e NEX_ADMIN_PASSWORD=$PASSWORD DEMO_RPS=${DEMO_RPS:-5}
OVERRIDE=$(mktemp)
cat >"$OVERRIDE" <<EOF
services:
  nex-server:
    ports: !override
      - "127.0.0.1:$PORT:8080"
  payments:
    image: nex-demo:ui-e2e
    ports: !override
      - "127.0.0.1:$FAULT_PORT:8080"
  gateway: { image: "nex-demo:ui-e2e" }
  checkout: { image: "nex-demo:ui-e2e" }
  loadgen: { image: "nex-demo:ui-e2e" }
  hook:
    profiles: [demo]
    image: mendhak/http-https-echo:35
    environment:
      HTTP_PORT: "8080"
EOF
# Paths as docker sees them (C:/... under Git Bash, where path conversion is off above).
hostpath() { cygpath -m "$1" 2>/dev/null || echo "$1"; }
compose() {
  docker compose -p "$PROJECT" -f "$(hostpath "$ROOT/compose.yaml")" -f "$(hostpath "$OVERRIDE")" \
    --project-directory "$(hostpath "$ROOT")" --profile demo "$@"
}

cleanup() {
  docker rm -f "$PROJECT-pw" >/dev/null 2>&1 || true
  if [ "${KEEP:-0}" = 1 ]; then
    echo "kept: http://127.0.0.1:$PORT (admin@localhost / $PASSWORD); remove with:"
    echo "  docker compose -p $PROJECT --profile demo down -v"
  else
    compose down -v --remove-orphans >/dev/null 2>&1 || true
  fi
  rm -f "$OVERRIDE"
}
trap cleanup EXIT

compose up -d --build --wait nex-server
compose up -d
echo "waiting ${WARMUP}s for traffic, rollups and a first incident..."
# Errors from payments make an incident and give the alert rule something to see.
sleep 30
curl -sf -X POST "127.0.0.1:$FAULT_PORT/fault" -d '{"mode":"error","error_rate":0.4}' >/dev/null
sleep $((WARMUP - 30))

status=0
docker run --rm --name "$PROJECT-pw" --network "${PROJECT}_default" --ipc=host \
  -v "$HOST_HERE/ui:/e2e:ro" -v "$HOST_SHOTS:/shots" \
  -e NEX_URL=http://nex-server:8080 -e NEX_ADMIN_PASSWORD="$PASSWORD" -e HOOK_URL=http://hook:8080/nex \
  "mcr.microsoft.com/playwright:v$PW_VERSION-noble" bash -c "
    set -e
    mkdir -p /tmp/run && cp /e2e/* /tmp/run/ && cd /tmp/run
    npm init -y >/dev/null && npm install --no-audit --no-fund --silent playwright@$PW_VERSION >/dev/null
    node ui.mjs" || status=$?
curl -s -X POST "127.0.0.1:$FAULT_PORT/fault" -d '{"mode":"none"}' >/dev/null || true

# The webhook receiver must have seen the channel test and the rule firing.
hooks=$(docker logs "$PROJECT-hook-1" 2>&1 | grep -c '"path": *"/nex"' || true)
if [ "${hooks:-0}" -ge 2 ]; then echo "PASS webhook receiver got $hooks notifications"; else
  echo "FAIL webhook receiver got ${hooks:-0} notifications"
  status=1
fi
echo "screenshots: $SHOTS"
if [ "$status" -eq 0 ]; then echo "ui e2e: all checks passed"; else echo "ui e2e: some checks failed"; fi
exit "$status"
