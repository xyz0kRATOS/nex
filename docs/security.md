# Security notes

## Network exposure

| Port | Default bind | Notes |
|---|---|---|
| nex-server 8080 | all interfaces (compose publishes it) | Dashboard and API. Put it behind TLS (the compose `tls` profile or your own proxy) before exposing it to the internet. Set `NEX_HTTP_BIND=127.0.0.1` when a local proxy fronts it. |
| nex-server 4317 | all interfaces (compose publishes it) | OTLP/gRPC ingest; every request needs an ingest token. Plaintext unless the server has TLS certificates (`server.http.tls`, used for both HTTP and gRPC). Over the internet, configure TLS or restrict with `NEX_OTLP_BIND=127.0.0.1` / a firewall; behind the `tls` profile, remote agents can use OTLP/gRPC over TLS on 443 instead ([deploy.md](deploy.md#connecting-remote-agents)). |
| nex-agent 4317/4318 | `127.0.0.1` | Local OTLP receiver. In compose it listens on the private compose network only. |
| nex-agent 13133 | `127.0.0.1` | Health and stats. Never expose it publicly. |

## The Docker socket

The agent reads `/var/run/docker.sock` to discover containers and read their
stats, logs and events. It only issues read requests (`GET`), but **access to
the Docker API is equivalent to root on the host**: anything that can talk to
the socket can start privileged containers. The `:ro` mount flag does not
change that, because it only applies to the socket file, not the API.

Mitigations if this matters in your environment:

- Run the agent only on hosts you control, from an image you trust.
- Put a read-only Docker API proxy (one that only allows `GET` on
  `/containers`, `/events` and `/_ping`) between the agent and the socket, and
  point `agent.collectors.docker.endpoint` at it (`tcp://proxy:2375`).
- Disable the Docker collector (`agent.collectors.docker.enabled: false`) and
  send telemetry via OTLP only.

## Host filesystem mount

Mounting `/` at `/hostfs` read-only lets the agent report host metrics,
hostname and machine ID from inside a container. The agent reads only
`/proc`, `/sys`, `/etc/hostname`, `/etc/machine-id` and filesystem usage
(`statfs`) of mount points. Omit the mount and the agent reports its own
container's view instead.

## Tokens, users and sessions

- API tokens are 32 random characters (`nexi_…` ingest, `nexr_…` read,
  `nexb_…` browser, `nexk_…` backup; browser tokens are public by design, see
  [Browser monitoring](#browser-monitoring)). A backup token can only
  download backups, but a backup holds password and token hashes and all
  telemetry, so guard it (and the archives) like an admin credential
  ([Backup and restore](backup.md)). Only
  their SHA-256 hash is stored; the secret is shown once by `nexctl`.
  Revocation takes effect within 30 seconds (verification cache).
- Ingest tokens can only send telemetry and post events; they cannot read.
  On OTLP/gRPC the token is checked from the request headers before the
  message body is read or decompressed.
- An ingest token can be rate limited (records and bytes per second, globally
  in `server.limits` or per token with `nexctl token update --rate`), and
  the number of distinct resources and metric series, attributes per record
  and attribute value length are capped (`server.limits`). A leaked or
  misconfigured token can no longer exhaust memory or `meta.db` with a
  cardinality flood (new series past a cap fold into an overflow series; a
  rejected miss never touches the database) or monopolise the writer. Quotas
  are unlimited by default; set them when tokens are given to parties you
  don't fully trust. See [Scaling](scaling.md).
- Telemetry stamped more than an hour in the future, or older than the
  signal's retention, is dropped (counted as `ingested.out_of_range` in
  `/api/v1/status`). Storage keeps one file per day, so unbounded timestamps
  would let one request create thousands of files.
- Users have bcrypt-hashed passwords (minimum 10 characters) and admin or
  viewer roles. Changing a password signs out all of that user's sessions.
- Logins are limited to 10 attempts per minute per client address (per /64
  for IPv6). Behind a reverse proxy every request comes from the proxy's
  address, so list it in `server.http.trusted_proxies`
  (`NEX_SERVER_HTTP_TRUSTED_PROXIES`); `X-Forwarded-For` is then used, and
  ignored from any other peer. Only list addresses that can't be reached
  directly by clients, or they could forge the header. With the compose `tls`
  profile, set `NEX_TRUSTED_PROXIES` in `.env` to the project network's
  subnet (`docker network inspect nex_default`) together with
  `NEX_HTTP_BIND=127.0.0.1`.
- Login, and posting events with a session cookie, require
  `Content-Type: application/json`, which a cross-site HTML form cannot send
  (CSRF protection on top of `SameSite=Lax`).
- Dashboard sessions are random secrets stored hashed, in an HttpOnly,
  SameSite=Lax cookie that is `Secure` whenever the request arrived over HTTPS
  (directly or via a proxy setting `X-Forwarded-Proto: https`).
- The first-start admin password, if generated, appears once in the server
  log. Change it with `nexctl user passwd --email admin@localhost`.
- The admin API (`/api/v1/admin/*`: users, tokens, audit log, settings)
  needs an admin session; API tokens get 403. The last admin can't be
  deleted or demoted.
- Sign-ins (including failures, with the email tried), user and token
  changes, and every change an admin makes are recorded in an audit log
  kept for `server.audit.retention`. Request bodies, passwords and token
  secrets are never recorded. See [Administration](admin.md).

## Single sign-on

Optional OpenID Connect sign-in ([Single sign-on](sso.md)):

- Authorization Code flow with PKCE (`S256`). `state` and `nonce` are 256-bit
  random values; they and the PKCE verifier travel in a 10-minute,
  single-use, HttpOnly, SameSite=Lax cookie scoped to `/api/v1/auth/oidc/`,
  encrypted and authenticated (AES-256-GCM, key in server memory only). A
  callback without the matching cookie and `state` is refused, so a crafted
  callback link can't sign a victim into someone else's account.
- The ID token is verified: RS256/ES256 signature against the provider's
  JWKS, issuer, audience (`client_id`), expiry and nonce. The issuer must be
  `https` (except `localhost`).
- Accounts are keyed by issuer and subject, not email. Linking an SSO
  identity to an existing local account by email is off by default
  (`link_by_email`): with a provider that doesn't own the email domain,
  someone could claim `admin@localhost` or a colleague's address. Even when
  on, only a verified email links, and only to an account not linked yet.
  `email_verified` is taken to vouch for the `email` claim only: with
  another `email_claim` (such as `preferred_username`), the value counts as
  verified only when it equals a verified `email`, so a username someone
  picked can't pass for a verified address.
- `require_email_verified` (default on) and `allowed_email_domains` limit
  who gets in; with `auto_create` on and no domain list, anyone the provider
  authenticates becomes a viewer.
- With `admin_groups` set, the role follows the provider's groups at every
  SSO sign-in; demotion takes effect at the user's next sign-in, not for
  running sessions.
- After sign-in the browser only goes to a same-origin path (checked on the
  server; `//host`, `/\host`, control characters, absolute URLs and
  `/login` and `/api/` paths are replaced with `/services`).
- Failures redirect to `/login?error=sso` without saying which check failed;
  the reason is logged. The callback shares the password login's limit (10 per
  minute per client address); starting a sign-in is limited to 30 per minute.
  Attempts refused by these limits are not written to the audit log.
- The client secret (`NEX_OIDC_CLIENT_SECRET`) is redacted from
  `config print`, never logged and never returned by the API.
- `password_login: false` turns password sign-in off only while SSO is
  enabled; recover with `nexctl` from the host
  ([break glass](sso.md#break-glass)).

## Prometheus API

- `/prometheus/api/v1/*` is read-only and takes the same read tokens and
  sessions as the REST API; ingest tokens are refused. Prometheus clients
  send form-encoded `POST`s, which cross-site forms can also send, so a
  session-cookie `POST` must be same-origin (`Sec-Fetch-Site` or `Origin`);
  use a read token from Grafana.
- Queries are bounded: 16 KiB of query text, 256 KiB bodies, anchored RE2
  regexes of at most 1 KiB, and per-query series, sample, step, time and
  concurrency limits (`server.prometheus.*`). SQL is parameterized.
- Disable it with `server.prometheus.enabled: false`.

## Incident actions

- Changing an incident (acknowledge, assign, notes, postmortem link, AI
  summary regeneration) needs a dashboard session; API tokens are read-only.
  Resolving and reopening by hand is limited to admins. The actor recorded in
  the timeline is the signed-in user, never a client-supplied name.
- These writes require `Content-Type: application/json` (CSRF protection, as
  for login).
- Notes are stored as plain text and rendered as text (a small markdown subset
  without HTML). Postmortem links must be absolute `http`/`https` URLs, so a
  stored link can't become `javascript:`.

## AI features (optional)

Off by default (`server.ai.enabled: false`). When you enable them:

- **Incident data is sent to Anthropic's API**: service and operation names,
  signal details, the rule-based analysis and timeline, log message templates
  and error messages, span names and status messages of an example trace, and
  for "Ask" the user's question plus whatever the model looks up through its
  read-only tools (service metrics, log lines, traces, events, incidents).
  Don't enable it if that data must not leave your network, or scrub secrets
  from logs first. See [AI features](ai.md).
- The API key (`server.ai.api_key`, preferably `NEX_SERVER_AI_API_KEY`) is
  redacted from `config print` and never logged. Error messages shown or
  logged contain only the HTTP status, never request or response bodies.
- Telemetry is untrusted input for the model (it can contain text written by
  anyone who can make your services log). It is passed as data inside tags
  with instructions not to follow it, and the model's tools are read-only:
  nothing the model says can change data, acknowledge or resolve anything.
- Model output is rendered as text (the same markdown subset as notes): it
  can't inject HTML or script into the dashboard.
- Cost and load are bounded: per-request timeouts and output caps, at most
  `ask_max_steps` model requests and `ask_token_budget` tokens per question,
  bounded tool results, `user_requests_per_hour` per user or token, one
  summary regeneration per incident per minute, and background summaries at
  most every 5 minutes per open incident. Summaries run off the detection
  loop, so a slow or failing API never delays detection.

## Secrets

- The agent's ingest token (`agent.server.token`), a configured bootstrap
  admin password and the Anthropic API key (`server.ai.api_key`) are redacted
  from `config print` and never logged. (Only a
  *generated* first-start password is printed, once, so you can log in.)
- Prefer environment variables (from an uncommitted `.env`) over writing
  secrets into `nex.yaml`.
- The agent sends the token as `authorization: Bearer …` gRPC metadata. Use
  TLS (`agent.server.insecure: false`, the default) for agents outside a
  private network.

## Alerting and uptime checks

- Only admins (dashboard session) can create or change notification
  channels, alert rules, silences and uptime checks; API tokens can't.
- **Uptime checks and webhook channels make the server send requests** to
  addresses an admin chooses, including private networks and cloud metadata
  endpoints (this is deliberate: checking internal services is a main use).
  Treat the admin role as granting network access from the server. Check
  errors report the status code or connection error, never response bodies;
  channel deliveries never follow redirects.
- Channel secrets (webhook URLs, PagerDuty keys, SMTP passwords, signing
  secrets) are never returned by the API or logged, and delivery errors never
  include the URL. Channels added in the dashboard are stored in plain text
  in `meta.db`, because nex needs them to send.
- Notification text that comes from telemetry is escaped for Slack and sent
  with mentions disabled to Discord, so a log line can't page `@everyone`.
  Email headers are stripped of line breaks.
- Generic webhooks can be signed (HMAC-SHA256 over timestamp and body); see
  [Alerts](alerts.md#generic-webhook-format).

## Kubernetes

- The agent's ServiceAccount has **read-only** cluster-wide access
  (get/list/watch) to pods, nodes, namespaces, events, ReplicaSets,
  Deployments, StatefulSets, DaemonSets, Jobs and CronJobs, plus `get` on
  `nodes/stats` (kubelet metrics). Its only write access is create, and
  get/update on one Lease (`nex-agent-events`) in its own namespace, for
  electing the agent that ships cluster events.
- The agent **reads every container's logs** on its node through read-only
  host mounts of `/var/log/pods` and `/var/log/containers`. It runs as root
  for that (the files are root-only) but with all capabilities dropped, no
  privilege escalation and a read-only root filesystem.
- The service account token is re-read as it rotates and never logged; API
  server TLS is verified against the cluster CA; responses are size-bounded.
  Kubelet TLS is verified too unless you set
  `kubelet_insecure_skip_verify` (common for self-signed kubelet
  certificates).
- The agent's OTLP Service is reachable from any pod (no authentication), as
  the receiver is on a single host. Use a NetworkPolicy to restrict it.

Details: [kubernetes.md](kubernetes.md#security).

## Browser monitoring

`POST /v1/rum` is internet-facing by design: websites' visitors send to it,
authorized by a browser token (`nexb_…`) that sits in public page source.
The threat model assumes the token is known to attackers.

| Threat | Mitigation |
|---|---|
| Using the token for anything else | Browser tokens only work on `/v1/rum`: OTLP (gRPC and HTTP), `POST /api/v1/events` and all reads check for other kinds. Conversely `/v1/rum` takes only browser tokens, so nobody is tempted to put an ingest token in a page. |
| Posing as a backend service (fake errors opening incidents for `checkout`, polluting its RED) | The service is fixed on the token at creation (`--service`); the beacon can't choose it. Fake data can only land in that browser service. |
| Other websites embedding your token | Optional origin allowlist per token (`--origin`, exact or `*.` subdomain): beacons whose `Origin` isn't listed get 403, and CORS headers (`Access-Control-Allow-Origin` with the request origin, no credentials) go only to listed origins. CORS preflights carry no token and are answered for any origin; they grant nothing, since the POST itself is checked (the script sends `text/plain` beacons, which need no preflight). Non-browser clients can forge `Origin`, so this stops misuse through visitors' browsers, not a determined attacker. |
| Spam and volume | Bodies over `server.rum.max_body_bytes` (64 KiB) are refused before parsing; at most 100 events per beacon; token-bucket limits per token (6000/min) and per client address (120/min, IPv6 per /64, `X-Forwarded-For` only from `trusted_proxies`). The per-address table is capped at 100,000 entries: when it is full of active clients new addresses get 429 rather than growing memory. The server's ingest queue applies backpressure (429) as for OTLP. Per-token ingest quotas (`server.limits` rates, `--rate`) apply to ingest tokens only; these RUM limits take their place for browser tokens. |
| Cardinality (routes, series, operations) | Routes are normalized on the server (query and fragment dropped, id-like segments become `:id`, at most 20 segments and 200 bytes), and each token is capped at `server.rum.max_routes` (200) distinct routes; more become `/(other)`. Metric labels are only the route; browser, OS and device are reduced to fixed families; span names of fetches use the normalized URL. Only the first 50 cross-origin fetch hosts per token get `server.address`, which names service map nodes for uninstrumented callees. |
| Oversized or malformed fields | Every field is validated or clamped: ids must be lowercase hex of the right length, enums (navigation type, HTTP method) fall back to defaults, numbers are clamped (durations ≤ 10 min, vitals ≤ 120 s, CLS ≤ 100, status ≤ 999), strings are made valid UTF-8, stripped of control characters and truncated (messages 1,000 bytes, stacks 8 KB, URLs 300). Wrong JSON types reject the beacon. |
| Timestamps that would create partitions or skew charts | Times are corrected by the beacon's own clock offset (`sent_at` vs server time), events more than an hour older than their beacon or in its future are dropped, and the usual ingest window applies (nothing stamped over an hour ahead or older than retention). |
| Script injection through stored strings | Everything is stored as plain text and the dashboard renders it as text (React escaping, no HTML rendering); the dashboard's strict CSP is unchanged. |
| Overwriting backend spans | Beacons choose their own trace and span ids (that is how backend traces link to page views). Spans are keyed by (trace id, span id), so a beacon could replace a span only by guessing a random 64-bit span id of a 128-bit trace id it doesn't know. |
| The script itself | Served from the nex binary (no third-party CDN), with `Cross-Origin-Resource-Policy: cross-origin`, `Access-Control-Allow-Origin: *` (GET only) and `nosniff`. The content-hashed path is immutable; use it with Subresource Integrity if you like. |

Revoke an abused token with `nexctl token revoke` (effective within 30
seconds) and issue a new one. Turn the feature off entirely with
`server.rum.enabled: false`.

## Container users

- nex-server runs as the distroless `nonroot` user (UID 65532).
- nex-agent runs as root inside its container because it needs the Docker
  socket and host `/proc`. Its root filesystem contains only the static binary.
