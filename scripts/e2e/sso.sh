#!/usr/bin/env bash
# Single sign-on and alert notifications end to end, against real software:
# Keycloak (OIDC, HTTPS with a private CA), Mailpit (SMTP) and a webhook
# receiver, with nex-server in Docker and headless Chromium (the Playwright
# image) driving the dashboard. See README.md.
#
#   scripts/e2e/sso.sh              # uses image nex-server:e2e (build it first)
#   NEX_SERVER_IMAGE=... KEEP=1 scripts/e2e/sso.sh
set -euo pipefail
# Git Bash on Windows: keep container paths in docker arguments as they are.
docker() { MSYS_NO_PATHCONV=1 command docker "$@"; }

HERE=$(cd "$(dirname "$0")" && pwd)
hostpath() { (cd "$1" && (pwd -W 2>/dev/null || pwd)); } # docker -v path (C:/... on Windows)
IMAGE=${NEX_SERVER_IMAGE:-nex-server:e2e}
KC_IMAGE=${KEYCLOAK_IMAGE:-quay.io/keycloak/keycloak:26.0}
MAILPIT_IMAGE=${MAILPIT_IMAGE:-axllent/mailpit:v1.35.1}
NODE_IMAGE=${NODE_IMAGE:-node:22-alpine}
PW_VERSION=${PLAYWRIGHT_VERSION:-1.49.1}
P=${PREFIX:-nexsso}
PORT_BASE=${PORT_BASE:-28000}
NEX_PORT=$((PORT_BASE + 80)) KC_PORT=$((PORT_BASE + 443)) MAIL_PORT=$((PORT_BASE + 25)) HOOK_PORT=$((PORT_BASE + 90))
NET=$P-net
NEX=$P-server KC=$P-keycloak MAIL=$P-mailpit HOOK=$P-hook BROWSER=$P-browser
DATA=$P-data
BASE=http://127.0.0.1:$NEX_PORT
# Inside the Docker network every container (nex, Chromium) uses the same
# names, so the issuer and redirect URLs are identical for the browser and
# for nex. The names are network aliases; nothing is added to /etc/hosts.
NEX_URL=http://nex.$P.test:8080
ISSUER=https://kc.$P.test:8443/realms/nexsso
CLIENT_SECRET=nexsso-client-secret
HOOK_SECRET=nexsso-hook-secret
ADMIN_PW=e2e-admin-password
KEEP=${KEEP:-0}
FAILS=0

