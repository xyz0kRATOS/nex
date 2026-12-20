#!/usr/bin/env bash
# Kubernetes end to end: builds the images, starts a kind cluster, installs
# nex with the plain manifests and then with the Helm chart, runs a workload
# that logs, crashes, gets OOM-killed and sends OTLP (scripts/e2e/k8s-workload.yaml),
# and checks what reached the server. See README.md.
#
#   scripts/e2e/k8s.sh                  # both installs, cluster deleted at the end
#   MODE=helm KEEP=1 scripts/e2e/k8s.sh # Helm only, keep the cluster
#   SKIP_BUILD=1 scripts/e2e/k8s.sh     # reuse nex-server:e2e, nex-agent:e2e, nex-demo:e2e
set -euo pipefail

# C:/... on Git Bash: paths are passed to Windows programs unconverted (see k).
ROOT=$(cd "$(dirname "$0")/../.." && (pwd -W 2>/dev/null || pwd))
HERE=$ROOT/scripts/e2e
CLUSTER=${CLUSTER:-nex-e2e}
CTX=kind-$CLUSTER
MODE=${MODE:-both}
KIND=${KIND:-kind}
HELM=${HELM:-helm}
PORT=${NEX_E2E_PORT:-18085}
FAILS=0
PF_PID=""

# Git Bash on Windows: keep container paths in arguments as they are.
k() { MSYS_NO_PATHCONV=1 kubectl --context "$CTX" "$@"; }
pass() { echo "PASS $*"; }
fail() { echo "FAIL $*"; FAILS=$((FAILS + 1)); }
stop_pf() { [ -n "$PF_PID" ] && kill "$PF_PID" 2>/dev/null || true; PF_PID=""; }
cleanup() {
  stop_pf
  if [ "${KEEP:-0}" != 1 ]; then "$KIND" delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true; fi
}
trap cleanup EXIT

if [ "${SKIP_BUILD:-0}" != 1 ]; then
  echo "building images..."
  docker build -q -f "$ROOT/deploy/docker/Dockerfile" --target server -t nex-server:e2e "$ROOT" >/dev/null
  docker build -q -f "$ROOT/deploy/docker/Dockerfile" --target agent -t nex-agent:e2e "$ROOT" >/dev/null
  docker build -q -t nex-demo:e2e "$ROOT/demo" >/dev/null
fi
if ! "$KIND" get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  cfg="kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane"
  for _ in $(seq "${WORKERS:-0}"); do cfg+="
  - role: worker"; done
  "$KIND" create cluster --name "$CLUSTER" --wait 120s --config - <<<"$cfg"
fi
NODES=$(k get nodes -o name | wc -l | tr -d ' ')
for i in nex-server:e2e nex-agent:e2e nex-demo:e2e; do "$KIND" load docker-image "$i" --name "$CLUSTER" >/dev/null; done

# nexctl inside the server pod; prints only the secret.
token() { k -n nex exec nex-server-0 -- nexctl token create --kind "$1" --name "$2" 2>/dev/null; }

port_forward() {
  stop_pf
  k -n nex port-forward svc/nex-server "$PORT:8080" >/dev/null 2>&1 &
  PF_PID=$!
  for _ in $(seq 30); do curl -sf "http://127.0.0.1:$PORT/readyz" >/dev/null && return; sleep 1; done
  fail "port-forward to nex-server"
}
api() { curl -s -H "Authorization: Bearer $RKEY" "http://127.0.0.1:$PORT/api/v1/$1" || true; }
# ensure_pf restarts the port-forward if it dropped (call it in this shell,
# not in a pipeline or $(...), so PF_PID stays right).
ensure_pf() { curl -sf "http://127.0.0.1:$PORT/readyz" >/dev/null || port_forward; }
# until_ok DESC SECONDS CMD...: retries CMD until it succeeds.
until_ok() {
  local desc=$1 secs=$2
  shift 2
  for _ in $(seq "$secs"); do
    ensure_pf
    if "$@" >/dev/null 2>&1; then pass "$desc"; return; fi
    sleep 1
  done
  fail "$desc"
}
has() { # has PATH PATTERN (output captured first: grep -q would cut curl off)
  local out
  out=$(api "$1")
  grep -q "$2" <<<"$out"
}
static_pods_named() {
  local out
  out=$(api services)
  grep -qE '"name":"(etcd|kube-apiserver|kube-controller-manager|kube-scheduler)"' <<<"$out"
}

