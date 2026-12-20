# nex-agent

One agent per host collects logs, metrics and traces and ships them to
nex-server over OTLP/gRPC.

```
 your apps ──OTLP──▶ receiver ─┐
 host metrics ──────────────────┤
 Docker stats/logs/events ──────┼─▶ pipeline ─▶ exporter ─▶ nex-server
 log files ─────────────────────┘     │  ▲
                                      ▼  │
                                  disk spool (when the server is slow or down)
```

## What it collects

| Source | Default | What you get |
|---|---|---|
| **Host metrics** | on, every 10s | CPU utilization by mode, load average (Linux), memory, filesystem usage, disk and network I/O, uptime. OpenTelemetry names (`system.*`). |
| **Docker** | on, every 10s | Per-container CPU (cores and % of limit), memory (% of limit), network and disk I/O, uptime, restarts. Logs from every running container. Lifecycle events: start, exit code, OOM kill, restart, health status. |
| **Log files** | off | Lines from files matching `agent.collectors.files[].include` globs. |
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

### Service names for containers

`service.name` is taken from, in order:

1. the `nex.service` label
2. the Compose service name (`com.docker.compose.service`)
3. the container name

The Compose project becomes `service.namespace` (override with `nex.namespace`).
Add the label `nex.collect=false` to a container to exclude it entirely.

### Where logs resume after a restart

- **Docker:** the agent stores the timestamp of the last shipped line per
  container and resumes from there. On first install it starts from "now"
  instead of replaying every container's history; containers started after
  the agent are read from their start.
- **Files:** offsets are stored together with a fingerprint of the file's
  first 1 KiB, so a restart resumes in the same file and a replaced file
  starts over. Rotation by rename, `copytruncate` and deleted files are all
  handled. Pre-existing files start at the end on first run.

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
  -e NEX_AGENT_SERVER_ENDPOINT=nex.example.com:4317 \
  -e NEX_AGENT_SERVER_TOKEN=<ingest token> \
  -e NEX_AGENT_COLLECTORS_HOST_ROOT_PATH=/hostfs \
  -v /var/run/docker.sock:/var/run/docker.sock:ro \
  -v /:/hostfs:ro \
  -v nex-agent-data:/var/lib/nex-agent \
  ghcr.io/xyz0kratos/nex-agent:latest
```

Mounting `/` at `/hostfs` lets the agent report the host's metrics, hostname
and machine ID instead of its own container's. Set `NEX_HOSTNAME` to override
the reported host name.

### As a Linux binary

```sh
nex-agent --config /etc/nex/nex.yaml
```

The agent needs read access to the Docker socket (root or the `docker` group)
and to any log files it tails.

### On Windows

The Windows build collects host metrics, log files, OTLP from local apps and
Docker Desktop containers (via the `//./pipe/docker_engine` named pipe).
Windows Event Log is not collected yet.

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
| `/stats` | Collectors, items received/sent per signal, export errors, last error, spool size, drops, process RSS and CPU |

## Resource use

Measured numbers are in [benchmarks/agent.md](benchmarks/agent.md).
Re-run them with `go run ./test/bench/agentbench`.
