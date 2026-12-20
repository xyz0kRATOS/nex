# Deploying nex

This page is the decision guide and production checklist: which way to run
nex, how big a machine, what to expose, and how to keep it backed up,
upgraded and safe. The [README quickstart](../README.md#quickstart) is the
five-minute local trial; this is the install you keep.

**Short answer:** for most teams, run nex on **one small Linux VPS with
Docker Compose and the `tls` profile** (Caddy with an automatic certificate
in front of the server), run **nex-agent on every other host** pointed at
`nex.example.com:443`, and **pull a backup off the box every night**. The
[VPS walkthrough](#vps-walkthrough) below does exactly that.

## Contents

- [Options](#options)
- [Why one small server is the right default](#why-one-small-server-is-the-right-default)
- [Images and binaries: what is published](#images-and-binaries-what-is-published)
- [Sizing](#sizing)
- [VPS walkthrough](#vps-walkthrough)
- [DNS and TLS](#dns-and-tls)
- [Firewall and ports](#firewall-and-ports)
- [First sign-in and tokens](#first-sign-in-and-tokens)
- [Connecting remote agents](#connecting-remote-agents)
- [Backups and offsite copies](#backups-and-offsite-copies)
- [Upgrades and rollback](#upgrades-and-rollback)
- [Monitoring nex itself](#monitoring-nex-itself)
- [Single sign-on](#single-sign-on)
- [Security checklist](#security-checklist)
- [Alternative: binaries and systemd](#alternative-binaries-and-systemd)
- [Alternative: Kubernetes](#alternative-kubernetes)

## Options

Everything below ships in this repository:

| Option | What it is | Where agents run | Pick it when |
|---|---|---|---|
| **Docker Compose, single host** ([`compose.yaml`](../compose.yaml)) with `--profile tls` | nex-server, a local nex-agent and Caddy (HTTPS, automatic certificate) on one machine | The bundled agent covers the nex host itself; every other host runs the agent container or binary | **Default.** A VPS or a spare Linux box; you monitor VMs, Docker hosts or a small cluster. |
| **Release binaries + systemd** | nex-server and nex-agent as plain processes; your own reverse proxy for TLS | The agent binary (Linux, Windows) or container on every host | You don't want Docker on the nex host, or you already run a proxy and config management. |
| **Kubernetes** ([`deploy/kubernetes`](../deploy/kubernetes) or the Helm chart [`deploy/helm/nex`](../deploy/helm/nex)) | nex-server as a one-replica StatefulSet with a PVC; nex-agent as a DaemonSet | A DaemonSet agent on every node; hosts outside the cluster run the agent as above | The things you monitor run in Kubernetes and you'd rather operate nex there too. |

In every option the moving parts are the same: one nex-server with its data
directory, and one nex-agent per host (or node) that collects locally and
ships over OTLP/gRPC with an ingest token. Applications send OTLP to the
agent on their own host, never across the network ([instrumentation.md](instrumentation.md)).

## Why one small server is the right default

nex is built as a single node ([architecture.md](architecture.md)):

- **Storage is embedded SQLite on local disk**: one file per signal per day
  plus `meta.db`, written by a single writer. There is no clustering and no
  replication; the server takes a lock on its data directory, so a second
  server can't share it. The Kubernetes StatefulSet runs exactly one replica
  for the same reason. Kubernetes therefore buys you scheduling and a
  familiar toolchain, **not** high availability.
- **It is sized for one small machine**: the design target is a 1 vCPU / 2 GB
  server handling about 2,000 events per second for up to roughly 50
  services. The benchmark ([benchmarks/server.md](benchmarks/server.md))
  sustains 2,000 events/s at about 7% of one core and 157 MiB of process
  memory.
- **Data must sit on a local, persistent disk.** SQLite over NFS or other
  network filesystems is not supported; a VPS's local SSD (or a block volume
  attached to it) is exactly right.
- **The failure story is backups**, not failover: if the machine dies,
  you start a new one and restore the last backup (minutes). Agents keep
  buffering to their disk spool (256 MiB by default per host) while the
  server is away and send the backlog when it is back, so a short outage
  delays data rather than losing it.

Given that, the simplest thing that is fully supported is a single VPS with
Compose: one `docker compose up`, the certificate handled by Caddy, upgrades
with `git pull` and a rebuild, and backups with one command.

**Choose Kubernetes instead** when your workloads already run in a cluster
and your team deploys everything through it. You need the agent DaemonSet
in the cluster anyway to collect pod logs, pod metadata, cluster events and
kubelet metrics; the server can run in the same cluster (StatefulSet + PVC)
or stay on a VPS with the cluster's agents pointed at it
([below](#alternative-kubernetes)). If the cluster is the thing you most
want to observe, keeping the server **outside** it means you can still see
what happened when the cluster itself is in trouble.

## Images and binaries: what is published

**Nothing is published yet.** The release workflow
([`.github/workflows/release.yml`](../.github/workflows/release.yml)) runs
when a `vX.Y.Z` tag is pushed, and no tag has been pushed so far. Until then
you build from source:

| You need | Build it with |
|---|---|
| Server and agent images for Compose | `docker compose build` (or `up --build`): tags `ghcr.io/xyz0kratos/nex-server:${NEX_VERSION:-dev}` and `ghcr.io/xyz0kratos/nex-agent:${NEX_VERSION:-dev}` locally |
| Images for another host or a cluster | `docker build -f deploy/docker/Dockerfile --target server -t REGISTRY/nex-server:TAG .` (and `--target agent`), then `docker push` to a registry you control, or `docker save \| ssh host docker load` |
| Binaries | `task build` (Go 1.26 and Node 22: the dashboard is embedded) puts `nex-server`, `nex-agent` and `nexctl` in `./bin`. Plain `go build ./cmd/...` works without Node but serves a "dashboard not built" page. |

The images are multi-stage builds from source, so a VPS with 2 GB of RAM can
build them (the first build takes several minutes, mostly `npm ci` and the
Go build). To build elsewhere for an arm64 VPS, add `--platform linux/arm64`.

Once a release is tagged, it publishes:

- images `ghcr.io/xyz0kratos/nex-server` and `ghcr.io/xyz0kratos/nex-agent`
  for linux/amd64 and linux/arm64, tagged `X.Y.Z`, `X.Y` and `latest`;
- archives on the GitHub release: `nex-server` for Linux (amd64, arm64),
  `nex-agent` and `nexctl` for Linux (amd64, arm64) and Windows (amd64),
  with `checksums.txt`.

Then set `NEX_VERSION=X.Y.Z` in `.env` and `docker compose pull` instead of
building. The Kubernetes manifests reference `:latest` and the Helm chart
defaults to its `appVersion` (`latest`): pin a version tag in production.

## Sizing

### Server

| | Minimum | Comfortable | Why |
|---|---|---|---|
| CPU | 1 vCPU | 2 vCPU | Steady ingest is cheap (2,000 events/s: ~7% of a core); the headroom is for long dashboard queries, Grafana, backups (one core for seconds to minutes) and image builds. |
| RAM | 1 GB | 2 GB | Server process ~150-200 MiB; the rest is SQLite page cache (faster queries), Caddy and the local agent. |
| Disk | see below | SSD | Local SSD or a block volume; never a network filesystem. |

### Disk and retention

Measured density is about **200 bytes per event** on disk, indexes, full-text
search and rollups included ([benchmarks/server.md](benchmarks/server.md#storage)).
An "event" is a log record, a span or a metric point. So:

```
disk ≈ average events/s × 86,400 × 200 B × days kept
     ≈ average events/s × 17 MB per day
```

| Average events/s | Per day | 7 days |
|---|---|---|
| 50 | 0.8 GiB | 6 GiB |
| 200 | 3.2 GiB | 23 GiB |
| 500 | 8.1 GiB | 57 GiB |
| 2,000 | 32 GiB | 227 GiB |

Use the **average** rate, not the peak. Retention is per signal
(`server.retention`, [config.md](config.md)): logs 7 days, traces 3 days,
raw metrics 7 days, 1-minute rollups 30 days and 1-hour rollups 365 days by
default. Rollups are small; logs usually dominate. Old days are deleted as
whole files, so usage plateaus once the retention window is full.

Add room for:

- **Backups on the same disk**: an archive is about a third of the data
  size. Scheduled backups keep 7 by default (`server.backup.keep`), which is
  over twice the data size if they are full backups. Keep fewer, use
  `server.backup.meta_only`, or ship them off the box
  ([below](#backups-and-offsite-copies)).
- A backup in progress stages one file at a time: the largest daily file
  plus the archive being written.
- Docker images and build cache (a few GB) and 15-20% free space.

Example: 30 services producing 150 events/s on average, default retention:
about 17 GB of telemetry, plus 3 local backups (~17 GB), plus the system:
a 50 GB disk. Watch `storage` in `GET /api/v1/status` (or **Admin,
Settings**) for real numbers after a week.

### Agents

Each agent targets under 50 MB of RAM and 1% CPU at idle (measured ~19 MiB
RSS idle and ~40 MiB at 1,000 log lines/s, [benchmarks/agent.md](benchmarks/agent.md)),
plus up to `agent.pipeline.spool_max_bytes` (256 MiB) of disk for buffering
while the server is unreachable.

## VPS walkthrough

Any provider, any Ubuntu 24.04 (or Debian 12) VPS with a public IPv4
address. Replace `nex.example.com` with your hostname.

**1. DNS.** Create an `A` record (and `AAAA` if the VPS has IPv6) for
`nex.example.com` pointing at the VPS. Wait until `dig +short
nex.example.com` answers with its address.

**2. Firewall.** Allow only SSH, HTTP and HTTPS in the provider's firewall
(security group) and on the host:

```sh
sudo ufw allow OpenSSH && sudo ufw allow 80/tcp && sudo ufw allow 443/tcp && sudo ufw enable
```

Docker publishes ports through its own iptables rules, which bypass `ufw`.
That is why step 4 binds the server's own ports to `127.0.0.1` instead of
relying on the host firewall. See [Firewall and ports](#firewall-and-ports).

**3. Docker and the source.**

```sh
curl -fsSL https://get.docker.com | sudo sh     # Docker Engine + Compose v2
sudo usermod -aG docker "$USER" && newgrp docker
git clone https://github.com/xyz0kRATOS/nex.git ~/nex && cd ~/nex
git checkout main                               # or a release tag, once there is one
```

**4. Settings.** `.env` holds the variables `compose.yaml` itself uses (see
[`.env.example`](../.env.example)); it is git-ignored.

```sh
cat > .env <<EOF
NEX_DOMAIN=nex.example.com
NEX_HTTP_BIND=127.0.0.1
NEX_OTLP_BIND=127.0.0.1
NEX_ADMIN_EMAIL=you@example.com
NEX_ADMIN_PASSWORD=$(openssl rand -base64 18)
NEX_VERSION=$(git describe --tags --always)
EOF
chmod 600 .env
grep NEX_ADMIN_PASSWORD .env        # note it, or leave it empty to have one printed once in the log
```

`NEX_HTTP_BIND` and `NEX_OTLP_BIND` keep ports 8080 and 4317 on loopback:
browsers and agents come in through Caddy on 443.

Any other setting ([config.md](config.md)) is a `NEX_*` variable that has to
reach the container. `compose.yaml` only passes the variables it names, so
put the rest in a second, git-ignored file and add it with a
`compose.override.yaml`, which Compose reads automatically:

```sh
cat > compose.override.yaml <<'EOF'
services:
  nex-server:
    env_file: .env.server
EOF
cat > .env.server <<'EOF'
NEX_SERVER_HTTP_PUBLIC_URL=https://nex.example.com
NEX_SERVER_BACKUP_ENABLED=true
NEX_SERVER_BACKUP_KEEP=3
EOF
chmod 600 .env.server
```

(Alternatively mount a `nex.yaml` at `/etc/nex/nex.yaml` in the server
container: the server reads it when present.)

**5. Start.**

```sh
docker compose --profile tls up -d --build --wait
```

The first run builds both images (several minutes). Caddy then obtains a
certificate for `NEX_DOMAIN` (ports 80 and 443 must be reachable from the
internet). If you left `NEX_ADMIN_PASSWORD` empty, copy the generated
password now: it is printed once, and the log is gone when the container is
recreated in the next step.

```sh
docker compose logs nex-server | grep -i "first admin"
```

**6. Trust the proxy.** Every request now reaches the server from Caddy's
address on the compose network. Tell the server to believe Caddy's
`X-Forwarded-For`, so login rate limiting and the audit log see real client
addresses:

```sh
echo "NEX_SERVER_HTTP_TRUSTED_PROXIES=$(docker network inspect nex_default -f '{{range .IPAM.Config}}{{.Subnet}}{{end}}')" >> .env.server
docker compose --profile tls up -d --wait
```

**7. Verify.**

```sh
curl -fsS https://nex.example.com/healthz      # {"status":"ok",...}
curl -fsS https://nex.example.com/readyz       # data_dir and storage "ok"
docker compose ps                              # nex-server and nex-agent "healthy", caddy "Up"
```

Open `https://nex.example.com`, sign in with `NEX_ADMIN_EMAIL` and the
password, and check that **Infrastructure** shows the VPS itself (the
bundled agent). Continue with [first sign-in](#first-sign-in-and-tokens),
[remote agents](#connecting-remote-agents) and
[backups](#backups-and-offsite-copies).

From now on, always pass `--profile tls` to `docker compose up`; without
it, Caddy is neither started nor updated. (Or add `COMPOSE_PROFILES=tls` to
`.env`.)

## DNS and TLS

- The `tls` profile runs Caddy ([`deploy/caddy/Caddyfile`](../deploy/caddy/Caddyfile))
  for `NEX_DOMAIN`. It gets and renews a Let's Encrypt (or ZeroSSL)
  certificate by itself; ports 80 and 443 must be reachable from the
  internet for the ACME challenge. Certificates live in the `caddy-data`
  volume; keep it to avoid re-issuing on every recreate.
- Caddy forwards `X-Forwarded-Proto`, so session cookies are `Secure`.
- Port 443 carries everything: the dashboard and API, OTLP/HTTP (`/v1/*`),
  browser beacons (`/v1/rum`) and **OTLP/gRPC**, which Caddy routes to the
  server's gRPC listener. Remote agents therefore use
  `nex.example.com:443` with ordinary TLS verification.
- `NEX_DOMAIN=localhost` makes Caddy use its own local CA (browsers warn).
  For a host on a private network without public DNS, give Caddy a
  certificate you issue yourself or keep it on a VPN (below).
- Without Caddy, nex-server can terminate TLS itself:
  `server.http.tls.cert_file` and `key_file` apply to both the HTTP port
  and OTLP/gRPC. It reads the files at startup only, so restart it after a
  renewal.

## Firewall and ports

| Port | Exposure | Carries |
|---|---|---|
| 443/tcp | **public** | Caddy: dashboard, API, OTLP/HTTP and OTLP/gRPC from agents and SDKs, RUM beacons and script, `/healthz` and `/readyz` |
| 80/tcp | **public** | Caddy: ACME challenge and redirect to HTTPS |
| 22/tcp | your addresses only | SSH |
| 8080/tcp | **loopback** (`NEX_HTTP_BIND=127.0.0.1`) | nex-server HTTP, plaintext |
| 4317/tcp | **loopback** (`NEX_OTLP_BIND=127.0.0.1`), or a private network only | nex-server OTLP/gRPC, plaintext unless the server has its own certificate |
| 13133/tcp | loopback inside each agent | agent health and `/stats`: never expose |
| 4317/4318 on agents | loopback (or the compose network) | OTLP from local apps |

Agents and SDKs only make outbound connections; no inbound port is needed
on monitored hosts. Docker's published ports bypass `ufw`/`firewalld`
input rules, so control them with the `*_BIND` variables (or the provider's
firewall), not only the host firewall. Details:
[security.md](security.md#network-exposure).

## First sign-in and tokens

- The first admin (`NEX_ADMIN_EMAIL`, default `admin@localhost`) is created
  only when the database is empty. Its password is `NEX_ADMIN_PASSWORD`, or
  a generated one printed once in the server log (`created the first admin
  user`). Changing these variables later has no effect; use `nexctl user
  passwd` instead.
- Create a personal account for everyone (**Admin, Users**, or `nexctl user
  create`); give `admin` only to the people who manage alerting, tokens and
  users ([admin.md](admin.md)).
- The bundled agent's ingest token is provisioned automatically (a file on
  a shared volume). Everything else gets its own token:

```sh
docker compose exec nex-server nexctl token create --kind ingest --name web-1    # nexi_: one per host or environment
docker compose exec nex-server nexctl token create --kind read   --name grafana  # nexr_: Grafana, scripts
docker compose exec nex-server nexctl token create --kind backup --name offsite  # nexk_: backup downloads only
docker compose exec nex-server nexctl token create --kind browser --name shop \
  --service shop-web --origin https://shop.example.com                           # nexb_: public, RUM only
```

The secret is printed once; only its hash is stored. Revoke with `nexctl
token revoke PREFIX` (effective within 30 s). All `nexctl` commands:
[admin.md](admin.md#nexctl).

## Connecting remote agents

On each host to monitor, create an ingest token (above) and run the agent.
With Docker ([agent.md](agent.md#with-docker-recommended)):

```sh
docker run -d --name nex-agent --restart unless-stopped \
  -e NEX_AGENT_SERVER_ENDPOINT=nex.example.com:443 \
  -e NEX_AGENT_SERVER_TOKEN=nexi_... \
  -e NEX_AGENT_COLLECTORS_HOST_ROOT_PATH=/hostfs \
  -v /var/run/docker.sock:/var/run/docker.sock:ro \
  -v /:/hostfs:ro \
  -v nex-agent-data:/var/lib/nex-agent \
  ghcr.io/xyz0kratos/nex-agent:dev
```

(Until images are published, build the agent image on the host, or `docker
save` it from the nex host and `docker load` it there; see
[images](#images-and-binaries-what-is-published).)

Three ways to secure the connection, best first:

1. **TLS through Caddy (the default above).** `agent.server.insecure` is
   `false` by default, so the agent verifies `nex.example.com`'s public
   certificate. The token travels encrypted. Nothing but 443 is open.
2. **A private network** (a cloud VPC, WireGuard, Tailscale): bind 4317 to
   the private address (`NEX_OTLP_BIND=10.0.0.5`) and set
   `NEX_AGENT_SERVER_ENDPOINT=10.0.0.5:4317` and
   `NEX_AGENT_SERVER_INSECURE=true` on the agents. Plaintext is acceptable
   only because the network itself is encrypted and private.
3. **TLS on the server itself** (no proxy): `server.http.tls` certificates;
   agents use `:4317` and `agent.server.ca_file` for a private CA.

Never send an ingest token in plaintext over the internet. Applications on
monitored hosts send to their local agent; if an app must send straight to
the server, use `https://nex.example.com` (OTLP/HTTP or gRPC) with
`authorization=Bearer nexi_...` ([instrumentation.md](instrumentation.md)).

Windows hosts: the agent runs as a service ([agent.md](agent.md#on-windows)).
Kubernetes clusters: the agent DaemonSet ([below](#alternative-kubernetes)).
Per-token rate limits help when a token goes to a team you don't fully
trust ([scaling.md](scaling.md#ingest-quotas)).

## Backups and offsite copies

All state is the server's data directory (the `nex-data` volume):
`meta.db` (users, tokens, rules, dashboards, incidents...) and the telemetry
files. Backups are online and consistent; restore is offline. Full
details: [backup.md](backup.md).

A good default:

1. **Scheduled local backups** for quick restores: `NEX_SERVER_BACKUP_ENABLED=true`
   (daily into the volume's `backups/`), `NEX_SERVER_BACKUP_KEEP=3`, or
   `NEX_SERVER_BACKUP_META_ONLY=true` if disk is tight.
2. **A nightly offsite pull**, from a machine that is not the VPS, with a
   backup token over HTTPS:

   ```sh
   # on the backup host (nexctl from the release archive, or built with task build)
   NEX_BACKUP_TOKEN=nexk_... nexctl backup --server https://nex.example.com \
     --out /srv/backups/nex-$(date +%F).tar.gz     # verified as it downloads
   ```

   Schedule it with cron or a systemd timer ([backup.md](backup.md#examples))
   and prune old files. Or encrypt and push to object storage:
   `nexctl backup ... --out - | age -r KEY | rclone rcat remote:nex/$(date +%F).tar.gz.age`.
3. **Keep the configuration separately**: `.env`, `.env.server`,
   `compose.override.yaml` (or `nex.yaml`) and any certificates are not in
   the archive.
4. **Run a restore drill** after setting this up and after upgrades
   ([backup.md](backup.md#restore-drill)).

Restoring on a fresh VPS: repeat the walkthrough up to step 4, then:

```sh
docker compose build                          # until images are published
docker compose run --rm -T --no-deps nex-server restore --from - --force < nex-2026-12-20.tar.gz
docker compose --profile tls up -d --wait
```

Your recovery point is the last offsite backup; agents fill in what they
spooled meanwhile, up to their spool size.

## Upgrades and rollback

Upgrades are a rebuild (or, once published, a pull) and a restart; the
server migrates its database files at startup. Agents and server talk
standard OTLP, so they can be upgraded independently, server first.

```sh
cd ~/nex
docker compose exec -T nex-server nex-server backup --out - > ~/nex-pre-upgrade.tar.gz
git fetch && git checkout <new tag or commit>
sed -i "s/^NEX_VERSION=.*/NEX_VERSION=$(git describe --tags --always)/" .env
docker compose --profile tls up -d --build --wait
curl -fsS https://nex.example.com/version
```

Setting `NEX_VERSION` per version tags each build separately, so the
previous images stay on the host for a rollback. Downtime is the restart
(seconds); agents spool meanwhile.

**Rollback:** schema migrations only go forward, and an older server does
not refuse files a newer one has migrated. The safe rollback is the old
version **plus** the pre-upgrade backup (telemetry received since the
upgrade is lost):

```sh
git checkout <previous ref>
sed -i "s/^NEX_VERSION=.*/NEX_VERSION=<previous version>/" .env
docker compose stop nex-server
docker compose run --rm -T --no-deps nex-server restore --from - --force < ~/nex-pre-upgrade.tar.gz
docker compose --profile tls up -d --wait
```

`restore --force` moves the current data aside into `pre-restore-<time>/`
in the volume rather than deleting it; remove that once you're satisfied.

Kubernetes: `helm upgrade` with a new `image.tag` (back up first, as above,
with `kubectl exec ... nex-server backup --out -`). Binaries: replace the
files and `systemctl restart`.

## Monitoring nex itself

- **From outside:** an external uptime monitor (any hosted checker, or a
  second nex) on `https://nex.example.com/readyz`. nex can't page you about
  its own outage.
- **Inside nex:** the bundled agent ships the nex containers' logs, metrics
  and restarts like any other service, and the VPS's host metrics. Add an
  alert rule for disk usage on the nex host (`system.filesystem.utilization`
  over 0.85, [alerts.md](alerts.md#examples)), and send incidents to a
  channel.
- **Server status:** `GET /api/v1/status` (or **Admin, Settings**): storage
  bytes per area, writer queue, ingest counters (throttled, dropped,
  out of range, cardinality overflow), per-token quotas, the last scheduled
  backup, and process RSS.
- **Agents:** each host appears on **Infrastructure**; on the host, the
  agent's `127.0.0.1:13133/stats` shows export errors, spool size and drops
  ([agent.md](agent.md#observing-the-agent)).
- **Logs:** `docker compose logs nex-server` (JSON; `NEX_LOG_LEVEL=debug`
  for more).

## Single sign-on

Optional OpenID Connect sign-in with Google, Microsoft Entra ID, Okta,
Keycloak, Authentik or any OIDC provider ([sso.md](sso.md)). For this setup:

1. Register the redirect URL `https://nex.example.com/api/v1/auth/oidc/callback`
   with the provider.
2. Add to `.env.server`: `NEX_SERVER_HTTP_PUBLIC_URL=https://nex.example.com`,
   `NEX_SERVER_AUTH_OIDC_ENABLED=true`, `NEX_SERVER_AUTH_OIDC_ISSUER=...`,
   `NEX_SERVER_AUTH_OIDC_CLIENT_ID=...`, `NEX_OIDC_CLIENT_SECRET=...`, and
   restrict who gets in (`NEX_SERVER_AUTH_OIDC_ALLOWED_EMAIL_DOMAINS`,
   `NEX_SERVER_AUTH_OIDC_ADMIN_GROUPS`).
3. `docker compose --profile tls up -d`, sign in with SSO, then consider
   `NEX_SERVER_AUTH_OIDC_PASSWORD_LOGIN=false`. Recovery if the provider
   breaks: [break glass](sso.md#break-glass) with `nexctl` on the host.

## Security checklist

Before you rely on it ([security.md](security.md) has the details):

- [ ] Dashboard only over HTTPS (`--profile tls`); `NEX_HTTP_BIND=127.0.0.1`.
- [ ] 4317 not reachable from the internet (`NEX_OTLP_BIND=127.0.0.1` or a
      private address); agents connect via 443 with TLS verification on.
- [ ] Provider firewall: only 22 (your addresses), 80 and 443.
- [ ] `NEX_SERVER_HTTP_TRUSTED_PROXIES` set to the compose subnet, so login
      rate limits and audit entries see real client addresses.
- [ ] `NEX_SERVER_HTTP_PUBLIC_URL` set (links in notifications, SSO).
- [ ] The generated first admin password changed or stored in a password
      manager; one account per person; few admins.
- [ ] One ingest token per host or environment; revoke tokens of
      decommissioned hosts; rate limits for tokens given to others.
- [ ] Backup tokens and archives treated like admin credentials (they hold
      password and token hashes and all telemetry); offsite copies encrypted.
- [ ] `.env`, `.env.server` and `nex.yaml` mode 600 and never committed.
- [ ] Agent redaction reviewed for your logs ([agent.md](agent.md#sensitive-data-redaction));
      AI features left off unless sending incident data to Anthropic is
      acceptable ([ai.md](ai.md)).
- [ ] The Docker socket mount understood (root-equivalent) on every agent
      host ([security.md](security.md#the-docker-socket)).
- [ ] Browser tokens restricted to your origins (`--origin`).
- [ ] SSH keys only, automatic OS security updates on the VPS.
- [ ] An external check on `/readyz`, and a tested restore.

## Alternative: binaries and systemd

For a host without Docker. Build the binaries with `task build` (or take
them from a release archive once published) and install them:

```sh
sudo install -m 755 bin/nex-server bin/nexctl /usr/local/bin/
sudo useradd --system --home /var/lib/nex --shell /usr/sbin/nologin nex
sudo install -d -m 750 /etc/nex
```

`/etc/nex/nex.yaml` (mode 640, group `nex`), keeping both listeners on
loopback behind a proxy:

```yaml
server:
  http:
    listen: 127.0.0.1:8080
    public_url: https://nex.example.com
    trusted_proxies: [127.0.0.1]
  otlp:
    grpc_listen: 127.0.0.1:4317
  backup:
    enabled: true
    keep: 3
```

`/etc/systemd/system/nex-server.service`:

```ini
[Unit]
Description=nex server
After=network-online.target
Wants=network-online.target

[Service]
User=nex
Group=nex
ExecStart=/usr/local/bin/nex-server --config /etc/nex/nex.yaml
# Secrets as NEX_* variables, e.g. NEX_SERVER_AUTH_BOOTSTRAP_ADMIN_PASSWORD
EnvironmentFile=-/etc/nex/nex-server.env
StateDirectory=nex
Restart=on-failure
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
```

```sh
sudo systemctl daemon-reload && sudo systemctl enable --now nex-server
journalctl -u nex-server | grep -i "first admin"
```

`StateDirectory=nex` creates `/var/lib/nex` (the default
`server.data_dir`) owned by `nex`. For TLS, run Caddy from your
distribution with the same site block as
[`deploy/caddy/Caddyfile`](../deploy/caddy/Caddyfile), with `nex-server`
replaced by `127.0.0.1`. `nexctl` reads the same config:
`sudo -u nex nexctl --config /etc/nex/nex.yaml token list`.

Agents as binaries: `nex-agent --config /etc/nex/nex.yaml` with an `agent:`
section (`server.endpoint: nex.example.com:443`, `server.token_file`), run
as root or as a user in the `docker` group with read access to the logs it
tails ([agent.md](agent.md#as-a-linux-binary)); a unit like the one above
with `StateDirectory=nex-agent`. Windows: [agent.md](agent.md#on-windows).

## Alternative: Kubernetes

[kubernetes.md](kubernetes.md) covers installation with the Helm chart or
the plain manifests, what the DaemonSet collects, RBAC and troubleshooting.
For production:

- **Images:** build and push both images to a registry the cluster can
  pull from (see [above](#images-and-binaries-what-is-published)), then
  `--set server.image.repository=REGISTRY/nex-server --set server.image.tag=TAG`
  (same for `agent.image`), or an `images:` override in a kustomize overlay.
- **Storage:** the server's PVC (`server.persistence.size`, default 10Gi)
  must be a block-storage class (`ReadWriteOnce`), sized as
  [above](#disk-and-retention). Resize before it fills.
- **Exposure:** `server.ingress.enabled` (with `tls`) for the dashboard.
  The ingress carries HTTP only; agents inside the cluster use the
  in-cluster Service (plaintext inside the cluster), and agents outside
  need TLS on the server or a private network
  ([options](#connecting-remote-agents)).
- **Server on a VPS, agents in the cluster:** install the chart with
  `server.enabled=false`, `agent.serverEndpoint=nex.example.com:443` and
  `agent.serverInsecure=false`: the cluster's agents ship to the Compose
  install over TLS through Caddy.
- **Backups:** scheduled backups on the PVC, plus a CronJob pulling
  `nexctl backup` to somewhere else ([backup.md](backup.md#kubernetes)).
- **Upgrades:** back up, then `helm upgrade` with the new tag. The server is
  a one-replica StatefulSet: an upgrade restarts it (seconds of downtime;
  agents spool).
