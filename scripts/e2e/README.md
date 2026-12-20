# End-to-end checks

Manual checks against real environments. They are not run in CI: they need
Docker, pull images and take minutes. Run them from the repository root in
bash (Linux, macOS, or Git Bash on Windows). Each prints `PASS`/`FAIL` lines
and exits non-zero if anything failed.

## Kubernetes: `k8s.sh`

Builds `nex-server:e2e`, `nex-agent:e2e` and `nex-demo:e2e`, creates a kind
cluster (`nex-e2e`), loads the images and runs
[`k8s-workload.yaml`](k8s-workload.yaml): a Deployment that logs and exits
(CrashLoopBackOff), a pod that is OOM-killed, and the demo shop
(gateway → checkout → payments with a load generator) sending OTLP to the
node-local agent Service. It then installs nex twice, following
[docs/kubernetes.md](../../docs/kubernetes.md):

1. the plain manifests ([`k8s-overlay`](k8s-overlay) only swaps in the local
   images), admin password and agent token Secrets created as documented;
2. the Helm chart (`agent.kubernetes.kubeletInsecureSkipVerify=true`, as kind's
   kubelet serves a self-signed certificate).

and checks, through a port-forward and a read token: pod logs with
`container.name` = `<namespace>/<pod>/<container>`, JSON log parsing,
`BackOff` cluster events, OOMKilled and crash events, demo traces via OTLP,
kubelet metrics (Helm run), no RBAC errors in the agent log, leader election,
and that data survives deleting the server and agent pods.

| Variable | Default | |
|---|---|---|
| `MODE` | `both` | `manifests`, `helm` or `both` |
| `KEEP` | `0` | `1` keeps the cluster (otherwise it is deleted) |
| `SKIP_BUILD` | `0` | `1` reuses the `:e2e` images |
| `KIND`, `HELM` | `kind`, `helm` | Binaries (`go install sigs.k8s.io/kind@latest`, `go install helm.sh/helm/v3/cmd/helm@latest`) |
| `CLUSTER` | `nex-e2e` | kind cluster name; only its context (`kind-nex-e2e`) is used |
| `WORKERS` | `0` | Worker nodes when creating the cluster (leader election across agents, node-local OTLP) |

With `KEEP=1` and a second run on the same cluster, agents resume from the
spool and checkpoints left in each node's `/var/lib/nex-agent` (see
[Uninstall](../../docs/kubernetes.md#uninstall)): data from the previous run
is shipped to the new server.

## Browser monitoring: `rum.sh`

Runs `nex-server:e2e` in Docker (build it first:
`docker build -f deploy/docker/Dockerfile --target server -t nex-server:e2e .`),
creates browser, read and ingest tokens with `nexctl`, and checks with curl:
the script is served, the CORS preflight, and that beacons are refused from
an unlisted origin (403), with ingest, read, missing or revoked tokens (401),
and that a browser token is refused on the read API and OTLP.

Then headless Chromium (the `mcr.microsoft.com/playwright` image, which
installs the `playwright` package at start) opens [`rum/page.html`](rum/page.html),
served by [`rum/serve.mjs`](rum/serve.mjs) on two origins, and
[`rum/rum.mjs`](rum/rum.mjs) drives it: fetch and XHR calls, a layout shift,
a click, a thrown error and a rejected promise, an SPA route change, a JSON
beacon (CORS preflight from a real browser), and leaving the page
(`sendBeacon`). It fails on console errors from the SDK. Finally the API must
show page loads, the route change, all five web vitals, the JavaScript
errors, fetch/XHR spans with scrubbed URLs, and no query strings.

| Variable | Default | |
|---|---|---|
| `NEX_SERVER_IMAGE` | `nex-server:e2e` | Server image |
| `PLAYWRIGHT_VERSION` | `1.49.1` | Playwright image and package version |
| `NEX_E2E_PORT` | `18090` | Host port for the server |

Both scripts clean up the containers, networks and clusters they create.
