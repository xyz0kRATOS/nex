# nex

Self-hosted observability and incident investigation for teams running their
own services on a VPS, a bare Docker host or a small Kubernetes cluster.

One agent collects logs, metrics and traces. One server stores them and, when
something breaks, assembles the investigation for you: the error spike, the
matching logs, the failing traces, the resource metrics around it, a timeline,
and an explained guess at the root-cause service.

- **Small:** the agent targets under 50 MB RAM and 1% CPU at idle; the server
  targets a 1 vCPU / 1–2 GB VPS. Both claims are measured in `docs/benchmarks/`.
- **Standard:** OpenTelemetry (OTLP gRPC/HTTP) in, so any OTel SDK works.
- **Self-contained:** one `docker compose up`, embedded storage, no cloud
  account, no telemetry sent anywhere.

> **Status: early development (milestone M2 of 7).** The agent collects host
> metrics, Docker container metrics, logs and events, log files and OTLP from
> local apps, and buffers to disk. The server's ingestion and storage arrive in
> M3; until then the agent spools what it collects. See the [roadmap](#roadmap).

## Quickstart

Requires Docker with Compose v2.

```sh
git clone https://github.com/xyz0kRATOS/nex.git
cd nex
docker compose up -d --build --wait
curl http://localhost:8080/healthz
```

Stop it with `docker compose down` (data volumes are kept; add `-v` to delete them).

To put the dashboard behind HTTPS with an automatic Let's Encrypt certificate,
set `NEX_DOMAIN` and `NEX_HTTP_BIND=127.0.0.1` in `.env`, then
`docker compose --profile tls up -d`.

## Configuration

nex reads one file, `nex.yaml`, shared by the server and the agent, and any
value can be overridden with a `NEX_*` environment variable. Start from
[`configs/nex.example.yaml`](configs/nex.example.yaml), which lists every
option with its default. Full reference: [docs/config.md](docs/config.md).

```sh
nex-server config print     # effective config, secrets redacted
nex-server config validate
```

## Ports

| Port | Component | Purpose |
|---|---|---|
| 8080 | nex-server | Dashboard, REST API, OTLP/HTTP |
| 4317 | nex-server | OTLP/gRPC from agents (published from M3) |
| 127.0.0.1:4317/4318 | nex-agent | OTLP from local apps |
| 127.0.0.1:13133 | nex-agent | Health endpoint |

## Roadmap

| Milestone | Scope | Status |
|---|---|---|
| M1 | Repo scaffold, CI, compose, config, health endpoints | done |
| M2 | Agent: host + Docker metrics and logs, file tailing, OTLP receiver, disk spool | done |
| M3 | Server: OTLP ingest, SQLite storage, retention, query API, minimal demo app | next |
| M4 | Dashboard: services, logs, metrics, live tail, login | planned |
| M5 | Traces: waterfall, log–trace linking, per-edge latency | planned |
| M6 | Service dependency graph and health scores | planned |
| M7 | Incident detection, evidence timeline, root-cause hints | planned |

## Documentation

- [Architecture](docs/architecture.md)
- [Agent: what it collects, delivery guarantees, running it](docs/agent.md)
- [Configuration reference](docs/config.md)
- [Security notes](docs/security.md)
- [Benchmarks](docs/benchmarks/agent.md)
- [Development](docs/development.md)

## License

[Apache-2.0](LICENSE)
