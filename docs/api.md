# REST API

Base path: `/api/v1` on the server's HTTP port (8080 by default).

## Authentication

Every read endpoint accepts either:

- **a read token**: `Authorization: Bearer nexr_…` (create one with
  `nexctl token create --kind read --name my-script`), or
- **a dashboard session**: the `nex_session` cookie set by `POST /auth/login`.

`POST /events` accepts an **ingest token** (`nexi_…`) or an admin session, so
CI can post deploy markers with the same token its agents use.

**Browser tokens** (`nexb_…`) are public and work only for
[browser beacons](#browser-beacons); every endpoint here refuses them.
**Backup tokens** (`nexk_…`) work only for [`POST /admin/backup`](#backups).

Creating, changing and deleting saved searches, dashboards, SLOs and log
metrics needs a **signed-in session** (tokens can't write) and
`Content-Type: application/json` on every write, `DELETE` included (send
`{}`). Any user may own private saved searches and dashboards; **shared**
ones, SLOs and log metrics are admin-only. Owners may delete their own
objects and admins any shared one. Read tokens see shared objects only.

Incident actions (acknowledge, assign, notes, resolve, …) need a **dashboard
session**: API tokens are read-only and get 403. Every `POST` made with a
session cookie must send `Content-Type: application/json` (415 otherwise),
which a cross-site HTML form cannot do.

Changing alerting settings (channels, rules, silences, uptime checks) needs an
**admin session**; tokens get 401 and other users 403. Writes sent with a
session cookie, `DELETE` included, must use `Content-Type: application/json`
(CSRF protection).

Errors are JSON: `{"error": "message"}` with a 4xx/5xx status.

## Time ranges

Most endpoints take `from` and `to`. Accepted forms:

| Form | Example |
|---|---|
| relative | `now`, `now-15m`, `now-24h`, `now-7d` |
| RFC 3339 | `2026-12-01T10:00:00Z` |
| unix seconds or milliseconds | `1764583200` |

The default is the last hour.

## Endpoints

### Session

| Method and path | Body / params | Notes |
|---|---|---|
| `POST /auth/login` | `{"email","password"}` | Sets `nex_session` (HttpOnly, SameSite=Lax, Secure over HTTPS). 10 attempts per minute per IP. 403 when password sign-in is disabled (`server.auth.oidc.password_login: false`). |
| `POST /auth/logout` | | |
| `GET /auth/me` | | The current user (or token). |
| `GET /auth/providers` | | Public. Sign-in methods for the login page: `{"password": true, "oidc": {"name", "login_url"}}` (`oidc` absent when SSO is off). |
| `GET /auth/oidc/login?next=/path` | | Public. Starts single sign-on: redirects to the provider ([SSO](sso.md)). |
| `GET /auth/oidc/callback` | | Public. The provider's redirect back; sets `nex_session` and redirects to `next`, or to `/login?error=sso`. |

### Overview

| Method and path | Params | Returns |
|---|---|---|
| `GET /status` | | Version, uptime, storage bytes per area, writer stats, ingest counters (including sampled-out spans and cardinality overflow), per-token ingest `quotas` (accepted, throttled, limits), `cardinality` summary, process RSS. |
| `GET /services` | `from, to` | Every service with calls, errors, rate, error rate, p50/p95/p99 and operations. |
| `GET /services/{name}/red` | `from, to, step, operation` | Request rate, errors and latency percentiles over time. |
| `GET /edges` | `from, to` | Service-to-service calls with error rate and p50/p95/p99. Callees that aren't instrumented (databases, external APIs) appear by name, e.g. `postgresql:payments`. |
| `GET /edges/red` | `parent, child, from, to, step` | One edge's call rate, errors and latency percentiles over time. |
| `GET /health` | `to` | Every service's health over the 15 minutes ending at `to`: `score` (0-100), `status` (healthy, degraded, critical, unknown), `components` (name, score, weight, value, detail) and `reasons` (the parts pulling it down, worst first). |
| `GET /services/{name}/error-origins` | `from, to, traces (≤500, default 100)` | Where the service's recent failures started: the deepest failing span of each sampled failing trace, grouped, with `downstream: true` when it is another service. |
| `GET /events` | `from, to, service, limit` | Container lifecycle events (start, die, oom, restart, health) and deploy markers. |
| `POST /events` | `{"kind":"deploy","service","title","time"?,"attributes"?}` | Record a deploy (or any) event. |
| `GET /services/{name}/deploys` | `from, to, window (default 15m, 2m-6h)` | Each deploy of the service in the range (newest first, ≤ 50) with `before` and `after` RED (`calls`, `errors`, `error_rate`, `p95_ms`) over `window` before the deploy and after it (the deploy's own minute is skipped), a `verdict` and `reasons`. |

`verdict` is `regression` when, with at least 20 requests on each side, the
error rate rose by ≥ 1 point and at least doubled, or p95 grew by ≥ 50% and
≥ 20 ms; `ok` otherwise; `pending` while the after-window is still running
(a regression already visible is reported early); `no_data` with too little
traffic.

### Incidents

| Method and path | Params | Returns |
|---|---|---|
| `GET /incidents` | `status (open, resolved), from, to, limit (≤500)` | Incidents newest first, each with `root_cause` (name, kind, confidence, summary), services and signals. Without `from`/`to`, the most recent; with them, those overlapping the range. Also `open`: how many are open. |
| `GET /incidents/{id}` | | One incident: `signals` (service, kind, start, value, baseline, peak, detail), `analysis.root_cause` (summary, confidence, score, reasons, evidence links, other affected services), `analysis.candidates`, `analysis.timeline` (ts, kind, title, detail, evidence links), the workflow fields below, `ai_summary` (`text`, `model`, `generated_at`, `error`) when AI summaries are on, and `actions`: the action log (id, ts, actor, kind, body), oldest first. |

Workflow fields on every incident: `acknowledged_at`, `acknowledged_by`,
`assignee` (`{id, email}`), `postmortem_url`, `resolved_by` (set when resolved
by hand) and `held_open` (reopened by hand; not auto-resolved).

#### Incident actions

All take a JSON body and return the updated incident (as `GET /incidents/{id}`).
Errors: 400 invalid input, 403 not allowed, 404 unknown incident, 409 the
action doesn't apply to the current state (e.g. acknowledging a resolved
incident).

| Method and path | Body | Who | Notes |
|---|---|---|---|
| `GET /users` | | any session | `{"users":[{id, email, role}]}` for the assignee picker. Read-only. |
| `POST /incidents/{id}/ack` | `{}` | any session | Open incidents only; once. |
| `POST /incidents/{id}/assign` | `{"user_id": 3}` | any session | `0` or `null` unassigns. |
| `POST /incidents/{id}/notes` | `{"text": "…"}` | any session | 1–4000 characters of plain text (`**bold**`, `` `code` ``, `- ` lists and http(s) links are rendered; HTML is shown as text). |
| `POST /incidents/{id}/postmortem` | `{"url": "https://…"}` | any session | Absolute `http`/`https` only, ≤2048 characters. Empty unlinks. |
| `POST /incidents/{id}/resolve` | `{"note"?: "…"}` | admin | Resolve by hand. See [manual state](incidents.md#working-an-incident). |
| `POST /incidents/{id}/reopen` | `{}` | admin | Reopen; the incident is then held open until resolved by hand. |
| `POST /incidents/{id}/summary` | `{}` | any session | Regenerate the AI summary now (when enabled). Once per incident per minute; counts toward the per-user AI limit. 502 if the model call fails. |

### AI

Optional; see [AI features](ai.md). When disabled, the endpoints below
except `GET /ai` return 404.

| Method and path | Body | Returns |
|---|---|---|
| `GET /ai` | | `{enabled, model, auto_summaries}` |
| `POST /ask` | `{"question": "why did payments fail at 3pm?"}` | `{answer, tool_calls: [{name, input, error?, result_bytes}], links: [evidence links], steps, tokens, model, stopped?}`. Read token or session; `Content-Type: application/json` required; questions ≤1000 characters; limited per user or token (`server.ai.user_requests_per_hour`, 429 beyond). `stopped` is `max_steps` or `token_budget` when the answer was cut short. 502 if the model call fails. |

Evidence links are `{type, label, params}`. `type` is one of `logs` (`q`),
`traces` (`service`, `errors`, `sort`), `trace` (`id`), `metric` (`name`,
`service`), `service` (`name`), `edge` (`parent`, `child`) or `incident`
(`id`, from `POST /ask`). Range params
`from`/`to` are in unix milliseconds. See [Incidents](incidents.md).

### Alerts and uptime

See [Alerts](alerts.md) for what the fields mean. "admin" marks endpoints
that need an admin session; the others need read access. Bodies are JSON
(at most 64 KiB); validation errors return 400 with a message, unknown ids
404 and duplicate names 409.

| Method and path | Body / params | Returns |
|---|---|---|
| `GET /alerts/channels` | | Channels from `nex.yaml` (`source: config`) and the dashboard (`source: api`), secrets as `<redacted>`. |
| `POST /alerts/channels` (admin) | `{name, type, url?, routing_key?, secret?, smtp_host?, smtp_port?, smtp_tls?, username?, password?, from?, to?, incidents, enabled?}` | The channel (201). |
| `PUT /alerts/channels/{name}` (admin) | as above; a secret sent as `<redacted>` keeps the stored one | The channel. Channels from `nex.yaml` can't be changed. |
| `DELETE /alerts/channels/{name}` (admin) | | 204. |
| `POST /alerts/channels/{name}/test` (admin) | `{}` | Sends a test notification now: `{ok: true}` or `{ok: false, error}`. |
| `GET /alerts/rules` | | Rules with `condition` (text), `states` (pending/firing series: key, labels, state, since, value) and `last_eval` (at, error, samples). |
| `POST /alerts/rules` (admin) | `{name, description?, kind (red, metric, log), service?, operation?, signal?, min_calls?, metric?, labels?, agg?, group_by?, query?, window, op (>, >=, <, <=), threshold, for, severity (info, warning, critical), channels, enabled?}` | The rule (201). |
| `POST /alerts/rules/preview` (admin) | a rule body | `{samples: [{key, labels, value, match}], condition}` evaluated now, without saving. |
| `GET /alerts/rules/{id}` | | One rule. |
| `PUT /alerts/rules/{id}` (admin) | a rule body | The rule. Disabling resolves firing series. |
| `DELETE /alerts/rules/{id}` (admin) | | 204; firing series are resolved. |
| `GET /alerts/firing` | | `{rules: [...pending/firing series with rule name and severity], uptime: [...checks that are down or have a certificate warning]}`. |
| `GET /alerts/silences` | `all=true` to include ended ones | Silences with `active` (muting right now). |
| `POST /alerts/silences` (admin) | `{comment, kind?, service?, name?, incident_id?, starts_at?, ends_at?, weekly?: {days, start, end, timezone}}` | The silence (201). `starts_at` defaults to now; `ends_at` is required unless `weekly` is set. |
| `PUT /alerts/silences/{id}` (admin) | as above | The silence. |
| `DELETE /alerts/silences/{id}` (admin) | | 204. |
| `GET /alerts/notifications` | `limit (≤1000, default 100)` | The notification log, newest first: time, channel, kind, key, state, title, status (sent, failed, silenced, dropped), error. |
| `GET /uptime/checks` | | Checks with status (pending, up, down), `consecutive_failures`, `last_error`, `uptime_24h`, `uptime_7d` (0-1, null without results), `avg_latency_ms_24h`, `cert_days_left`. |
| `POST /uptime/checks` (admin) | `{name, type (http, tcp), target, method?, expect_status?, body_contains?, follow_redirects?, cert_expiry_days?, interval, timeout, failure_threshold, service?, severity, channels, enabled?}` | The check (201). |
| `GET /uptime/checks/{id}` | | One check. |
| `PUT /uptime/checks/{id}` (admin) | as above | The check. |
| `DELETE /uptime/checks/{id}` (admin) | | 204; the check's results are deleted. |
| `GET /uptime/checks/{id}/results` | `from, to` (default: the last 24 hours) | `points` (≤200 buckets: time, checks, up (0-1), latency_ms of successful checks) and the 20 most recent `failures`. |

### Logs

| Method and path | Params | Returns |
|---|---|---|
| `GET /logs` | `q, from, to, limit (≤1000), cursor` | Newest first; `next` is the cursor for the following page. |
| `GET /logs/tail` | `q` | Server-Sent Events: `event: log` per record, `event: dropped` if the client falls behind, `: ping` every 15s. |
| `GET /logs/count` | `q, from, to, step` | `points`: `[unix_seconds, records]` per bucket (empty buckets are 0). Scans matching records, so ranges are limited to 7 days; use a log-based metric for more. |
| `GET /errors` | `from, to, service, limit` | Most frequent warning-and-above log signatures (fingerprints) with counts and templates. |

#### Search syntax (`q`)

```
service:checkout level:>=warn "payment declined" -timeout trace_id:4bf92f3577b34da6a3ce929d0e0e4736
```

| Term | Meaning |
|---|---|
| `word`, `"a phrase"` | Full-text match on the message. |
| `-word`, `-service:x` | Exclude. |
| `service:NAME` (`svc:`) | Service name; `*` wildcards (`service:pay*`). |
| `level:error`, `level:>=warn`, `level:<=info` | Severity class or bound (trace, debug, info, warn, error, fatal). |
| `trace_id:HEX32`, `span_id:HEX16` | Logs linked to a trace or span. |
| `fp:N` | One error signature (from `/errors`). |
| `host:NAME`, `container:NAME` | Source host or container; `*` wildcards. |
| `attr.KEY:VALUE` | Log attribute equality, e.g. `attr.http.route:/pay`. |

### Traces

| Method and path | Params | Returns |
|---|---|---|
| `GET /traces` | `from, to, service, root_service, name (glob), min_duration (e.g. 500ms), errors=true, sort=duration, limit` | Trace summaries, newest first (or slowest first with `sort=duration`). `service` matches traces that touch it anywhere. |
| `GET /traces/{trace_id}` | | All spans (ordered by start), every log carrying the trace id, and `analysis`: `critical_path` segments, per-span `critical_ms` and `self_ms`, `error_origins`, `roots` and the `slowest` (most self time) span. |

### Browser monitoring

| Method and path | Params | Returns |
|---|---|---|
| `GET /browser` | `from, to, service` (a browser service; default the first) | `overview`: `services` (every service that received browser data), `loads` (page loads over time, RED points), `totals` and `pages` (per route: `loads`, `errors`, `error_rate`, `p50_ms`/`p75_ms`/`p95_ms`, slowest p75 first), `vitals` (p75 and sample `count` of `lcp`, `inp`, `cls`, `fcp`, `ttfb`; route `""` is all pages, then busiest routes), `browsers`/`os`/`devices` (`name`, `count`) and `slowest` page views (`trace_id`, `route`, `duration_ms`, `browser`, `linked` when backend spans joined the trace). Also `errors` (top 10 JavaScript error signatures), `js_errors` (count) and `setup` (`enabled`, content-hashed `script_path`, beacon `endpoint`). |

See [Browser monitoring](browser.md) for how the data is recorded.

### Metrics

| Method and path | Params | Returns |
|---|---|---|
| `GET /metrics` | `service` | Metric names, types, units and the services reporting them. |
| `GET /metrics/query` | `name, service, host, container, label.KEY=VALUE, from, to, step, agg, group_by` | Series of `[unix_seconds, value]` points. |
| `GET /metrics/cardinality` | `limit (≤1000, default 20)` | Active `resources` and `series` against their caps (`active`, `limit`, `overflow`, `rejected`) and `top`: metrics by active series, with new series rejected by a cap. See [Scaling](scaling.md). |

Names starting with `log.` are [log-based metrics](slo.md#log-based-metrics):
they exist only as 1-minute (and 1-hour) rollups, so raw resolution is never
used for them; chart them with `agg=sum` or `rate`.

`agg` is `avg` (default), `min`, `max`, `sum`, `last` or `rate` (per-second
increase of a counter; resets are handled). `group_by` takes labels or
`service`, `host`, `container`, comma-separated. The resolution is chosen
automatically: raw points for steps under a minute, 1-minute rollups for steps
under an hour, then 1-hour rollups. The response's `resolution` field says which
was used. Up to 1,000 points per series and 200 series per query.

### Saved searches and dashboards

| Method and path | Body / params | Notes |
|---|---|---|
| `GET /saved-searches` | | Yours and shared ones: `id, name, query, range` (relative, e.g. `1h`) or `from`/`to` (unix ms), `shared`, `mine`. |
| `POST /saved-searches` | `{"name","query","range"?,"from"?,"to"?,"shared"?}` | |
| `PUT /saved-searches/{id}` | same | |
| `DELETE /saved-searches/{id}` | | |
| `GET /dashboards` | | Yours and shared ones, with their `spec`. |
| `GET /dashboards/{id}` | `format=json` | `format=json` downloads `{"name","spec"}`, which `POST /dashboards` imports. |
| `POST /dashboards` | `{"name","shared"?,"spec"}` | |
| `PUT /dashboards/{id}` | same | |
| `DELETE /dashboards/{id}` | | |

A dashboard `spec` is `{"range"?: "6h", "panels": [...]}` (≤ 50 panels,
64 KiB). A panel is `{"id","title","type","w","h", …}` with `w` 1-12 grid
columns and `h` 1-6 rows, and one source block:

| `type` | Source |
|---|---|
| `metric` | `"metric": {"name","service"?,"agg"?,"group_by"?,"labels"?}` (as `/metrics/query`) |
| `red` | `"red": {"service","operation"?,"show": "rate" \| "errors" \| "latency"}` |
| `logs` | `"logs": {"q"}`: matching records over time (`/logs/count`) |
| `stat` | `"stat": {"source": "metric" \| "red" \| "logs", "reduce": "last" \| "avg" \| "sum" \| "min" \| "max"}` plus that source's block |

### SLOs and log metrics

See [SLOs and log-based metrics](slo.md).

| Method and path | Body / params | Returns |
|---|---|---|
| `GET /slos` | `service` | Every SLO with `status`: `sli` (null without requests), `good`, `total`, `error_budget`, `budget_remaining`, `burn_rates` (`1h`, `6h`, `24h`), `state` (ok, warning, exhausted, no_data). |
| `GET /slos/{id}` | | One SLO with `status` and `burndown`: `[unix_seconds, budget_remaining]` over the window. |
| `POST /slos` | `{"service","operation"?,"kind":"availability"\|"latency","target":0.999,"threshold_ms"?,"window_days":7\|28\|30,"name"?}` | Admin. |
| `PUT /slos/{id}`, `DELETE /slos/{id}` | | Admin. |
| `GET /log-metrics` | | Definitions: `name`, `metric` (`log.<name>`), `query`, `group_by_service`. |
| `POST /log-metrics` | `{"name","query","group_by_service"?,"description"?}` | Admin. At most 100. |
| `PUT /log-metrics/{id}` | `{"query","group_by_service"?,"description"?}` | Admin; the name can't change. |
| `DELETE /log-metrics/{id}` | | Admin; counted data stays until retention. |

### Admin

Users, API tokens, the audit log and the effective settings, under
`/api/v1/admin/*`, for admin sessions only (API tokens get 403). See
[Administration](admin.md#admin-api).

### Export

`GET /logs`, `/traces`, `/metrics/query`, `/services/{name}/red` and
`/logs/count` accept `format=csv` or `format=json` and then answer as a
download (`Content-Disposition: attachment`). JSON is the endpoint's normal
document; CSV has one row per record or point with a header row. For logs,
`limit` may go up to 50,000 (default 10,000) and the server pages through the
results and streams them. In CSV, text cells starting with `=`, `+`, `-`, `@`,
tab or carriage return are prefixed with `'` so spreadsheets don't run them as
formulas.

### Backups

`POST /admin/backup` streams a backup archive (`application/gzip`,
`Content-Disposition: attachment; filename="nex-backup-<time>.tar.gz"`).
It takes a **backup token** (`Authorization: Bearer nexk_…`, create one with
`nexctl token create --kind backup`) or an **admin session** with
`Content-Type: application/json`. Other tokens and viewers get 403.

The JSON body is optional for tokens: `{"meta_only": false, "since": "",
"until": ""}`, where `since`/`until` (RFC 3339, `YYYY-MM-DD` or a duration
ago such as `7d`) select telemetry partitions; `meta.db` is always included.
One backup runs at a time (409 while another does). If the backup fails
after streaming started, the connection is aborted, so the download is
truncated and fails verification. `nexctl backup` wraps this endpoint; see
[Backup and restore](backup.md) for the archive format.

## Prometheus-compatible API

Not under `/api/v1`: `/prometheus/api/v1/query`, `/query_range`, `/series`,
`/labels`, `/label/{name}/values`, `/metadata`, `/status/buildinfo` and
`/format_query` serve the Prometheus HTTP API with a PromQL subset, so
Grafana's Prometheus data source can read nex metrics and RED data
(`/query_exemplars`, `/rules` and `/alerts` answer empty). Same read tokens
and sessions (session-cookie `POST`s must be same-origin). Off with
`server.prometheus.enabled: false`. See [Grafana](grafana.md#endpoints).

## Health

Not under `/api/v1` and unauthenticated, for load balancers and orchestrators:

| Endpoint | Returns |
|---|---|
| `GET /healthz` | `200 {"status":"ok","uptime_seconds"}` whenever the process serves HTTP. |
| `GET /readyz` | `200`, or `503` when a check fails (data directory writable, storage reachable); `checks` lists each result. |
| `GET /version` | Build version, commit, date, Go version and platform. |

`nex-server healthcheck` probes `/healthz` on loopback (the container
`HEALTHCHECK`). See [Architecture](architecture.md#health-endpoints).

## OTLP ingestion

Not under `/api/v1`, but on the same server:

| Endpoint | Protocol |
|---|---|
| `:4317` | OTLP/gRPC (gzip or zstd) |
| `POST /v1/logs`, `/v1/metrics`, `/v1/traces` on `:8080` | OTLP/HTTP, protobuf or JSON, optionally gzip or zstd |

Both require `authorization: Bearer nexi_…`. Under load the server answers
`RESOURCE_EXHAUSTED` / HTTP 429 with `Retry-After`; OTel SDKs and nex-agent
back off and retry.

## Browser beacons

`POST /v1/rum` receives data from the [browser script](browser.md). It is
meant for browsers, so instead of an `Authorization` header (which
`navigator.sendBeacon` can't send) it takes a **browser token** in the body
(`"key"`) or the `key` query parameter. Only browser tokens (`nexb_…`) are
accepted, and browser tokens are refused everywhere else.

The body is JSON (any content type; the script uses `text/plain` so no CORS
preflight is needed), at most `server.rum.max_body_bytes` (64 KiB):

```json
{
  "key": "nexb_…",
  "sent_at": 1766221200000,
  "session": "0123456789abcdef",
  "events": [
    {"t": "page", "ts": 1766221195000, "trace": "<32 hex>", "span": "<16 hex>", "route": "/products/:id",
     "nav": "navigate", "dur": 1834, "ttfb": 210, "dcl": 900, "load": 1834, "errors": 0},
    {"t": "fetch", "ts": 1766221196000, "trace": "<32 hex>", "span": "<16 hex>", "parent": "<page span>",
     "route": "/products/:id", "method": "GET", "url": "/api/items/:id", "status": 200, "dur": 85},
    {"t": "error", "ts": 1766221197000, "trace": "<32 hex>", "span": "<page span>", "route": "/products/:id",
     "kind": "TypeError", "msg": "x is undefined", "stack": "…", "file": "https://shop.example.com/app.js",
     "line": 10, "col": 4},
    {"t": "vitals", "ts": 1766221200000, "route": "/products/:id", "lcp": 2100, "inp": 120, "cls": 0.02, "fcp": 700}
  ]
}
```

Times are unix milliseconds on the client's clock; the server shifts them by
`now - sent_at`. At most 100 events per beacon; invalid events are dropped
and counted. Answers: `202 {"accepted": n, "dropped": n}`, `400` (not JSON
or wrong types), `401` (no valid browser token), `403` (`Origin` not allowed
for the token), `413` (too large), `429` (rate limit or server busy, with
`Retry-After`). Successful responses carry `Access-Control-Allow-Origin` for
the request's origin; `OPTIONS` answers CORS preflights.

The script itself is served at `GET /rum/nex-rum.js` (cached 1 hour) and
`GET /rum/nex-rum.<hash>.js` (immutable), with
`Access-Control-Allow-Origin: *` and `Cross-Origin-Resource-Policy: cross-origin`.