WORK=$(mktemp -d)
cleanup() {
  if [ "$KEEP" = 1 ]; then
    echo "KEEP=1: leaving $NEX $KC $MAIL $HOOK $BROWSER running (network $NET, volume $DATA)"
    return
  fi
  docker rm -f "$NEX" "$KC" "$MAIL" "$HOOK" "$BROWSER" >/dev/null 2>&1 || true
  docker volume rm "$DATA" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT
pass() { echo "PASS $*"; }
fail() { echo "FAIL $*"; FAILS=$((FAILS + 1)); }
expect() { # expect NAME WANT GOT
  if [ "$2" = "$3" ]; then pass "$1 ($3)"; else fail "$1: want $2, got $3"; fi
}
status() { curl -s -o /dev/null -w '%{http_code}' "$@"; }
wait_for() { # wait_for SECONDS URL [CURL ARGS...]
  local n=$1 url=$2
  shift 2
  for _ in $(seq "$n"); do
    [ "$(status "$@" "$url")" = 200 ] && return 0
    sleep 1
  done
  return 1
}

# --- a private CA for Keycloak's and Mailpit's TLS ----------------------------
# Real providers use public certificates; this checks the documented way to
# trust a private CA (SSL_CERT_FILE) at the same time.
certs() {
  local d=$WORK/certs
  mkdir -p "$d"
  (
    cd "$d"
    export MSYS_NO_PATHCONV=1
    openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=nexsso e2e CA" \
      -keyout ca.key -out ca.pem -addext "basicConstraints=critical,CA:TRUE" \
      -addext "keyUsage=critical,keyCertSign,cRLSign" 2>/dev/null
    openssl req -newkey rsa:2048 -nodes -subj "/CN=kc.$P.test" -keyout tls.key -out tls.csr 2>/dev/null
    printf 'subjectAltName=DNS:kc.%s.test,DNS:mail.%s.test\nextendedKeyUsage=serverAuth\n' "$P" "$P" >ext.cnf
    openssl x509 -req -in tls.csr -CA ca.pem -CAkey ca.key -CAcreateserial -days 2 -extfile ext.cnf -out tls.pem 2>/dev/null
    chmod 644 ./*
  )
}

nex_config() { # nex_config EXTRA_OIDC_YAML: writes $WORK/nex/nex.yaml
  mkdir -p "$WORK/nex"
  cat >"$WORK/nex/nex.yaml" <<EOF
server:
  http:
    public_url: $NEX_URL
  auth:
    oidc:
      enabled: true
      issuer: $ISSUER
      client_id: nex
      display_name: Keycloak
      allowed_email_domains: [example.com]
      admin_groups: [nex-admins]
$1
  alerts:
    eval_interval: 10s
    notify_timeout: 5s
EOF
}

start_nex() { # start_nex [docker run args...]
  docker rm -f "$NEX" >/dev/null 2>&1 || true
  docker run -d --name "$NEX" --network "$NET" --network-alias "nex.$P.test" \
    -p "127.0.0.1:$NEX_PORT:8080" -v "$DATA:/var/lib/nex" \
    -v "$(hostpath "$WORK/nex"):/etc/nex:ro" -v "$(hostpath "$WORK/certs"):/certs:ro" \
    -e SSL_CERT_FILE=/certs/ca.pem -e NEX_OIDC_CLIENT_SECRET=$CLIENT_SECRET \
    -e "NEX_SERVER_AUTH_BOOTSTRAP_ADMIN_PASSWORD=$ADMIN_PW" "$@" "$IMAGE" >/dev/null
  wait_for 60 "$BASE/readyz" || { docker logs "$NEX" | tail -20; return 1; }
}

infra() {
  docker rm -f "$NEX" "$KC" "$MAIL" "$HOOK" "$BROWSER" >/dev/null 2>&1 || true
  docker volume rm "$DATA" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
  docker network create "$NET" >/dev/null
  docker volume create "$DATA" >/dev/null
  certs
  docker run -d --name "$KC" --network "$NET" --network-alias "kc.$P.test" \
    -p "127.0.0.1:$KC_PORT:8443" \
    -v "$(hostpath "$WORK/certs"):/certs:ro" -v "$(hostpath "$HERE/sso"):/opt/keycloak/data/import:ro" \
    -e KC_BOOTSTRAP_ADMIN_USERNAME=admin -e KC_BOOTSTRAP_ADMIN_PASSWORD=admin \
    "$KC_IMAGE" start-dev --import-realm --hostname "https://kc.$P.test:8443" \
    --https-port 8443 --https-certificate-file /certs/tls.pem --https-certificate-key-file /certs/tls.key \
    >/dev/null
  docker run -d --name "$MAIL" --network "$NET" --network-alias "mail.$P.test" \
    -p "127.0.0.1:$MAIL_PORT:8025" -v "$(hostpath "$WORK/certs"):/certs:ro" \
    -e MP_SMTP_TLS_CERT=/certs/tls.pem -e MP_SMTP_TLS_KEY=/certs/tls.key -e MP_SMTP_AUTH_ACCEPT_ANY=1 \
    -e MP_SMTP_AUTH_ALLOW_INSECURE=1 \
    "$MAILPIT_IMAGE" >/dev/null
  docker run -d --name "$HOOK" --network "$NET" --network-alias "hook.$P.test" \
    -p "127.0.0.1:$HOOK_PORT:9000" -v "$(hostpath "$HERE/sso"):/app:ro" -e HOOK_SECRET=$HOOK_SECRET \
    "$NODE_IMAGE" node /app/hook.mjs >/dev/null
  local disc="https://kc.$P.test:$KC_PORT/realms/nexsso/.well-known/openid-configuration"
  wait_for 180 "$disc" --ssl-no-revoke --cacert "$WORK/certs/ca.pem" --resolve "kc.$P.test:$KC_PORT:127.0.0.1" ||
    { docker logs "$KC" | tail -30; return 1; }
  pass "keycloak up with realm nexsso"
}

# A long-lived Playwright container: the package is installed once.
browser_start() {
  docker rm -f "$BROWSER" >/dev/null 2>&1 || true
  docker run -d --name "$BROWSER" --network "$NET" --ipc=host -v "$(hostpath "$HERE/sso"):/e2e:ro" \
    -e NEX_URL=$NEX_URL -e ISSUER=$ISSUER "mcr.microsoft.com/playwright:v$PW_VERSION-noble" sleep infinity >/dev/null
  docker exec "$BROWSER" bash -c "mkdir -p /tmp/run && cd /tmp/run && npm init -y >/dev/null &&
    npm install --no-audit --no-fund --silent playwright@$PW_VERSION >/dev/null"
}
# browse SCENARIO runs one scenario of sso/sso.mjs. SSO callbacks share the
# login rate limit (10 a minute per client address, and every browser
# request comes from the one Playwright container), so nex is restarted
# first to start each scenario with a fresh budget (the limiter is in memory).
browse() {
  docker restart "$NEX" >/dev/null
  wait_for 60 "$BASE/readyz"
  docker exec "$BROWSER" bash -c "cp /e2e/*.mjs /tmp/run/ && cd /tmp/run && node sso.mjs $1" | tee "$WORK/browse.out" || true
  local n
  n=$(grep -c '^FAIL' "$WORK/browse.out" || true)
  FAILS=$((FAILS + n))
}
# kcadm runs Keycloak's admin CLI inside its container.
kcadm() { docker exec "$KC" /opt/keycloak/bin/kcadm.sh "$@" --config /tmp/kcadm.config; }
# nex_login EMAIL PASSWORD JAR: password sign-in, prints the status.
nex_login() {
  status -c "$3" -X POST "$BASE/api/v1/auth/login" -H 'Content-Type: application/json' \
    --data "{\"email\":\"$1\",\"password\":\"$2\"}"
}
nexctl() { docker exec "$NEX" nexctl "$@"; }

infra
nex_config ""
start_nex
pass "nex up"
if [ "${INFRA_ONLY:-0}" = 1 ]; then KEEP=1; exit 0; fi
browser_start
kcadm config credentials --server http://localhost:8080 --realm master --user admin --password admin >/dev/null 2>&1
ADMIN_JAR=$WORK/admin.jar

sso_checks() {
  # --- SSO ---------------------------------------------------------------------
  prov=$(curl -s "$BASE/api/v1/auth/providers")
  expect "providers endpoint" '{"password":true,"oidc":{"name":"Keycloak","login_url":"/api/v1/auth/oidc/login"}}' "$prov"
  browse main
  browse viewer
  browse refused
  expect "bootstrap admin password sign-in still works" 200 "$(nex_login admin@localhost "$ADMIN_PW" "$ADMIN_JAR")"
  users=$(curl -s -b "$ADMIN_JAR" "$BASE/api/v1/admin/users")
  for e in alice@example.com bob@example.com; do
    grep -q "\"$e\"" <<<"$users" && pass "account $e listed" || fail "account $e missing: $users"
  done
  for e in carol@example.com dave@other.test; do
    grep -q "\"$e\"" <<<"$users" && fail "refused identity $e got an account" || pass "no account for $e"
  done
  # An SSO-only account has no password.
  expect "SSO account can't use password sign-in" 401 "$(nex_login alice@example.com '' "$WORK/x.jar")"

  # Demotion: alice leaves nex-admins at Keycloak.
  uid=$(kcadm get users -r nexsso -q username=alice --fields id --format csv --noquotes | tail -n 1)
  gid=$(kcadm get groups -r nexsso -q search=nex-admins --fields id --format csv --noquotes | tail -n 1)
  kcadm delete "users/$uid/groups/$gid" -r nexsso
  browse demoted
  kcadm update "users/$uid/groups/$gid" -r nexsso -s realm=nexsso -s userId="$uid" -s groupId="$gid" -n

  # Audit log: SSO successes and failures, with reasons.
  audit=$(curl -s -b "$ADMIN_JAR" "$BASE/api/v1/admin/audit?action=auth.login&limit=200")
  grep -qE '"actor_kind":"user","actor_id":[0-9]+,"actor":"alice@example.com",[^}]*"details":\{"method":"oidc"\}' <<<"$audit" &&
    pass "audit: alice's SSO sign-in" || fail "audit: no SSO success for alice"
  for r in "carol@example.com is not verified" 'email domain \\"other.test\\" is not allowed' "state mismatch\|missing flow cookie"; do
    grep -q "$r" <<<"$audit" && pass "audit: failure reason '$r'" || fail "audit: reason '$r' missing"
  done
  grep -q '"method":"oidc"' <<<"$audit" && pass "audit: method oidc recorded" || fail "audit: method missing"
  docker logs "$NEX" 2>&1 | grep -q 'sso sign-in failed' && pass "server log: sso sign-in failed" ||
    fail "server log has no 'sso sign-in failed'"

  # --- Entra-style claims (docs/sso.md, Microsoft Entra ID) ----------------------
  nex_config "      email_claim: preferred_username"$'\n'"      require_email_verified: false"
  start_nex
  browse entra
  nex_config "      email_claim: preferred_username"
  start_nex
  browse entraStrict

  # --- password_login: false and break glass ------------------------------------
  nex_config "      password_login: false"
  start_nex
  expect "providers: password off" '{"password":false,"oidc":{"name":"Keycloak","login_url":"/api/v1/auth/oidc/login"}}' \
    "$(curl -s "$BASE/api/v1/auth/providers")"
  expect "password sign-in refused (403)" 403 "$(nex_login admin@localhost "$ADMIN_PW" "$WORK/x.jar")"
  browse nopassword
  # Break glass (docs/sso.md): the environment re-enables password sign-in.
  start_nex -e NEX_SERVER_AUTH_OIDC_PASSWORD_LOGIN=true
  expect "break glass: password sign-in back" 200 "$(nex_login admin@localhost "$ADMIN_PW" "$WORK/x.jar")"
  nexctl user passwd --email admin@localhost --password "a new break-glass password" >/dev/null 2>&1
  expect "break glass: nexctl user passwd" 200 "$(nex_login admin@localhost "a new break-glass password" "$WORK/x.jar")"
  nexctl user create --email ops@example.com --role admin --password "ops break-glass password" >/dev/null 2>&1
  expect "break glass: nexctl user create" 200 "$(nex_login ops@example.com "ops break-glass password" "$WORK/x.jar")"
  ADMIN_PW="a new break-glass password"
}

notify_checks() {
  # --- notifications -------------------------------------------------------------
  nex_config ""
  start_nex
  expect "admin session" 200 "$(nex_login admin@localhost "$ADMIN_PW" "$ADMIN_JAR")"
  napi() { # napi METHOD PATH [JSON]
    curl -s -b "$ADMIN_JAR" -X "$1" -H 'Content-Type: application/json' ${3:+--data "$3"} "$BASE/api/v1$2"
  }
  hook() { curl -s ${2:+-X "$2"} ${3:+-H 'Content-Type: application/json' --data "$3"} "http://127.0.0.1:$HOOK_PORT$1"; }
  mails() { curl -s "http://127.0.0.1:$MAIL_PORT/api/v1/messages?limit=200"; }
  jqn() { docker exec -i "$HOOK" node -e "let s='';process.stdin.on('data',d=>s+=d).on('end',()=>{const x=JSON.parse(s);console.log(($1)(x))})"; }
  hook /records DELETE >/dev/null
  curl -s -X DELETE "http://127.0.0.1:$MAIL_PORT/api/v1/messages" >/dev/null
  H=http://hook.$P.test:9000
  for ch in \
    '{"name":"mail","type":"email","smtp_host":"mail.'$P'.test","smtp_port":1025,"smtp_tls":"starttls","username":"nex","password":"smtp-password","from":"nex alerts <nex@example.com>","to":["oncall@example.com"]}' \
    '{"name":"mail-plain","type":"email","smtp_host":"mail.'$P'.test","smtp_port":1025,"smtp_tls":"none","from":"nex@example.com","to":["plain@example.com"]}' \
    '{"name":"mail-insecure","type":"email","smtp_host":"mail.'$P'.test","smtp_port":1025,"smtp_tls":"none","username":"nex","password":"smtp-password","from":"nex@example.com","to":["x@example.com"]}' \
    '{"name":"hook","type":"webhook","url":"'$H'/hook","secret":"'$HOOK_SECRET'"}' \
    '{"name":"slack","type":"slack","url":"'$H'/slack"}' \
    '{"name":"flaky","type":"webhook","url":"'$H'/flaky"}' \
    '{"name":"bad","type":"webhook","url":"'$H'/bad"}' \
    '{"name":"redir","type":"webhook","url":"'$H'/redirect"}'; do
    name=$(grep -oE '"name":"[a-z-]+"' <<<"$ch" | head -n 1 | cut -d'"' -f4)
    out=$(napi POST /alerts/channels "$ch")
    grep -q '"source":"api"' <<<"$out" && pass "channel $name created" || fail "channel $name: $out"
  done
  grep -q 'smtp-password\|'$HOOK_SECRET <<<"$(napi GET /alerts/channels)" && fail "channel secrets returned by the API" ||
    pass "channel secrets redacted in the API"

  # Test sends (the dashboard's Test button calls the same endpoint).
  for ok in mail mail-plain hook slack flaky; do
    expect "test send $ok" '{"ok":true}' "$(napi POST "/alerts/channels/$ok/test")"
  done
  for bad in bad redir mail-insecure; do
    out=$(napi POST "/alerts/channels/$bad/test")
    grep -q '"ok":false' <<<"$out" && pass "test send $bad reports failure: $out" || fail "test send $bad: $out"
  done
  # The same from the dashboard's Test buttons.
  docker exec -e ADMIN_PASSWORD="$ADMIN_PW" "$BROWSER" bash -c "cp /e2e/*.mjs /tmp/run/ && cd /tmp/run && node sso.mjs testButtons" |
    tee "$WORK/browse.out" || true
  FAILS=$((FAILS + $(grep -c '^FAIL' "$WORK/browse.out" || true)))
  recs=$(hook /records)
  expect "webhook tests (API, Test button): signatures verify" ok,ok "$(jqn 'r=>r.filter(x=>x.path=="/hook").map(x=>x.signature).join()' <<<"$recs")"
  expect "webhook test: event header" test.firing "$(jqn 'r=>r.find(x=>x.path=="/hook").headers["x-nex-event"]' <<<"$recs")"
  expect "webhook test: link" "$NEX_URL/alerts" "$(jqn 'r=>r.find(x=>x.path=="/hook").body.url' <<<"$recs")"
  expect "slack test: title" "[TEST] Test notification from nex" "$(jqn 'r=>r.find(x=>x.path=="/slack").body.attachments[0].title' <<<"$recs")"
  expect "redirect not followed" "POST /redirect" "$(jqn 'r=>r.filter(x=>x.path=="/redirect"||x.method=="GET").map(x=>x.method+" "+x.path).join()' <<<"$recs")"
  expect "test emails delivered (starttls and plain)" 2 "$(mails | jqn 'm=>m.messages.length')"
  mid=$(mails | jqn 'm=>m.messages.find(x=>x.To[0].Address=="oncall@example.com").ID')
  msg=$(curl -s "http://127.0.0.1:$MAIL_PORT/api/v1/message/$mid")
  expect "email subject" "[nex] [TEST] Test notification from nex" "$(jqn 'm=>m.Subject' <<<"$msg")"
  expect "email from" "nex alerts <nex@example.com>" "$(jqn 'm=>m.From.Name+" <"+m.From.Address+">"' <<<"$msg")"
  grep -q "Open in nex: $NEX_URL/alerts" <<<"$msg" && pass "email links to the dashboard" || fail "email link: $msg"

  # A log rule fires and resolves.
  read -r IKEY < <(nexctl token create --kind ingest --name e2e 2>&1 | grep -oE 'nexi_[A-Za-z0-9_-]+' | tail -n 1)
  send_logs() { # send_logs SERVICE MESSAGE
    local now
    now=$(date +%s)000000000
    curl -s -o /dev/null -w '%{http_code}' -X POST "$BASE/v1/logs" -H "Authorization: Bearer $IKEY" \
      -H 'Content-Type: application/json' --data '{"resourceLogs":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"'"$1"'"}}]},"scopeLogs":[{"logRecords":[{"timeUnixNano":"'"$now"'","severityText":"ERROR","severityNumber":17,"body":{"stringValue":"'"$2"'"}}]}]}]}'
  }
  hook /records DELETE >/dev/null
  curl -s -X DELETE "http://127.0.0.1:$MAIL_PORT/api/v1/messages" >/dev/null
  hook /control POST '{"fail":2}' >/dev/null
  rule=$(napi POST /alerts/rules '{"name":"checkout errors","description":"Payments are failing","kind":"log","query":"service:e2e-shop level:error","op":">","threshold":0,"window":"1m","for":"0s","severity":"critical","channels":["mail","hook","slack","flaky","bad","redir"]}')
  rid=$(grep -oE '"id":[0-9]+' <<<"$rule" | head -n 1 | cut -d: -f2 || true)
  [ -n "$rid" ] && pass "rule created ($rid)" || fail "rule: $rule"
  noisy=$(napi POST /alerts/rules '{"name":"noisy errors","kind":"log","query":"service:e2e-noisy level:error","op":">","threshold":0,"window":"1m","for":"0s","severity":"warning","channels":["hook","mail"]}')
  nid=$(grep -oE '"id":[0-9]+' <<<"$noisy" | head -n 1 | cut -d: -f2 || true)
  start=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  end=$(date -u -d '+1 hour' +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -v+1H +%Y-%m-%dT%H:%M:%SZ)
  sil=$(napi POST /alerts/silences '{"comment":"e2e maintenance","name":"noisy*","starts_at":"'"$start"'","ends_at":"'"$end"'"}')
  grep -q '"id"' <<<"$sil" && pass "silence created" || fail "silence: $sil"
  expect "ingest error logs" 200 "$(send_logs e2e-shop 'payment declined: card expired')"
  send_logs e2e-noisy 'noisy failure' >/dev/null
  hook_has() { jqn "r=>r.filter(x=>x.path==\"$1\" && x.status==200 && (x.body.state||(x.body.attachments&&x.body.attachments[0].title)||'').toString().toLowerCase().includes(\"$2\")).length" <<<"$(hook /records)"; }
  for _ in $(seq 60); do [ "$(hook_has /hook firing)" -ge 1 ] && break; sleep 2; done
  expect "webhook: rule fired" 1 "$(hook_has /hook firing)"
  echo "waiting up to 3 minutes for the 1m window to empty and the rule to resolve..."
  for _ in $(seq 90); do [ "$(hook_has /hook resolved)" -ge 1 ] && break; sleep 2; done
  expect "webhook: rule resolved" 1 "$(hook_has /hook resolved)"
  sleep 3
  recs=$(hook /records)
  echo "$recs" >"$WORK/records.json"
  hooks() { jqn "r=>{const h=r.filter(x=>x.path==\"/hook\");return ($1)(h)}" <<<"$recs"; }
  expect "webhook: firing and resolved share a key" "rule:$rid:,rule:$rid:" "$(hooks 'h=>h.map(x=>x.body.key).join()')"
  expect "webhook: signatures verify" "ok,ok" "$(hooks 'h=>h.map(x=>x.signature).join()')"
  expect "webhook: X-Nex-Event" "rule.firing,rule.resolved" "$(hooks 'h=>h.map(x=>x.headers["x-nex-event"]).join()')"
  expect "webhook: body" "1 rule critical checkout errors Payments are failing $NEX_URL/alerts" \
    "$(hooks 'h=>{const b=h[0].body;return [b.version,b.kind,b.severity,b.title,b.summary,b.url].join(" ")}')"
  expect "webhook: condition field" "count of logs matching \"service:e2e-shop level:error\" > 0 over 1m" \
    "$(hooks 'h=>(h[0].body.fields.find(f=>f.name=="Condition")||{}).value')"
  grep -q 'noisy' <<<"$recs" && fail "silenced rule reached the webhook" || pass "silence: nothing sent for noisy errors"
  expect "slack: firing then resolved" "[FIRING] checkout errors,[RESOLVED] checkout errors" \
    "$(jqn 'r=>r.filter(x=>x.path=="/slack").map(x=>x.body.attachments[0].title).join()' <<<"$recs")"
  expect "slack: title links to the dashboard" "$NEX_URL/alerts" \
    "$(jqn 'r=>r.find(x=>x.path=="/slack").body.attachments[0].title_link' <<<"$recs")"
  expect "retries: /flaky got 503, 503, 200 then the resolution" "503,503,200,200" \
    "$(jqn 'r=>r.filter(x=>x.path=="/flaky").map(x=>x.status).join()' <<<"$recs")"
  gaps=$(jqn 'r=>{const f=r.filter(x=>x.path=="/flaky");return [f[1].at-f[0].at,f[2].at-f[1].at].map(g=>Math.round(g/1000)).join()}' <<<"$recs")
  [[ "$gaps" =~ ^(4|5|6),(29|30|31|32)$ ]] && pass "retry backoff 5s then 30s ($gaps)" || fail "retry backoff: $gaps"
  expect "4xx not retried" 2 "$(jqn 'r=>r.filter(x=>x.path=="/bad").length' <<<"$recs")"
  expect "redirect not followed by rules" "POST /redirect,POST /redirect" \
    "$(jqn 'r=>r.filter(x=>x.path=="/redirect"||x.method=="GET").map(x=>x.method+" "+x.path).join()' <<<"$recs")"
  expect "emails: firing and resolved" "[nex] [FIRING] checkout errors,[nex] [RESOLVED] checkout errors" \
    "$(mails | jqn 'm=>m.messages.map(x=>x.Subject).sort().join()')"
  log=$(napi GET '/alerts/notifications?limit=200')
  echo "$log" >"$WORK/notifications.json"
  nlog() { jqn "x=>x.notifications.filter(n=>n.key.startsWith(\"rule:$1:\")).map(n=>n.channel+\"/\"+n.state+\"/\"+n.status).sort().join()" <<<"$log"; }
  expect "notification log: checkout errors" \
    "bad/firing/failed,bad/resolved/failed,flaky/firing/sent,flaky/resolved/sent,hook/firing/sent,hook/resolved/sent,mail/firing/sent,mail/resolved/sent,redir/firing/failed,redir/resolved/failed,slack/firing/sent,slack/resolved/sent" \
    "$(nlog "$rid")"
  expect "notification log: noisy errors silenced" \
    "hook/firing/silenced,hook/resolved/silenced,mail/firing/silenced,mail/resolved/silenced" "$(nlog "$nid")"

  # An uptime check that fails links to its page.
  hook /records DELETE >/dev/null
  chk=$(napi POST /uptime/checks '{"name":"e2e api","type":"http","target":"'$H'/bad","interval":"30s","failure_threshold":1,"channels":["hook"]}')
  cid=$(grep -oE '"id":[0-9]+' <<<"$chk" | head -n 1 | cut -d: -f2 || true)
  [ -n "$cid" ] && pass "uptime check created ($cid)" || fail "uptime check: $chk"
  for _ in $(seq 45); do [ "$(hook_has /hook firing)" -ge 1 ] && break; sleep 2; done
  recs=$(hook /records)
  expect "uptime: down notification" "uptime e2e api is down $NEX_URL/uptime?check=$cid ok" \
    "$(hooks 'h=>{const b=(h[0]||{}).body||{};return [b.kind,b.title,b.url,h[0]&&h[0].signature].join(" ")}')"
}

case "${ONLY:-all}" in
sso) sso_checks ;;
notify) notify_checks ;;
*) sso_checks; notify_checks ;;
esac

echo
if [ "$FAILS" -eq 0 ]; then echo "sso e2e: all checks passed"; else echo "sso e2e: $FAILS check(s) failed"; exit 1; fi
