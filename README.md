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

> **Status: v1 feature-complete (milestone M7 of 7), early and unreleased.**
> The agent collects host, container and application telemetry; the server
> stores it, links logs to traces, and serves a dashboard: services with
> explainable health scores, a dependency map built from traces, logs with
> live tail, errors, trace waterfalls with critical path and error origins,
> metrics and infrastructure. It also opens **incidents** automatically, with
> a rule-based root cause and an evidence timeline
> ([how it works](docs/incidents.md)), and sends **alerts**: incidents, custom
> threshold rules on requests, metrics and logs, and HTTP/TCP uptime checks,
> to Slack, Discord, Teams, PagerDuty, email or webhooks, with silences and
> maintenance windows ([alerts](docs/alerts.md)). A small script on your
> website adds **browser monitoring**: page loads, Core Web Vitals and
> JavaScript errors, linked to backend traces ([browser](docs/browser.md)).
> Also: SLOs and log-based metrics, custom dashboards, a Prometheus-compatible
> API for Grafana, Kubernetes (Helm chart, DaemonSet agent), single sign-on
> (OIDC), user and token administration with an audit log, online backups,
> and optional AI incident summaries. No release has been tagged yet, so
> images and binaries are built from source.
> See the [roadmap](#roadmap).

## Quickstart

Requires Docker with Compose v2.

```sh
git clone https://github.com/xyz0kRATOS/nex.git
cd nex
docker compose up -d --build --wait
```

On first start the server creates an admin account and prints a generated
password once (set `NEX_ADMIN_PASSWORD` in `.env` to choose it instead):

```sh
docker compose logs nex-server | grep "first admin"
```

The bundled agent starts collecting this host's metrics and every container's
logs, metrics and lifecycle events right away; its ingest token is provisioned
automatically.

To see a multi-service app with traces, start the demo shop and break it:

```sh
docker compose --profile demo up -d --build
curl -X POST localhost:8082/fault -d '{"mode":"error","error_rate":0.5}'
```

Open **http://localhost:8080** and sign in as `admin@localhost`. The
[dashboard guide](docs/dashboard.md) walks through the pages.

Already use Grafana? Add nex as a **Prometheus data source**
(`http://<nex>/prometheus` with a read token): metrics, log-based metrics and
service RED data answer a PromQL subset ([docs/grafana.md](docs/grafana.md)).

For scripts, the same data is available from the [REST API](docs/api.md)
with a read token:

```sh
TOKEN=$(docker compose exec -T nex-server nexctl token create --kind read --name me)
curl -H "Authorization: Bearer $TOKEN" "localhost:8080/api/v1/services?from=now-15m"
```

Stop with `docker compose down` (data volumes are kept; add `-v` to delete them).
For HTTPS with an automatic certificate, set `NEX_DOMAIN` and
`NEX_HTTP_BIND=127.0.0.1` in `.env`, then `docker compose --profile tls up -d`.

### Monitoring other hosts

Create an ingest token and run the agent there (see [docs/agent.md](docs/agent.md)):

```sh
docker compose exec nex-server nexctl token create --kind ingest --name web-2
```

### Deploying for real

For a production install (a VPS with HTTPS, remote agents, backups,
upgrades), follow [docs/deploy.md](docs/deploy.md).

### Kubernetes

Install the server (StatefulSet) and an agent on every node (DaemonSet) with
the Helm chart in [`deploy/helm/nex`](deploy/helm/nex) or the manifests in
[`deploy/kubernetes`](deploy/kubernetes). Agents collect container logs, pod
metadata, cluster events and kubelet metrics: see
[docs/kubernetes.md](docs/kubernetes.md).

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
| 8080 | nex-server | Dashboard, REST API, OTLP/HTTP, browser monitoring script and beacons |
| 4317 | nex-server | OTLP/gRPC from agents and SDKs (ingest token required) |
| 127.0.0.1:4317/4318 | nex-agent | OTLP from local apps |
| 127.0.0.1:13133 | nex-agent | Health endpoint |
| 80, 443 | caddy (`--profile tls`) | HTTPS in front of the dashboard, with an automatic certificate |

Which of these to expose on a public server: [docs/deploy.md](docs/deploy.md#firewall-and-ports).

## Roadmap

| Milestone | Scope | Status |
|---|---|---|
| M1 | Repo scaffold, CI, compose, config, health endpoints | done |
| M2 | Agent: host + Docker metrics and logs, file tailing, OTLP receiver, disk spool | done |
| M3 | Server: OTLP ingest, SQLite storage, retention, query API, minimal demo app | done |
| M4 | Dashboard: services, logs, metrics, live tail, login | done |
| M5 | Traces: waterfall, log–trace linking, per-edge latency | done |
| M6 | Service dependency graph and health scores | done |
| M7 | Incident detection, evidence timeline, root-cause hints | done |
| after v1 | Alerts and uptime checks, SLOs and log metrics, AI summaries, Prometheus API, scaling limits and sampling, Kubernetes, browser monitoring, SSO, admin and audit log, backup and restore | done |
| next | First tagged release: binaries and ghcr.io images (the release workflow exists; no tag has been pushed) | not yet |
| later | ClickHouse storage backend for larger installs ([design](docs/storage-backends.md)) | not started |

## Documentation

- [Deploying nex: options, sizing, TLS, backups, upgrades, hardening](docs/deploy.md)
- [Installing on Linux with systemd (release binaries)](docs/linux.md)
- [Architecture](docs/architecture.md)
- [Connecting your applications (OpenTelemetry, log/trace linking)](docs/instrumentation.md)
- [Agent: what it collects, delivery guarantees, running it](docs/agent.md)
- [Integrations: nginx, Caddy, PostgreSQL, MySQL, Redis](docs/integrations.md)
- [Kubernetes: Helm chart, manifests, pod logs, metadata, events](docs/kubernetes.md)
- [Dashboard guide](docs/dashboard.md)
- [Incidents: detection, grouping, root cause](docs/incidents.md)
- [AI features (optional): incident summaries, ask your data](docs/ai.md)
- [Alerts: channels, rules, silences, uptime checks](docs/alerts.md)
- [SLOs and log-based metrics](docs/slo.md)
- [Browser monitoring (RUM): page loads, Web Vitals, JS errors](docs/browser.md)
- [REST API and search syntax](docs/api.md)
- [Grafana: Prometheus-compatible API and PromQL subset](docs/grafana.md)
- [Configuration reference](docs/config.md)
- [Administration: users, tokens, audit log, settings](docs/admin.md)
- [Scaling: ingest quotas, cardinality limits, trace sampling](docs/scaling.md)
- [Storage backends: the telemetry storage interface](docs/storage-backends.md)
- [Single sign-on (OpenID Connect): Google, Entra ID, Okta, Keycloak, Authentik](docs/sso.md)
- [Backup and restore](docs/backup.md)
- [Security notes](docs/security.md)
- Benchmarks: [agent](docs/benchmarks/agent.md), [server](docs/benchmarks/server.md)
- [Development](docs/development.md)

## License

[Apache-2.0](LICENSE)