checks() { # checks LABEL
  local label=$1
  echo "--- checks ($label)"
  k -n nex rollout status ds/nex-agent --timeout=180s >/dev/null && pass "agent DaemonSet ready" || fail "agent DaemonSet not ready"
  # A fresh workload: crash loops restart quickly (no long back-off yet).
  k delete namespace shop --wait=true >/dev/null 2>&1 || true
  k apply -f "$HERE/k8s-workload.yaml" >/dev/null
  port_forward
  [ "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/")" = 200 ] && pass "dashboard reachable" || fail "dashboard"
  until_ok "crasher logs with container.name ns/pod/container" 120 has 'logs?q=container:shop/crasher-*/main&limit=5' '"container_name":"shop/crasher-'
  until_ok "JSON log parsed as ERROR" 120 has 'logs?q=service:crasher%20level:error&limit=5' 'fatal: giving up'
  until_ok "BackOff cluster event" 180 has 'logs?q=attr.k8s.event.reason:BackOff&limit=5' '"k8s.event.reason":"BackOff"'
  until_ok "OOMKilled container event" 180 has 'events?service=oom&limit=20' 'OOMKilled'
  until_ok "container crash event" 120 has 'events?service=crasher&limit=20' 'exited with code 3'
  until_ok "OTLP traces from the demo via the node-local agent" 120 has 'traces?service=gateway&limit=5' '"trace_id"'
  until_ok "static pods (control plane) named without the node suffix" 180 static_pods_named
  if [ "$label" = helm ]; then # kubelet certificates are self-signed on kind
    until_ok "kubelet container metrics" 120 has 'metrics/query?name=container.memory.usage&container=shop/*&from=now-10m' '"container":"shop/'
  fi
  local agent_log
  agent_log=$(k -n nex logs -l app.kubernetes.io/name=nex-agent --tail=-1)
  if grep -qiE 'forbidden|" 403|status 403' <<<"$agent_log"; then fail "agent RBAC errors: $(grep -iE 'forbidden|403' <<<"$agent_log" | head -n 3)"; else pass "no RBAC errors in the agent log"; fi
  local leaders
  leaders=$(k -n nex logs -l app.kubernetes.io/name=nex-agent --tail=-1 --prefix | grep -c '"became leader"' || true)
  [ "$leaders" = 1 ] && pass "one agent of $NODES elected for cluster events" || fail "$leaders agents became leader"
  [ "$(k -n nex get ds nex-agent -o jsonpath='{.status.numberReady}')" = "$NODES" ] && pass "an agent on each of the $NODES nodes" ||
    fail "agents ready: $(k -n nex get ds nex-agent -o jsonpath='{.status.numberReady}')/$NODES"
  # Each event (uid, count) is shipped once, however many agents run.
  local out evs
  ensure_pf
  out=$(api 'logs?q=attr.k8s.event.reason:BackOff&limit=200')
  # Each record's k8s.event.* attributes (count, absent on an event's first
  # occurrence, through uid; [^}] stops before k8s.object.field_path's braces).
  evs=$(grep -oE '"attributes":\{"k8s\.event\.[^}]*"k8s\.event\.uid":"[^"]+"' <<<"$out" || true)
  if [ -z "$evs" ]; then
    fail "no BackOff events to check for duplicates: ${out:0:300}"
  elif [ "$(sort <<<"$evs" | uniq -d | wc -l | tr -d ' ')" = 0 ]; then
    pass "cluster events not duplicated ($(wc -l <<<"$evs" | tr -d ' ') checked)"
  else
    fail "duplicate cluster events: $(sort <<<"$evs" | uniq -d | head -n 2)"
  fi

  # Restarts: data and tokens survive on the PVC; the agent resumes.
  local before after
  ensure_pf
  before=$(api 'logs/count?q=service:crasher&from=now-1h&step=1h' | grep -oE ',[0-9]+\]' | tr -d ',]' | awk '{s+=$1} END {print s+0}')
  stop_pf
  k -n nex delete pod nex-server-0 --wait=true >/dev/null
  k -n nex delete pod -l app.kubernetes.io/name=nex-agent --wait=true >/dev/null
  k -n nex wait --for=condition=Ready pod/nex-server-0 --timeout=180s >/dev/null
  k -n nex rollout status ds/nex-agent --timeout=180s >/dev/null
  port_forward
  after=$(api 'logs/count?q=service:crasher&from=now-1h&step=1h' | grep -oE ',[0-9]+\]' | tr -d ',]' | awk '{s+=$1} END {print s+0}')
  [ "${after:-0}" -ge "${before:-1}" ] && [ "${before:-0}" -gt 0 ] && pass "data survives restarts ($before -> $after logs)" ||
    fail "data after restart: $before -> $after"
  [ "$(k -n nex get pod nex-server-0 -o jsonpath='{.status.containerStatuses[0].restartCount}')" = 0 ] && pass "server probes pass" || fail "server restarted"
  stop_pf
}

