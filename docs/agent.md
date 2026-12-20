# nex-agent

One agent per host collects logs, metrics and traces and ships them to
nex-server over OTLP/gRPC.

```
 your apps ──OTLP──▶ receiver ─┐
 host metrics ──────────────────┤
 Docker stats/logs/events ──────┤
 log files ─────────────────────┼─▶ redaction ─▶ pipeline ─▶ exporter ─▶ nex-server
 Prometheus /metrics ───────────┤                  │  ▲
 Windows Event Log ─────────────┤                  ▼  │
 Kubernetes pods/events ────────┘
                                  disk spool (when the server is slow or down)
```

## What it collects

| Source | Default | What you get |
|---|---|---|
| **Host metrics** | on, every 10s | CPU utilization by mode, load average (Linux), memory, filesystem usage, disk and network I/O, uptime. OpenTelemetry names (`system.*`). |
| **Docker** | on, every 10s | Per-container CPU (cores and % of limit), memory (% of limit), network and disk I/O, uptime, restarts. Logs from every running container. Lifecycle events: start, exit code, OOM kill, restart, health status. |
| **Log files** | off | Lines from files matching `agent.collectors.files[].include` globs. |
| **Prometheus** | on for labelled containers | `/metrics` endpoints you list in `agent.collectors.prometheus.targets`, plus Docker containers labelled `nex.scrape=true`. See [Prometheus scraping](#prometheus-scraping). |
| **Kubernetes** | on when running in a pod | Container logs from `/var/log/pods` (CRI and json-file formats), `k8s.*` attributes from the node's pods, container restarts and OOM kills, cluster events (one elected agent), kubelet CPU/memory metrics, Prometheus scraping of annotated pods. See [kubernetes.md](kubernetes.md). |
| **Windows Event Log** | on (Windows only) | The Application and System channels; Security on request. See [Windows Event Log](#windows-event-log). |
| **Integrations** | off | Presets for nginx, Caddy, PostgreSQL, MySQL and Redis: their log files with the right parser, plus their metrics endpoint. See [integrations.md](integrations.md). |
| **OTLP receiver** | on, loopback | Anything your apps send with an OpenTelemetry SDK, on `127.0.0.1:4317` (gRPC) and `127.0.0.1:4318` (HTTP). |
| **Self metrics** | on, every 30s | The agent's own RSS, CPU, spool size and drop counters (`nex.agent.*`). |

### Log processing

Every log line, from Docker or a file, goes through the same parser:

- **Severity** is detected from text (`ERROR`, `[warn]`, `level=info`), JSON
  fields (`level`, `severity`, pino numeric levels) and panics or tracebacks.
- **JSON logs** are unpacked: the message becomes the body and other fields
  become attributes (up to 32).
- **Trace context** is extracted from `trace_id=…`, `span_id=…`, JSON
  `trace_id`/`traceId` keys and W3C `traceparent` values, so logs link to traces.
- **Multi-line records** (Java stack traces, Go panics, Python tracebacks) are
  joined into one record.
- **Known formats** get a dedicated parser: nginx access/error logs become
  `http.request.method`, `url.path`, `http.response.status_code`,
  `http.server.request.duration` and friends; PostgreSQL, MySQL and Redis
  log lines get their level, pid and timestamp. Docker containers pick the
  parser from their image (`nginx`, `postgres`, `redis`, `mysql`/`mariadb`,
  `caddy`, ...) or from the `nex.log.format` label; files use
  `agent.collectors.files[].format`. See [integrations.md](integrations.md#log-parsers).

### Service names for containers

`service.name` is taken from, in order:

1. the `nex.service` label
2. the Compose service name (`com.docker.compose.service`)
3. the container name

The Compose project becomes `service.namespace` (override with `nex.namespace`).
Add the label `nex.collect=false` to a container to exclude it entirely.

| Label | Effect |
|---|---|
| `nex.service` / `nex.namespace` | Override `service.name` / `service.namespace` |
| `nex.collect=false` | Ignore the container |
| `nex.log.format` | Log parser: `auto`, `nginx`, `postgres`, `mysql`, `redis`, `caddy` |
| `nex.scrape=true` | Scrape its Prometheus metrics (see below) |

### Where logs resume after a restart

- **Docker:** the agent stores the timestamp of the last shipped line per
  container and resumes from there. On first install it starts from "now"
  instead of replaying every container's history; containers started after
  the agent are read from their start.
- **Files:** offsets are stored together with a fingerprint of the file's
  first 1 KiB, so a restart resumes in the same file and a replaced file
  starts over. Rotation by rename, `copytruncate` and deleted files are all
  handled. Pre-existing files start at the end on first run.

## Prometheus scraping

The agent scrapes Prometheus text-format endpoints (OpenMetrics text is also
accepted) and ships the samples as OTLP metrics:

| Prometheus type | OTLP |
|---|---|
| counter | monotonic cumulative Sum (OpenMetrics `_created` samples are dropped) |
| gauge, untyped/unknown, info, stateset | Gauge |
| histogram | cumulative explicit-bucket Histogram (`le` buckets become bounds) |
| summary | Gauge `<name>` with a `quantile` attribute, plus `<name>_sum` and `<name>_count` as cumulative Sums (nex does not store OTLP summaries) |
| gaugehistogram | each sample as a Gauge |

Metric names are kept exactly as exposed (`http_requests_total` stays
`http_requests_total`) and labels become data point attributes. `NaN` and
infinite samples are skipped. A counter's start time is when the agent first
saw the series; a value that goes down starts a new series (a reset).

Every scrape also reports `up` (1 or 0), `scrape_duration_seconds` and
`scrape_samples_scraped`, so a target that is down is visible in nex.

```yaml
agent:
  collectors:
    prometheus:
      interval: 30s             # default per target
      timeout: 10s
      max_response_bytes: 4MiB  # larger bodies fail the scrape
      sample_limit: 50000       # more samples fail the scrape
      docker_discovery: true
      targets:
        - url: http://localhost:9100/metrics
          service: node-exporter       # service.name (default: host:port)
          interval: 15s
          labels: {env: prod}          # added as resource attributes
        - url: https://10.0.0.5:9443/metrics
          bearer_token_file: /etc/nex/scrape.token   # re-read every scrape
          tls:
            ca_file: /etc/nex/ca.pem
            # cert_file/key_file for mTLS, server_name, insecure_skip_verify
        - url: http://localhost:8080/nginx_status
          format: nginx_stub_status    # converted to nginx.* metrics
```

`bearer_token` can be set inline instead of `bearer_token_file`; it is a
secret and shows as `<redacted>` in `config print`. Scrapes ignore
`HTTP_PROXY`, run at most four at a time and are spread over the interval.
The resource is `service.name` plus `service.instance.id` (the target's
`host:port`) and this host's attributes.

### Scraping Docker containers

With `docker_discovery: true` (the default) and the Docker collector enabled,
containers opt in with labels:

| Label | Default | |
|---|---|---|
| `nex.scrape` | | `true` to scrape |
| `nex.scrape.port` | the only exposed port | port to scrape |
| `nex.scrape.path` | `/metrics` | |
| `nex.scrape.scheme` | `http` | or `https` |
| `nex.scrape.interval` | `agent.collectors.prometheus.interval` | e.g. `15s` |
| `nex.scrape.network` | first network alphabetically | network whose IP to use |
| `nex.scrape.format` | `prometheus` | or `nginx_stub_status` |

```yaml
services:
  api:
    image: acme/api
    labels:
      nex.scrape: "true"
      nex.scrape.port: "9090"
```

The metrics carry the container's resource (service name, container id and
image), so they line up with its logs. The agent connects to the container's
IP on the Docker network (`127.0.0.1` for `network_mode: host`), so it must be
able to reach that network: a binary on the Linux host can; an agent in a
container must share the network (or run with `network_mode: host`). On Docker
Desktop (Windows, macOS) container IPs are not reachable from the host;
publish the port and add a static target instead.

## Windows Event Log

On Windows the agent subscribes to the channels in
`agent.collectors.eventlog.channels` (default `Application` and `System`). The
setting is ignored on other platforms.

```yaml
agent:
  collectors:
    eventlog:
      enabled: true
      channels: [Application, System, Security, Microsoft-Windows-PowerShell/Operational]
```

- **Messages** are rendered with each publisher's message table, as Event
  Viewer shows them. If the provider is not installed, the body is the
  provider, event id and the raw insertion strings.
- **Severity:** Critical → FATAL (`CRITICAL`), Error → ERROR, Warning → WARN,
  Information → INFO, Verbose → DEBUG. Security events (level 0) are
  `AUDIT_FAILURE` (WARN) or `AUDIT_SUCCESS` (INFO).
- **Attributes:** `winlog.channel`, `winlog.provider.name`, `winlog.event_id`,
  `winlog.record_id`, `winlog.level`, `winlog.task`, `winlog.opcode`,
  `winlog.keywords`, `winlog.computer`, `winlog.user.sid`, `process.pid`,
  `thread.id`, and up to 32 event data fields as `winlog.event_data.<Name>`.
- **Service:** each channel is its own service, `eventlog-<channel>` (for
  example `eventlog-system`).
- **Resume:** a bookmark per channel is saved in `<data_dir>/eventlog.json`;
  after a restart the agent continues after the last shipped event. The first
  run starts with new events only.
- **Security channel:** reading it needs an administrator account or
  LocalSystem (the default for a service). Without rights the agent logs a
  warning and keeps retrying; other channels are unaffected.

## Sensitive data redaction

Before anything leaves the host, the agent masks secrets in log bodies, log
attributes and span attributes (including span events, links and status
messages). This applies to every source: Docker and file logs, the Event Log
and OTLP received from your applications. Metrics are not touched.

| Rule | Default | Matches | Becomes |
|---|---|---|---|
| `passwords` | on | `password=…`, `"passwd": "…"`, `pwd: …`, `secret=…`, `client_secret`; `scheme://user:pass@host` | `password=[REDACTED:password]` |
| `bearer_tokens` | on | `Authorization: Bearer …`/`Basic …`; `token=`, `access_token=`, `api_key=`, `x-api-key:`, `session_id=` … | `[REDACTED:token]` |
| `jwts` | on | `eyJ….eyJ….…` | `[REDACTED:jwt]` |
| `api_keys` | on | GitHub (`ghp_`, `github_pat_`), GitLab (`glpat-`), Slack (`xox?-`), Stripe (`sk_live_`), Google (`AIza`), OpenAI/Anthropic-style `sk-`, npm, SendGrid, Hugging Face | `[REDACTED:api_key]` |
| `aws_keys` | on | `AKIA…`/`ASIA…` key ids; `aws_secret_access_key=…` | `[REDACTED:aws_key]` |
| `credit_cards` | on | 13-19 digit numbers (spaces or dashes allowed) starting with 2-6 and passing the Luhn check | `[REDACTED:card]` |
| `emails` | **off** | `name@example.com` | `[REDACTED:email]` |
| `ipv4` | **off** | dotted-quad addresses | `[REDACTED:ipv4]` |

Secrets and card numbers are on by default because they are never useful in
an observability tool. Email and IP addresses are personal data, but they are
also often what you need to debug, so they are opt-in.

Attributes whose **key** names a secret (`password`, `token`, `api_key`,
`authorization`, `cookie`, `set-cookie`, … — the whole key or its last dotted
segment, so `http.request.header.authorization` counts) have their whole value
replaced with `[REDACTED]`.

```yaml
agent:
  redaction:
    enabled: true
    emails: true
    custom:
      - name: customer-id
        pattern: 'CUST-[0-9]{6}'         # RE2 syntax
        replacement: 'CUST-xxxxxx'       # default [REDACTED:<name>]; $1 refers to groups
    drop_keys: [http.request.body]       # remove these attributes
    hash_keys: [user.id, enduser.id]     # replace values with sha256:<16 hex>
    hash_salt: ""                        # secret; set it so hashes can't be looked up
```

Hashing is pseudonymization: the same value always gives the same hash, so
you can still group by user; set a `hash_salt` so short values cannot be
reversed with a dictionary. `/stats` reports how many values were redacted.

**Cost.** Every rule is a precompiled linear-time matcher (Go's RE2 engine or
a hand-written scanner) behind a cheap substring check, so no input can cause
catastrophic backtracking. Measured on one core (Ryzen 7 7735HS,
`go test -bench . -cpu 1 ./internal/agent/redact`), a typical log record with
three attributes costs about 1-2 µs with the default rules and about the same
with every rule on: at 2,000 events/s that is well under 1% of one vCPU.
Custom regexes add their own cost; keep them anchored to something specific.

## Delivery guarantees

- Data is batched per signal (2,048 items or 2 seconds by default), compressed
  with zstd and sent with the ingest token.
- If the server is unreachable or slow, batches go to the **disk spool**
  (`<data_dir>/spool`, 256 MiB by default) and are sent oldest-first once it
  recovers. Retries back off exponentially (1s to 30s, with jitter).
- On shutdown, anything still in memory is written to the spool.
- Data is dropped only if the spool is full (oldest first) or the server
  rejects a batch as malformed. Both are counted in `/stats` and
  `nex.agent.items.dropped`.
- Delivery is at-least-once: a crash between sending and recording success
  can produce a duplicate batch, never a gap.
- If the server throttles the token (`RESOURCE_EXHAUSTED`, an ingest quota),
  the batch is spooled and retried with backoff like any other retryable
  failure.
- With `agent.sampling.enabled`, traces are tail-sampled before batching:
  errors and slow traces are always kept, the rest by probability, and spans
  of dropped traces are sent as small stubs so the server's RED metrics stay
  exact. See [Scaling](scaling.md).

## Running it

### With Docker (recommended)

The bundled `compose.yaml` runs an agent next to the server. To monitor
another host, run only the agent there:

```sh
docker run -d --name nex-agent --restart unless-stopped \
  -e NEX_AGENT_SERVER_ENDPOINT=nex.example.com:443 \
  -e NEX_AGENT_SERVER_TOKEN=<ingest token> \
  -e NEX_AGENT_COLLECTORS_HOST_ROOT_PATH=/hostfs \
  -v /var/run/docker.sock:/var/run/docker.sock:ro \
  -v /:/hostfs:ro \
  -v nex-agent-data:/var/lib/nex-agent \
  ghcr.io/xyz0kratos/nex-agent:latest
```

The agent connects with TLS (`agent.server.insecure` defaults to `false`).
Port 443 is the server behind the compose `tls` profile, whose Caddy also
routes OTLP/gRPC; use `:4317` when the server has its own certificate, and
see [deploy.md](deploy.md#connecting-remote-agents) for the options.
Mounting `/` at `/hostfs` lets the agent report the host's metrics, hostname
and machine ID instead of its own container's. Set `NEX_HOSTNAME` to override
the reported host name.

The agent connects with TLS by default, but the server started by the bundled
`compose.yaml` serves OTLP/gRPC on 4317 in **plaintext** (the `tls` profile's
Caddy only fronts the dashboard port). Pick one:

- **Give the server a certificate** (`server.http.tls.cert_file`/`key_file`,
  used for both HTTP and gRPC; see [security](security.md)). If it is
  self-signed or from a private CA, mount the CA into the agent and set
  `NEX_AGENT_SERVER_CA_FILE`.
- **Plaintext over a private network or VPN** (WireGuard, Tailscale, a VPC):
  add `-e NEX_AGENT_SERVER_INSECURE=true`. The ingest token then travels
  unencrypted, so never do this across the internet.

Otherwise the agent keeps retrying with
`tls: first record does not look like a TLS handshake`, which appears in its
log and in `/stats` (`last_error`). Data waits in the spool and is sent once
the connection works.

### On Kubernetes

Run the agent as a DaemonSet with the Helm chart or the plain manifests; see
[kubernetes.md](kubernetes.md). It turns on its Kubernetes collector by
itself when it finds `KUBERNETES_SERVICE_HOST`.

### As a Linux binary

```sh
nex-agent --config /etc/nex/nex.yaml
```

The agent needs read access to the Docker socket (root or the `docker` group)
and to any log files it tails. To run it as a hardened systemd service, see
[linux.md](linux.md).

### On Windows

The Windows build collects host metrics, the Windows Event Log, log files,
OTLP from local apps and Docker Desktop containers (via the
`//./pipe/docker_engine` named pipe).

Run it as a service (from an elevated PowerShell):

```powershell
New-Item -ItemType Directory -Force C:\ProgramData\nex
# put nex.yaml in C:\ProgramData\nex\nex.yaml
sc.exe create nex-agent binPath= "C:\Program Files\nex\nex-agent.exe --config C:\ProgramData\nex\nex.yaml" start= auto
sc.exe start nex-agent
```

As a service the agent logs to `C:\ProgramData\nex\agent\nex-agent.log`
(rotated at 10 MiB).

## Observing the agent

The health listener (`127.0.0.1:13133` by default) serves:

| Endpoint | Content |
|---|---|
| `/healthz` | Liveness |
| `/readyz` | Readiness (data directory writable) |
| `/version` | Build info |
| `/stats` | Collectors, items received/sent per signal, export errors, last error, spool size, drops, redacted values, process RSS and CPU |

## Resource use

Measured numbers are in [benchmarks/agent.md](benchmarks/agent.md).
Re-run them with `go run ./test/bench/agentbench`.
