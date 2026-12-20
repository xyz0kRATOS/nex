# Architecture

nex has two programs: **nex-agent**, which runs on every host, and
**nex-server**, which runs once. A third, **nexctl**, is the admin CLI.

```
 ┌──────────── Host (Linux amd64/arm64 or Windows) ────────────┐
 │  Your apps (OTel SDKs) ──OTLP──▶ 127.0.0.1:4317/4318         │
 │                                     │                        │
 │  ┌─────────────── nex-agent ───────────────────────────────┐ │
 │  │ receivers: OTLP │ host metrics │ Docker (sock/npipe)    │ │
 │  │            file tail (checkpointed) │ Docker events     │ │
 │  │ enrich (host.*, container.*, service.name)              │ │
 │  │ batch ─▶ bounded queue ─▶ disk spool (cap, drop oldest) │ │
 │  │ export: OTLP/gRPC + zstd + Bearer ingest token, retry   │ │
 │  └────────────────────────────┬────────────────────────────┘ │
 └───────────────────────────────┼──────────────────────────────┘
                                 ▼  :4317 gRPC / :8080 /v1/* HTTP
 ┌──────────────────── nex-server (one container) ──────────────┐
 │ ingest ─▶ normalize ─▶ resource dedupe ─▶ log fingerprints   │
 │      │                        └─▶ span → RED / edge totals   │
 │ single writer goroutine (store.Writer, coalesced batches)    │
 │ store.TelemetryStore interface ─▶ SQLite backend (WAL,       │
 │   time-partitioned files in data_dir; meta.db control plane) │
 │ query layer (engine, PromQL) reads via the interface only    │
 │ HTTP :8080: REST API, SSE live tail, embedded dashboard      │
 │ background: rollups, retention, health scores, incident      │
 │ detection → correlation → timeline → root-cause hints        │
 │ alert rules, uptime checks → silences → notification queue   │
 └──────────────────────────────────────────────────────────────┘
```

## Key decisions

| Decision | Choice | Reason |
|---|---|---|
| Language | Go for agent, server and CLI | Static binaries, easy cross-compiling (including Windows), one toolchain. |
| Agent | Purpose-built, not an OpenTelemetry Collector build | A collector build typically uses 50–100 MB; the target is under 50 MB. |
| Wire protocol | OTLP everywhere, including agent → server | One protocol; apps can skip the agent and send straight to the server. |
| Storage | Embedded SQLite (pure-Go `modernc.org/sqlite`), behind an interface | No extra container, fits 1 GB of RAM. A ClickHouse backend can be added later for larger installs. |
| Partitioning | One SQLite file per signal per day (per month for 1m rollups) | Retention deletes whole files instead of running `DELETE` + `VACUUM`, which would stall ingest on one vCPU. |
| Dashboard | React + Vite SPA embedded in the server binary (`go:embed`) | One container, no separate web server. ~150 KB gzipped; strict CSP, no third-party requests. |
| Service map | Own layered SVG layout (`web/src/lib/graphLayout.ts`) instead of Cytoscape.js | A left-to-right dependency graph of ≤ 50 services needs ~300 lines of layout; Cytoscape would roughly triple the bundle. |

## Repository layout

