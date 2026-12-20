# Integrations

Integrations are presets for common software. One line of config makes the
agent tail the software's log files with a parser that understands them and
scrape its metrics endpoint:

```yaml
agent:
  integrations:
    - type: nginx
      metrics: http://127.0.0.1:8080/nginx_status   # a stub_status location
    - type: caddy                                     # logs + http://localhost:2019/metrics
    - type: postgres
      service: orders-db
      metrics: http://localhost:9187/metrics          # postgres_exporter
    - type: redis
      logs: [/data/redis/redis.log]                   # override the default paths
    - type: mysql
      logs: []                                        # metrics only, no log files
      metrics: http://localhost:9104/metrics
```

| Field | Default | |
|---|---|---|
| `type` | | `nginx`, `caddy`, `postgres`, `mysql` or `redis` |
| `service` | the type | `service.name` for its logs and metrics |
| `logs` | the preset's paths (below) | log file globs; `[]` disables log tailing |
| `metrics` | the preset's endpoint, if any | URL to scrape; `none` disables scraping |

Each entry expands into an `agent.collectors.files` entry (with `format` set
and rotated `*.gz`/`*.1` files excluded) and, when there is a metrics URL, an
`agent.collectors.prometheus.targets` entry labelled
`nex.integration=<type>`. Defaults such as the scrape interval come from
`agent.collectors.prometheus`.

