# REST API

Base path: `/api/v1` on the server's HTTP port (8080 by default).

## Authentication

Every read endpoint accepts either:

- **a read token**: `Authorization: Bearer nexr_…` (create one with
  `nexctl token create --kind read --name my-script`), or
- **a dashboard session**: the `nex_session` cookie set by `POST /auth/login`.

`POST /events` accepts an **ingest token** (`nexi_…`) or an admin session, so
CI can post deploy markers with the same token its agents use.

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