```
cmd/            nex-server, nex-agent, nexctl entry points
internal/
  config/       nex.yaml schema, defaults, env overrides, validation
  cli/          shared command skeleton (run, version, config, healthcheck)
  health/       /healthz, /readyz, /version
  logging/      slog setup, rotating log file (Windows service)
  version/      build metadata (set with -ldflags)
  otlpx/        OTLP protobuf helpers (attributes, metrics, OTLP/JSON)
  otlpgrpc/     zstd compressor, pass-through codec, otlptest sink
  otlprecv/     OTLP gRPC services + HTTP /v1/* handlers (agent receiver, server ingest)
  analysis/     trace analysis, health scoring, incident root cause and timeline
  detect/       anomaly detectors (robust baselines, persistence, presets)
  sketch/       mergeable latency quantile sketch (1% relative accuracy)
  fingerprint/  log message templates and signatures
  sampling/     trace-sampling decision shared by agent (tail) and server (head)
  webui/        embeds and serves the built dashboard (SPA fallback, CSP, caching)
  server/       server wiring, background jobs
    store/      telemetry storage interface (TelemetryStore), row types, Writer queue
      sqlite/   the SQLite backend: partitioned files, schema, id caches, all telemetry SQL
      storetest/ backend conformance suite
    ingest/     OTLP -> rows, per-minute RED / edge / metric aggregation
    quota/      per-ingest-token rate limits (token buckets)
    query/      search syntax and the read-side engine
    api/        REST API, sessions, live tail
    backup/     backup archives (write, verify, restore) and rotation
    promapi/    Prometheus-compatible query API and PromQL subset (Grafana)
    auth/       tokens, users, sessions, first-run bootstrap, SSO account linking
    sso/        OpenID Connect sign-in: PKCE flow, ID token checks, role policy
      ssotest/  in-process OIDC provider for tests
    audit/      audit log of sign-ins and admin changes (docs/admin.md)
    incidents/  detection job, incident grouping and lifecycle, storage
    saved/      saved log searches and custom dashboards
    slo/        SLO definitions, budget and burn-rate evaluation
    logmetric/  log-based metrics counted at ingest
    ai/         optional Claude summaries and "ask your data" (read-only tools)
    alerts/     alert rules, silences, notification routing and log
      notify/   Slack, Discord, Teams, PagerDuty, email, webhook delivery
    uptime/     HTTP(S)/TCP uptime checks and their results
    rum/        browser monitoring beacons (/v1/rum) -> OTLP spans, logs, metrics
  agent/        agent wiring, self metrics, /stats
    collector/  host, docker, filetail, prom (Prometheus scraping), eventlog (Windows),
                kubernetes (pod logs, metadata, events, kubelet metrics)
    k8sapi/     minimal Kubernetes API client: list+watch, leases (no client-go)
    hostinfo/   host identity (also from a container via /hostfs)
    integrations/ presets: log paths, parsers, metrics endpoints, Docker images
    logparse/   severity, JSON, trace IDs, multi-line joining, nginx/postgres/... formats
    redact/     secret and PII masking before export
    pipeline/   batching, backoff, spill to spool
    spool/      on-disk buffer
    exporter/   OTLP/gRPC client
    receiver/   local OTLP endpoint
    tailsample/ tail-based trace sampling
test/bench/     agentbench, serverbench (resource benchmarks), otlpsink
scripts/e2e/    manual end-to-end checks: kind cluster, headless-Chromium RUM (not run in CI)
demo/           instrumented demo shop (separate Go module)
web/            dashboard source (React, TypeScript, Vite); web/rum: the browser monitoring script
deploy/         Dockerfile, Caddyfile, Kubernetes manifests, Helm chart (tests validate them)
configs/        nex.example.yaml (kept in sync with defaults by a test)
docs/           this documentation
```

## Health endpoints

Both programs serve:

- `GET /healthz`: liveness. Returns 200 whenever the process is serving HTTP.
  It never checks dependencies, so a slow disk can't cause a restart loop.
