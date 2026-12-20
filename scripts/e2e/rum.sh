#!/usr/bin/env bash
# Browser monitoring (RUM) end to end: nex-server in Docker, a browser token,
# a test page served on two origins, and headless Chromium (the Playwright
# image) loading the built nex-rum.js. Then checks what reached the API and
# that wrong origins and wrong token kinds are refused. See README.md.
#
#   scripts/e2e/rum.sh              # uses image nex-server:e2e (build it first)
#   NEX_SERVER_IMAGE=... scripts/e2e/rum.sh
set -euo pipefail
# Git Bash on Windows: keep container paths in docker arguments as they are.
docker() { MSYS_NO_PATHCONV=1 command docker "$@"; }

HERE=$(cd "$(dirname "$0")" && pwd)
HOST_HERE=$(cd "$HERE" && (pwd -W 2>/dev/null || pwd)) # docker -v path (C:/... on Windows)
IMAGE=${NEX_SERVER_IMAGE:-nex-server:e2e}
PW_VERSION=${PLAYWRIGHT_VERSION:-1.49.1}
PORT=${NEX_E2E_PORT:-18090}
NET=nex-rum-e2e
SERVER=nex-rum-e2e-server
BASE=http://127.0.0.1:$PORT
FAILS=0

cleanup() {
  docker rm -f "$SERVER" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
}
trap cleanup EXIT
pass() { echo "PASS $*"; }
fail() { echo "FAIL $*"; FAILS=$((FAILS + 1)); }
expect() { # expect NAME WANT GOT
  if [ "$2" = "$3" ]; then pass "$1 ($3)"; else fail "$1: want $2, got $3"; fi
}
nexctl() { docker exec "$SERVER" nexctl "$@"; }
# token KIND NAME [ARGS...]: prints "ID SECRET"
token() {
  local kind=$1 name=$2 out secret id
  shift 2
  out=$(nexctl token create --kind "$kind" --name "$name" "$@" 2>&1)
  secret=$(grep -oE 'nex[a-z]_[A-Za-z0-9_-]+' <<<"$out" | tail -n 1)
  id=$(grep -oE '\(id [0-9]+\)' <<<"$out" | grep -oE '[0-9]+')
  echo "$id $secret"
}
status() { curl -s -o /dev/null -w '%{http_code}' "$@"; }

cleanup
docker network create "$NET" >/dev/null
docker run -d --name "$SERVER" --network "$NET" --network-alias nex \
  -p "127.0.0.1:$PORT:8080" \
  -e NEX_SERVER_AUTH_BOOTSTRAP_ADMIN_PASSWORD=e2e-admin-password \
  "$IMAGE" >/dev/null
for _ in $(seq 60); do
  [ "$(status "$BASE/readyz")" = 200 ] && break
  sleep 1
done
expect "server ready" 200 "$(status "$BASE/readyz")"