**Docker containers need no configuration.** Containers whose image is one of
the names below get the matching log parser automatically; set the label
`nex.log.format` to override it (`auto` for the generic parser). To scrape a
container's metrics, label it `nex.scrape=true` (see
[agent.md](agent.md#scraping-docker-containers)).

## Presets

| Type | Default log files (Linux / Windows) | Metrics | Docker images |
|---|---|---|---|
| `nginx` | `/var/log/nginx/access.log`, `/var/log/nginx/error.log` / `C:\nginx\logs\access.log`, `error.log` | none by default: point `metrics` at a [`stub_status`](https://nginx.org/en/docs/http/ngx_http_stub_status_module.html) location (converted natively) or at [nginx-prometheus-exporter](https://github.com/nginx/nginx-prometheus-exporter) (`:9113/metrics`) | `nginx`, `nginx-unprivileged`, `openresty` |
| `caddy` | `/var/log/caddy/*.log` / `C:\caddy\logs\*.log` | `http://localhost:2019/metrics` (Caddy's admin endpoint) | `caddy` |
| `postgres` | `/var/log/postgresql/*.log` / `C:\Program Files\PostgreSQL\*\data\log\*.log` | needs [postgres_exporter](https://github.com/prometheus-community/postgres_exporter) (`:9187/metrics`) | `postgres`, `postgresql`, `postgis`, `timescaledb`, `timescaledb-ha` |
| `mysql` | `/var/log/mysql/error.log`, `/var/log/mysqld.log`, `/var/log/mariadb/mariadb.log` / `C:\ProgramData\MySQL\MySQL Server *\Data\*.err` | needs [mysqld_exporter](https://github.com/prometheus/mysqld_exporter) (`:9104/metrics`) | `mysql`, `mariadb`, `percona-server`, `mysql-server` |
| `redis` | `/var/log/redis/*.log` / `C:\Program Files\Redis\*.log` | needs [redis_exporter](https://github.com/oliver006/redis_exporter) (`:9121/metrics`) | `redis`, `valkey`, `redis-stack-server`, `keydb` |

The table is declared in `internal/agent/integrations/integrations.go`.

A metrics URL whose path ends in `/metrics` is scraped as Prometheus text;
for nginx any other path is read as a `stub_status` page.

### Running the standard exporters

PostgreSQL, MySQL and Redis do not expose Prometheus metrics themselves. Run
the community exporter next to them and point the integration at it:

```yaml
# compose.yaml
services:
  postgres-exporter:
    image: quay.io/prometheuscommunity/postgres-exporter
    environment:
      DATA_SOURCE_NAME: postgresql://monitor:secret@postgres:5432/postgres?sslmode=disable
    labels: {nex.scrape: "true", nex.scrape.port: "9187", nex.service: orders-db}
  mysqld-exporter:
    image: prom/mysqld-exporter
    command: ["--mysqld.address=mysql:3306"]
    environment: {MYSQLD_EXPORTER_PASSWORD: secret}
    labels: {nex.scrape: "true", nex.scrape.port: "9104"}
  redis-exporter:
    image: oliver006/redis_exporter
    environment: {REDIS_ADDR: redis://redis:6379}
    labels: {nex.scrape: "true", nex.scrape.port: "9121"}
```

With the labels, the agent finds the exporters by itself. Without Docker, use
`metrics:` in the integration (or a plain `prometheus.targets` entry).

### nginx stub_status

```nginx
server {
    listen 127.0.0.1:8080;
    location = /nginx_status { stub_status; }
}
```

becomes `nginx.connections_accepted`, `nginx.connections_handled`,
`nginx.requests` (counters) and `nginx.connections_current` with a `state`
attribute (`active`, `reading`, `writing`, `waiting`) — the names the
OpenTelemetry nginx receiver uses.

### Caddy metrics

Caddy serves `/metrics` on its admin endpoint (`localhost:2019`). Since Caddy
2.6, HTTP handler metrics need the `metrics` global option:

```caddyfile
{
    metrics
}
```

## Log parsers

Set per file with `agent.collectors.files[].format`, per container with
`nex.log.format`, or implicitly through an integration. A line that does not
match its format falls back to the generic parser (severity words, JSON,
trace ids), so a wrong guess never loses data. Every parser also extracts
trace context.

| Format | Understands | Severity | Attributes |
|---|---|---|---|
| `nginx` | access logs in `combined` or `common` format, optionally followed by `$request_time` (bare or as `rt=`/`request_time=`); error logs | 5xx ERROR, 4xx WARN, else INFO; error log level | `client.address`, `http.request.method`, `url.path`, `url.query`, `network.protocol.version`, `http.response.status_code`, `http.response.body.size`, `http.request.header.referer`, `user_agent.original`, `http.server.request.duration` (seconds); `process.pid` for errors |
| `postgres` | lines with the default `log_line_prefix` (`%m [%p] `) and most custom prefixes (the `LEVEL:` marker is found after any prefix) | LOG/DETAIL/HINT/STATEMENT → INFO, WARNING → WARN, ERROR, FATAL/PANIC → FATAL, DEBUGn → DEBUG | `db.system`, `postgresql.level`, `process.pid`, `db.operation.duration` (seconds, from `log_min_duration_statement`), `db.query.text` |
| `mysql` | MySQL 5.7/8.x and MariaDB error logs | System/Note → INFO, Warning → WARN, ERROR | `db.system`, `thread.id`, `mysql.error_code` (`MY-…`), `mysql.subsystem` |
| `redis` | Redis/Valkey server logs (`pid:role date level message`) | `.`/`-` DEBUG, `*` INFO, `#` WARN | `db.system`, `redis.role`, `process.pid` |
| `caddy` | Caddy's JSON logs; access log entries are flattened | 5xx ERROR, 4xx WARN, else the log level | for access logs: `client.address`, `http.request.method`, `server.address`, `url.path`, `url.query`, `http.response.status_code`, `http.server.request.duration`, `http.response.body.size` |
| `auto` | anything (default) | detected from text or JSON | JSON fields |

Timestamps are taken from the line when the format has one with a time zone
(nginx access, MySQL, Caddy, PostgreSQL with `UTC`/`GMT` or a numeric
offset). nginx error logs and Redis logs carry no zone and are read in the
agent's local time zone; PostgreSQL lines with other zone abbreviations use
the time the agent read them.

Note that nginx access logs record the request path, not a route template,
so it is reported as `url.path` rather than `http.route`.