- `GET /readyz`: readiness. Runs every registered check ("data directory is
  writable" on both; the server also pings its storage) and returns 503 if
  any fail, listing each result.
- `GET /version`: build version, commit, Go version and platform.

The `healthcheck` subcommand probes `/healthz` on loopback; container images
use it as their `HEALTHCHECK` because the distroless base has no shell or curl.

## Server internals

### Storage layout

```
<data_dir>/meta.db                      resources, services, metric series, error
                                        fingerprints, events, users, sessions, tokens,
                                        incidents, saved searches, dashboards, SLOs,
                                        log-metric definitions, alert channels/
                                        rules/silences, notification log, uptime
                                        checks and results, audit log
<data_dir>/logs/logs-YYYYMMDD.db        log records + FTS5 full-text index
<data_dir>/spans/spans-YYYYMMDD.db      spans + one summary row per trace
<data_dir>/metrics/metrics-YYYYMMDD.db  raw metric points
<data_dir>/rollup1m/rollup1m-YYYYMMDD.db  1-minute metric rollups, RED and edge totals
<data_dir>/rollup1h/rollup1h-YYYYMM.db    1-hour rollups (built hourly from 1m)
```

Everything above except the control-plane tables is the SQLite
implementation of `store.TelemetryStore` (`internal/server/store`). Ingest,
the aggregator, the query engine, the Prometheus API and the background jobs
only use that interface, which is phrased in domain operations (write a
batch, merge rollups, search logs, scan RED rows, drop expired data, ...)
rather than SQL; `store/storetest` is the conformance suite any backend must
pass. Control-plane state (users, tokens, incidents, alert rules,
dashboards, saved searches, SLO and log-metric definitions, uptime checks)
stays in `meta.db` behind its own repositories whatever the backend. See
[Storage backends](storage-backends.md) for the interface and what a
ClickHouse backend would need.

A running server holds an exclusive lock on `<data_dir>/nex.lock`, so a
second server (or `nex-server restore`) can't use the same directory;
`nexctl` and `nex-server backup` don't need it and work alongside. Backups
copy each file with SQLite's online backup API ([Backup and restore](backup.md)).

Retention drops a whole file once its period is older than the configured
retention. Rollup timestamps are unix seconds; raw points are unix
milliseconds; logs and spans are unix nanoseconds.

### Ingest path

1. OTLP arrives over gRPC (`:4317`) or HTTP (`/v1/*`); the ingest token is
   checked (verification cached for 30s) and the request is charged to the
   token's quota; over quota it gets `RESOURCE_EXHAUSTED` / 429 whole
   ([Scaling](scaling.md)).
2. Each resource is hashed and mapped to a cached id in `meta.db`; metric
   series likewise. The id caches are bounded by the cardinality caps: past
   them, new series fold into an overflow series.
3. Logs at warning or above are **fingerprinted**: ids, numbers, IPs, quoted
   values and timestamps are masked, so repeats of one error share a signature.
4. Spans feed the **aggregator**: SERVER/CONSUMER (and root) spans add to
   per-minute RED totals with a latency sketch. A CLIENT span matched with the
   SERVER span it caused becomes an **edge** between the two services; an
   unmatched CLIENT span becomes an edge to its peer (`db.system`,
   `peer.service`, `server.address`) after 30s. Metric points feed per-minute
   rollups the same way. Sampled-out spans (agent stubs, or head-sampled on
   the server) are aggregated here and then not stored, so RED stays exact.
5. Rows go to the **writer**, the only goroutine that writes telemetry. It
   coalesces batches for up to 200ms and hands each to the backend's
   `Write` (SQLite: one transaction per partition). If
   its queue is full for 5s, the request gets `RESOURCE_EXHAUSTED` / 429 and
   the agent backs off with its data safe in the disk spool.
6. Browser beacons (`POST /v1/rum`, [browser monitoring](browser.md)) are
   validated and converted to OTLP spans, logs and metrics, then take the
   same path from step 2.
7. After commit, log rows go to live-tail subscribers. Aggregates are merged
   into the 1-minute rollup files every 15s (adding to existing rows, so data
   replayed late from an agent's spool is counted correctly).

### Why compute rollups at ingest

Building 1-minute rollups by scanning raw partitions would need a time index on
every raw table and a full scan each minute. On a 1-vCPU box that is the
largest avoidable cost, so totals are kept in memory and flushed instead. Hour
rollups are built from the much smaller minute tables.
