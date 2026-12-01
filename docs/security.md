# Security notes

## Network exposure

| Port | Default bind | Notes |
|---|---|---|
| nex-server 8080 | all interfaces (compose publishes it) | Dashboard and API. Put it behind TLS (the compose `tls` profile or your own proxy) before exposing it to the internet. Set `NEX_HTTP_BIND=127.0.0.1` when a local proxy fronts it. |
| nex-server 4317 | not published until M3 | OTLP/gRPC ingest. Requires an ingest token (M3). |
| nex-agent 4317/4318 | `127.0.0.1` | Local OTLP receiver. In compose it listens on the private compose network only. |
| nex-agent 13133 | `127.0.0.1` | Health and stats. Never expose it publicly. |

## The Docker socket

The agent reads `/var/run/docker.sock` to discover containers and read their
stats, logs and events. It only issues read requests (`GET`), but **access to
the Docker API is equivalent to root on the host**: anything that can talk to
the socket can start privileged containers. The `:ro` mount flag does not
change that, because it only applies to the socket file, not the API.

Mitigations if this matters in your environment:

- Run the agent only on hosts you control, from an image you trust.
- Put a read-only Docker API proxy (one that only allows `GET` on
  `/containers`, `/events` and `/_ping`) between the agent and the socket, and
  point `agent.collectors.docker.endpoint` at it (`tcp://proxy:2375`).
- Disable the Docker collector (`agent.collectors.docker.enabled: false`) and
  send telemetry via OTLP only.

## Host filesystem mount

Mounting `/` at `/hostfs` read-only lets the agent report host metrics,
hostname and machine ID from inside a container. The agent reads only
`/proc`, `/sys`, `/etc/hostname`, `/etc/machine-id` and filesystem usage
(`statfs`) of mount points. Omit the mount and the agent reports its own
container's view instead.

## Secrets

- The agent's ingest token (`agent.server.token`) and the bootstrap admin
  password are redacted from `config print` and never logged.
- Prefer environment variables (from an uncommitted `.env`) over writing
  secrets into `nex.yaml`.
- The agent sends the token as `authorization: Bearer …` gRPC metadata. Use
  TLS (`agent.server.insecure: false`, the default) for agents outside a
  private network.

## Container users

- nex-server runs as the distroless `nonroot` user (UID 65532).
- nex-agent runs as root inside its container because it needs the Docker
  socket and host `/proc`. Its root filesystem contains only the static binary.