install_manifests() {
  echo "=== plain manifests"
  k apply -f "$ROOT/deploy/kubernetes/namespace.yaml" >/dev/null
  k -n nex create secret generic nex-server --from-literal=admin-password='e2e-admin-password'
  k apply -k "$HERE/k8s-overlay" >/dev/null
  k -n nex rollout status sts/nex-server --timeout=180s >/dev/null
  k -n nex create secret generic nex-agent-token --from-literal=token="$(token ingest k8s-agents)"
  RKEY=$(token read e2e)
}

install_helm() {
  echo "=== helm chart"
  "$HELM" --kube-context "$CTX" install nex "$ROOT/deploy/helm/nex" --namespace nex --create-namespace \
    --set server.image.repository=nex-server --set server.image.tag=e2e \
    --set agent.image.repository=nex-agent --set agent.image.tag=e2e \
    --set server.adminPassword=e2e-admin-password --set server.persistence.size=1Gi \
    --set agent.kubernetes.kubeletInsecureSkipVerify=true >/dev/null
  k -n nex rollout status sts/nex-server --timeout=180s >/dev/null
  k -n nex create secret generic nex-agent-token --from-literal=token="$(token ingest k8s-agents)"
  RKEY=$(token read e2e)
}

uninstall() {
  if [ "$1" = helm ]; then "$HELM" --kube-context "$CTX" uninstall nex -n nex >/dev/null; else k delete -k "$HERE/k8s-overlay" --wait=true >/dev/null; fi
  k delete namespace nex --wait=true >/dev/null 2>&1 || true
}

# Leftovers from a run with KEEP=1.
"$HELM" --kube-context "$CTX" uninstall nex -n nex >/dev/null 2>&1 || true
k delete namespace nex --wait=true >/dev/null 2>&1 || true
k delete clusterrole,clusterrolebinding nex-agent >/dev/null 2>&1 || true

if [ "$MODE" = both ] || [ "$MODE" = manifests ]; then install_manifests; checks manifests; uninstall manifests; fi
if [ "$MODE" = both ] || [ "$MODE" = helm ]; then install_helm; checks helm; fi

echo
if [ "$FAILS" -eq 0 ]; then echo "k8s e2e: all checks passed"; else echo "k8s e2e: $FAILS check(s) failed"; exit 1; fi
