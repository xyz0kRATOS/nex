# REST API

Base path: `/api/v1` on the server's HTTP port (8080 by default).

## Authentication

Every read endpoint accepts either:

- **a read token**: `Authorization: Bearer nexr_…` (create one with
  `nexctl token create --kind read --name my-script`), or
- **a dashboard session**: the `nex_session` cookie set by `POST /auth/login`.

`POST /events` accepts an **ingest token** (`nexi_…`) or an admin session, so
CI can post deploy markers with the same token its agents use.

Changing alerting settings (channels, rules, silences, uptime checks) needs an
**admin session**; tokens can't. Requests with a body sent with a session
cookie must use `Content-Type: application/json` (CSRF protection).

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
| `POST /auth/login` | `{"email","password"}` | Sets `nex_session` (HttpOnly, SameSite=Lax, Secure over HTTPS). 10 attempts per minute per IP. |
| `POST /auth/logout` | | |
| `GET /auth/me` | | The current user (or token). |

### Overview

| Method and path | Params | Returns |
|---|---|---|
| `GET /status` | | Version, uptime, storage bytes per area, writer stats, ingest counters, process RSS. |
| `GET /services` | `from, to` | Every service with calls, errors, rate, error rate, p50/p95/p99 and operations. |
| `GET /services/{name}/red` | `from, to, step, operation` | Request rate, errors and latency percentiles over time. |
| `GET /edges` | `from, to` | Service-to-service calls with error rate and p50/p95/p99. Callees that aren't instrumented (databases, external APIs) appear by name, e.g. `postgresql:payments`. |
| `GET /edges/red` | `parent, child, from, to, step` | One edge's call rate, errors and latency percentiles over time. |
| `GET /health` | `to` | Every service's health over the 15 minutes ending at `to`: `score` (0-100), `status` (healthy, degraded, critical, unknown), `components` (name, score, weight, value, detail) and `reasons` (the parts pulling it down, worst first). |
| `GET /services/{name}/error-origins` | `from, to, traces (≤500, default 100)` | Where the service's recent failures started: the deepest failing span of each sampled failing trace, grouped, with `downstream: true` when it is another service. |
| `GET /events` | `from, to, service, limit` | Container lifecycle events (start, die, oom, restart, health) and deploy markers. |
| `POST /events` | `{"kind":"deploy","service","title","time"?,"attributes"?}` | Record a deploy (or any) event. |

### Incidents

| Method and path | Params | Returns |
|---|---|---|
| `GET /incidents` | `status (open, resolved), from, to, limit (≤500)` | Incidents newest first, each with `root_cause` (name, kind, confidence, summary), services and signals. Without `from`/`to`, the most recent; with them, those overlapping the range. Also `open`: how many are open. |
| `GET /incidents/{id}` | | One incident: `signals` (service, kind, start, value, baseline, peak, detail), `analysis.root_cause` (summary, confidence, score, reasons, evidence links, other affected services), `analysis.candidates`, `analysis.timeline` (ts, kind, title, detail, evidence links) and an optional `analysis.summary` from a configured summarizer. |

Evidence links are `{type, label, params}`. `type` is one of `logs` (`q`),
`traces` (`service`, `errors`, `sort`), `trace` (`id`), `metric` (`name`,
`service`), `service` (`name`) or `edge` (`parent`, `child`). Range params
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

### Metrics

| Method and path | Params | Returns |
|---|---|---|
| `GET /metrics` | `service` | Metric names, types, units and the services reporting them. |
| `GET /metrics/query` | `name, service, host, container, label.KEY=VALUE, from, to, step, agg, group_by` | Series of `[unix_seconds, value]` points. |

`agg` is `avg` (default), `min`, `max`, `sum`, `last` or `rate` (per-second
increase of a counter; resets are handled). `group_by` takes labels or
`service`, `host`, `container`, comma-separated. The resolution is chosen
automatically: raw points for steps under a minute, 1-minute rollups for steps
under an hour, then 1-hour rollups. The response's `resolution` field says which
was used. Up to 1,000 points per series and 200 series per query.

## OTLP ingestion

Not under `/api/v1`, but on the same server:

| Endpoint | Protocol |
|---|---|
| `:4317` | OTLP/gRPC (gzip or zstd) |
| `POST /v1/logs`, `/v1/metrics`, `/v1/traces` on `:8080` | OTLP/HTTP, protobuf or JSON, optionally gzip or zstd |

Both require `authorization: Bearer nexi_…`. Under load the server answers
`RESOURCE_EXHAUSTED` / HTTP 429 with `Retry-After`; OTel SDKs and nex-agent
back off and retry.
