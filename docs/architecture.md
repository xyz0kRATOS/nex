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
 │ single writer goroutine (batched transactions)               │
 │ SQLite (WAL), time-partitioned files in data_dir             │
 │ query layer (fans out across partitions, merges)             │
 │ HTTP :8080: REST API, SSE live tail, embedded dashboard      │
 │ background: rollups, retention, health scores, incident      │
 │ detection → correlation → timeline → root-cause hints        │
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
| Dashboard | React + Vite SPA embedded in the server binary | One container, no separate web server. |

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
  server/       server wiring (ingest, storage, query, API from M3)
  agent/        agent wiring, self metrics, /stats
    collector/  host, docker, filetail
    hostinfo/   host identity (also from a container via /hostfs)
    logparse/   severity, JSON, trace IDs, multi-line joining
    pipeline/   batching, backoff, spill to spool
    spool/      on-disk buffer
    exporter/   OTLP/gRPC client
    receiver/   local OTLP endpoint
test/bench/     agentbench (resource benchmark), otlpsink
deploy/         Dockerfile, Caddyfile
configs/        nex.example.yaml (kept in sync with defaults by a test)
docs/           this documentation
```

## Health endpoints

Both programs serve:

- `GET /healthz`: liveness. Returns 200 whenever the process is serving HTTP.
  It never checks dependencies, so a slow disk can't cause a restart loop.
- `GET /readyz`: readiness. Runs every registered check (currently "data
  directory is writable") and returns 503 if any fail, listing each result.
- `GET /version`: build version, commit, Go version and platform.

The `healthcheck` subcommand probes `/healthz` on loopback; container images
use it as their `HEALTHCHECK` because the distroless base has no shell or curl.
