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

## Single sign-on and notifications: `sso.sh`

Runs `nex-server:e2e` (build it as for `rum.sh`) against real third-party
software, all on one Docker network (`nexsso-net`):

| Container | What | Host port |
|---|---|---|
| `nexsso-keycloak` | Keycloak in dev mode, realm [`sso/realm.json`](sso/realm.json) imported at start, HTTPS with a throwaway private CA | 28443 |
| `nexsso-server` | nex, configured as [docs/sso.md](../../docs/sso.md) says, `SSL_CERT_FILE` pointing at the CA | 28080 |
| `nexsso-mailpit` | Mailpit: SMTP with STARTTLS (same CA) and a web UI/API | 28025 |
| `nexsso-hook` | [`sso/hook.mjs`](sso/hook.mjs): records webhooks, checks the HMAC signature as docs/alerts.md describes, a Slack-compatible endpoint, a failing (`/flaky`, `/bad`) and a redirecting endpoint | 28090 |
| `nexsso-browser` | Headless Chromium (Playwright image) running [`sso/sso.mjs`](sso/sso.mjs) | |

**Hostnames.** The issuer must be the same URL for the browser and for nex
(the browser follows the authorization endpoint, nex fetches discovery,
keys and tokens, and the ID token's `iss` must match). Both therefore run on
the Docker network and use network aliases: `https://kc.nexsso.test:8443`
(Keycloak's `--hostname`) and `http://nex.nexsso.test:8080` (nex's
`public_url`, hence the redirect URI registered in the realm). nex only
accepts a plain-`http` issuer on `localhost`, which inside a container is the
container itself, so Keycloak gets HTTPS with a private CA. Nothing is added
to the host's `/etc/hosts`; host-side checks go through the published ports.

**Rate limit.** Every browser request comes from the Playwright container,
and SSO callbacks share the login limit (10 a minute per address), so the
script restarts nex before each browser scenario.

Realm users (password `<name>-password`): `alice` (verified, `nex-admins`),
`bob` (verified, `staff`), `carol` (unverified email), `dave` (verified,
domain `other.test`), `erin@example.com` (username is an email, verified
email is a different address).

SSO checks: the button and the full redirect flow (PKCE S256, state, nonce,
redirect URI), JIT accounts, `nex-admins` → admin and demotion at the next
sign-in after leaving the group in Keycloak (`kcadm.sh`), unverified and
disallowed-domain identities refused with the generic error and no account,
a forged callback refused, `next=` deep links kept and open-redirect
attempts refused, sign-out, the audit log entries and server log, the
Entra-style `email_claim: preferred_username` settings, `password_login:
false` (no form, API 403) and the break-glass procedure (environment
override, `nexctl user passwd`, `nexctl user create`).

Notification checks: channels for email (STARTTLS with auth, plain, and
plain with a password, which must be refused), webhook with a secret, Slack,
and failing endpoints; the test-send API for each and the dashboard's Test
buttons; then a log rule fed
through OTLP fires and resolves: signed webhooks with the same key, Slack
and email content and links (`public_url`), retries after 5s and 30s on
503, no retry on 400, redirects not followed, a silence muting a second
rule (firing and resolved recorded as `silenced`), the notification log, and
a failing uptime check whose alert links to `/uptime?check=<id>`.

| Variable | Default | |
|---|---|---|
| `NEX_SERVER_IMAGE` | `nex-server:e2e` | Server image |
| `KEYCLOAK_IMAGE` | `quay.io/keycloak/keycloak:26.0` | |
| `MAILPIT_IMAGE` | `axllent/mailpit:v1.35.1` | |
| `PLAYWRIGHT_VERSION` | `1.49.1` | Playwright image and package version |
| `ONLY` | | `sso` or `notify` runs one half |
| `KEEP` | `0` | `1` leaves the containers running (Keycloak admin: `admin`/`admin`; Mailpit UI on 28025) |
| `PREFIX`, `PORT_BASE` | `nexsso`, `28000` | Container/network names and host ports (base + 80, 443, 25, 90) |

It needs `openssl` and `curl` on the host and takes about 8 minutes, mostly
waiting for the rule to resolve and for the 30s retry.

All scripts clean up the containers, networks and clusters they create.
## Dashboard walkthrough: `ui.sh`

Builds the images as `ghcr.io/xyz0kratos/nex-*:ui-e2e` and `nex-demo:ui-e2e`
(apart from the other scripts' `:e2e` images), starts the compose stack with
the demo profile as compose project `nexui`
(server on `127.0.0.1:18080`, the payments fault endpoint on `127.0.0.1:18082`,
nothing on the default ports) plus a webhook receiver
(`mendhak/http-https-echo`), waits for traffic, injects a 40% error rate into
payments, and has headless Chromium run [`ui/ui.mjs`](ui/ui.mjs) as a user
would:

- sign-in: a deep link redirects to the login page and back, a wrong password
  is refused, sign-out;
- Services (sort, detail, RED CSV/JSON), the dependency page, Service map,
  Logs (search, syntax help, row details, CSV/JSON, saving a search and
  opening it from **Saved**, **Copy link** through the clipboard, live tail),
  Errors, Traces (filters, slowest first, CSV, the waterfall and its span
  panel, logs around a span), Metrics, Infrastructure, Browser, Ask (shows
  that AI is off);
- an incident: acknowledge, assign, note, postmortem link, resolve, reopen;
- Alerts: a webhook channel and its **Test**, a rule that fires and notifies
  the receiver, a silence; Uptime HTTP and TCP checks that report up; an SLO;
  a log-based metric; a dashboard with two panels that survive a reload, and
  its JSON export;
- Admin: a viewer with a generated password (copied), the last-admin guard,
  role change, password reset, **Sign out everywhere** ending the viewer's
  live session, delete; ingest/read/browser/backup tokens (secret shown once
  and copied), rate limits, a bad limit refused, revocation; the audit log
  filters and CSV; Settings without secrets; the light theme;
- as the viewer, in a second browser: no admin section, admin pages and the
  admin API refused, no admin-only buttons, a saved search and a dashboard of
  their own;
- a 390px-wide phone screen: no page is wider than the screen.

Every step fails on a console error, an uncaught exception or an unexpected
4xx/5xx response, and leaves a screenshot in `.e2e-shots/` (git-ignored).
Names carry a per-run suffix, so `ui.mjs` can be pointed at a long-running
server again: `NEX_URL`, `NEX_ADMIN_PASSWORD`, `HOOK_URL`, `SHOTS`.

| Variable | Default | |
|---|---|---|
| `KEEP` | `0` | `1` keeps the stack (and prints how to remove it) |
| `WARMUP` | `240` | Seconds of demo traffic before the browser starts (incidents need a few minutes) |
| `NEX_E2E_PROJECT` | `nexui` | Compose project name |
| `NEX_E2E_PORT`, `NEX_E2E_FAULT_PORT` | `18080`, `18082` | Host ports |
| `PLAYWRIGHT_VERSION` | `1.49.1` | Playwright image and package version |

All scripts clean up the containers, networks, volumes and clusters they create.
