# REST API

Base path: `/api/v1` on the server's HTTP port (8080 by default).

## Authentication

Every read endpoint accepts either:

- **a read token**: `Authorization: Bearer nexr_…` (create one with
  `nexctl token create --kind read --name my-script`), or
- **a dashboard session**: the `nex_session` cookie set by `POST /auth/login`.

`POST /events` accepts an **ingest token** (`nexi_…`) or an admin session, so
CI can post deploy markers with the same token its agents use.

Incident actions (acknowledge, assign, notes, resolve, …) need a **dashboard
session**: API tokens are read-only and get 403. Every `POST` made with a
session cookie must send `Content-Type: application/json` (415 otherwise),
which a cross-site HTML form cannot do.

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