read -r _ BKEY < <(token browser shop --service shop-web --origin http://localhost:3000)
read -r _ RKEY < <(token read e2e-read)
read -r _ IKEY < <(token ingest e2e-ingest)
read -r REVOKED_ID REVOKED < <(token browser revoked --service other-web)

# --- script and CORS ---------------------------------------------------------
expect "script served" 200 "$(status "$BASE/rum/nex-rum.js")"
hdrs=$(curl -s -D - -o /dev/null -X OPTIONS "$BASE/v1/rum" -H 'Origin: http://localhost:3000' \
  -H 'Access-Control-Request-Method: POST' -H 'Access-Control-Request-Headers: content-type')
grep -qi '^access-control-allow-origin: http://localhost:3000' <<<"$hdrs" && pass "preflight allows the page origin" ||
  fail "preflight: $hdrs"

# --- refusals ----------------------------------------------------------------
beacon() { # beacon KEY ORIGIN
  status -X POST "$BASE/v1/rum" -H 'Content-Type: text/plain' -H "Origin: $2" \
    --data "{\"key\":\"$1\",\"events\":[{\"t\":\"error\",\"ts\":$(date +%s)000,\"route\":\"/\",\"kind\":\"Error\",\"msg\":\"curl\"}]}"
}
expect "browser token, listed origin" 202 "$(beacon "$BKEY" http://localhost:3000)"
expect "browser token, other origin" 403 "$(beacon "$BKEY" https://evil.example)"
expect "ingest token on /v1/rum" 401 "$(beacon "$IKEY" http://localhost:3000)"
expect "read token on /v1/rum" 401 "$(beacon "$RKEY" http://localhost:3000)"
expect "no token on /v1/rum" 401 "$(beacon "" http://localhost:3000)"
expect "browser token on the read API" 401 "$(status -H "Authorization: Bearer $BKEY" "$BASE/api/v1/logs")"
expect "browser token on OTLP/HTTP" 401 "$(status -X POST -H "Authorization: Bearer $BKEY" \
  -H 'Content-Type: application/json' --data '{}' "$BASE/v1/logs")"
expect "browser token, before revocation" 202 "$(beacon "$REVOKED" http://localhost:3000)"
nexctl token revoke "$REVOKED_ID" >/dev/null
echo "waiting 35s for the token cache (30s) to drop the revoked token..."
sleep 35
expect "revoked browser token" 401 "$(beacon "$REVOKED" http://localhost:3000)"

# --- a real browser ----------------------------------------------------------
if docker run --rm --network "$NET" --ipc=host -v "$HOST_HERE/rum:/e2e:ro" \
  -e NEX_URL=http://nex:8080 -e NEX_KEY="$BKEY" -e NEX_READ_KEY="$RKEY" \
  "mcr.microsoft.com/playwright:v$PW_VERSION-noble" bash -c "
    set -e
    mkdir -p /tmp/run && cp /e2e/* /tmp/run/ && cd /tmp/run
    npm init -y >/dev/null && npm install --no-audit --no-fund --silent playwright@$PW_VERSION >/dev/null
    node serve.mjs & sleep 1
    node rum.mjs"; then
  pass "browser checks"
else
  fail "browser checks"
fi

# --- what reached the API ----------------------------------------------------
api() { curl -s -H "Authorization: Bearer $RKEY" "$BASE/api/v1/$1"; }
num() { grep -oE "\"$1\":[0-9.]+" | head -n 1 | cut -d: -f2; }
# Page loads come from per-minute RED rollups: wait for the last minute's.
for _ in $(seq 24); do
  browser=$(api 'browser?service=shop-web&from=now-15m')
  loads=$(num loads <<<"$(grep -oE '"totals":\{[^}]*\}' <<<"$browser")")
  [ "${loads:-0}" -ge 2 ] && break
  sleep 5
done
[ "${loads:-0}" -ge 2 ] && pass "page loads and route change recorded ($loads)" || fail "page loads: $browser"
for v in lcp fcp ttfb cls inp; do
  grep -qE "\"$v\":\{[^}]*\"count\":[1-9]" <<<"$browser" && pass "web vital $v recorded" || fail "web vital $v missing"
done
jserr=$(num js_errors <<<"$browser")
[ "${jserr:-0}" -ge 2 ] && pass "JavaScript errors counted ($jserr)" || fail "js_errors: ${jserr:-none}"
logs=$(api 'logs?q=service:shop-web&from=now-15m&limit=100')
for m in "e2e boom" "e2e rejection" "json beacon"; do
  grep -q "$m" <<<"$logs" && pass "error log \"$m\"" || fail "error log \"$m\" missing"
done
traces=$(api 'traces?service=shop-web&from=now-15m&limit=50')
grep -q '/checkout/:id' <<<"$traces" && pass "route change trace /checkout/:id" || fail "no /checkout/:id trace: $traces"
trace_id=$(grep -oE '"trace_id":"[0-9a-f]{32}"' <<<"$traces" | head -n 1 | cut -d'"' -f4)
spans=""
for t in $(grep -oE '"trace_id":"[0-9a-f]{32}"' <<<"$traces" | cut -d'"' -f4); do
  spans+=$(api "traces/$t")
done
grep -q 'GET /api/orders/:id' <<<"$spans" && pass "fetch span with scrubbed URL" || fail "no 'GET /api/orders/:id' span (trace $trace_id)"
grep -q 'secret=x' <<<"$spans$logs" && fail "query string leaked" || pass "query strings not stored"
grep -q '"http.response.status_code":"\?404' <<<"$spans" && pass "404 fetch recorded" || fail "no 404 fetch span"
grep -q 'GET /api/items' <<<"$spans" && pass "XHR span" || fail "no XHR span"
other=$(api 'logs?q=service:other-web&from=now-15m&limit=10')
[ "$(grep -o '"body":' <<<"$other" | wc -l)" -eq 1 ] && pass "revoked token stored nothing after revocation" ||
  fail "revoked token: $other"

echo
if [ "$FAILS" -eq 0 ]; then echo "rum e2e: all checks passed"; else echo "rum e2e: $FAILS check(s) failed"; exit 1; fi
