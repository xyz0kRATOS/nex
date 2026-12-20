# Installing on Linux with systemd

Run nex-server and nex-agent as plain binaries under systemd, without Docker.
Tested on Ubuntu 24.04 and Debian 12 (amd64); any distribution with systemd
works. For Docker see the [README](../README.md#quickstart), for Kubernetes
[kubernetes.md](kubernetes.md).

| Component | Binary | Runs as | Data | Config |
|---|---|---|---|---|
| Server (one host) | `/usr/local/bin/nex-server`, `nexctl` | `nex` | `/var/lib/nex` | `/etc/nex/nex.yaml`, secrets in `/etc/nex/server.env` |
| Agent (every host) | `/usr/local/bin/nex-agent` | `nex-agent` | `/var/lib/nex-agent` | `/etc/nex/nex.yaml`, secrets in `/etc/nex/agent.env` |

## 1. Download the binaries

Release archives are named `<binary>_<version>_linux_<amd64|arm64>.tar.gz`,
with a `checksums.txt`. On the server host you need `nex-server` and
`nexctl`; on every monitored host `nex-agent`.

```sh
VERSION=1.0.0   # the release you are installing, without the "v"
ARCH=amd64      # or arm64
BASE=https://github.com/xyz0kRATOS/nex/releases/download/v$VERSION
cd /tmp
for b in nex-server nexctl nex-agent; do
  curl -fsSLO "$BASE/${b}_${VERSION}_linux_${ARCH}.tar.gz"
done
curl -fsSLO "$BASE/checksums.txt"
sha256sum --ignore-missing -c checksums.txt
for b in nex-server nexctl nex-agent; do
  tar -xzf "${b}_${VERSION}_linux_${ARCH}.tar.gz"
  sudo install -m 0755 "$b" /usr/local/bin/
done
nex-server version
```

The archives also hold the systemd units (`deploy/systemd/`) and
`configs/nex.example.yaml`:

```sh
sudo install -m 0644 deploy/systemd/nex-server.service deploy/systemd/nex-agent.service \
  /etc/systemd/system/
```

To build them yourself instead: `task build` puts them in `bin/` (build the
dashboard first, see [development.md](development.md)); release-style
archives come from
`go run github.com/goreleaser/goreleaser/v2@latest release --snapshot --clean`
(needs Node.js for the dashboard and a git checkout), in `dist/`.

The unit files are also in [`deploy/systemd`](../deploy/systemd) in the
source tree.

## 2. Server

```sh
sudo useradd --system --home-dir /var/lib/nex --shell /usr/sbin/nologin nex
sudo install -d -m 0755 /etc/nex
```

`/etc/nex/nex.yaml` (world-readable: keep secrets out of it). Start from
[`configs/nex.example.yaml`](../configs/nex.example.yaml) or with just:

```yaml
server:
  http:
    listen: ":8080"
    public_url: https://nex.example.com
  otlp:
    grpc_listen: ":4317"
  data_dir: /var/lib/nex
```

Secrets and other overrides go in `/etc/nex/server.env` as `NEX_*` variables,
readable by root only (systemd reads it before dropping privileges):

```sh
sudo install -m 0600 /dev/null /etc/nex/server.env
# e.g. NEX_SERVER_AUTH_BOOTSTRAP_ADMIN_PASSWORD=..., NEX_SERVER_AI_API_KEY=...
```

Start it:

```sh
sudo nex-server --config /etc/nex/nex.yaml config validate
sudo systemctl daemon-reload
sudo systemctl enable --now nex-server
systemctl status nex-server
journalctl -u nex-server | grep "first admin"   # the generated admin password
```

Open `http://<host>:8080` and sign in as `admin@localhost`.

**Run `nexctl` as the `nex` user** on the server host: it opens the data
directory directly, and files it creates as root would not be writable by
the server.

```sh
sudo -u nex nexctl --config /etc/nex/nex.yaml token create --kind ingest --name web-1
sudo -u nex nexctl --config /etc/nex/nex.yaml user passwd --email admin@localhost
```

### HTTPS and agents on other hosts

nex-server serves HTTP and OTLP/gRPC in plaintext unless it has a
certificate. Choose one:

- **Certificate in nex-server** (simplest, covers the dashboard and agents):
  set `server.http.tls.cert_file` and `key_file` (used for both ports). The
  `nex` user must be able to read them, and the server loads them at start,
  so restart it after a renewal. With certbot:

  ```sh
  sudo install -d -m 0750 -g nex /etc/nex/tls
  # /etc/letsencrypt/renewal-hooks/deploy/nex.sh
  install -m 0640 -g nex "$RENEWED_LINEAGE/fullchain.pem" /etc/nex/tls/cert.pem
  install -m 0640 -g nex "$RENEWED_LINEAGE/privkey.pem" /etc/nex/tls/key.pem
  systemctl restart nex-server
  ```

  ```yaml
  server:
    http:
      tls: {cert_file: /etc/nex/tls/cert.pem, key_file: /etc/nex/tls/key.pem}
  ```

  For a self-signed or private-CA certificate, give agents the CA with
  `agent.server.ca_file`.
- **A reverse proxy** (Caddy, nginx) in front of `127.0.0.1:8080` for the
  dashboard, with `server.http.listen: 127.0.0.1:8080` and the proxy in
  `server.http.trusted_proxies`; agents on other hosts then reach 4317 over a
  private network or VPN with `agent.server.insecure: true`.

Open 8080 (or your proxy's 443) and 4317 in the firewall; nothing else.

## 3. Agent

On every host to monitor (including the server host):

```sh
sudo useradd --system --home-dir /var/lib/nex-agent --shell /usr/sbin/nologin \
  --groups adm nex-agent              # adm: read /var/log on Debian/Ubuntu
sudo usermod -aG docker nex-agent     # only with Docker; root-equivalent, see security.md
sudo install -d -m 0755 /etc/nex
sudo install -m 0600 /dev/null /etc/nex/agent.env
echo 'NEX_AGENT_SERVER_TOKEN=nexi_...' | sudo tee /etc/nex/agent.env >/dev/null
```

`/etc/nex/nex.yaml` on an agent-only host:

```yaml
agent:
  server:
    endpoint: nex.example.com:4317
    # insecure: true        # only for plaintext over a private network
    # ca_file: /etc/nex/ca.pem
```

On the **server host**, the server already listens on 4317, so the agent's
local OTLP receiver must move; add to the same `/etc/nex/nex.yaml`:

```yaml
agent:
  server:
    endpoint: 127.0.0.1:4317
    insecure: true            # loopback only
  receivers:
    otlp:
      grpc_listen: 127.0.0.1:14317   # point local apps' OTel SDKs here
      http_listen: 127.0.0.1:14318
```

```sh
sudo nex-agent --config /etc/nex/nex.yaml config validate
sudo systemctl daemon-reload
sudo systemctl enable --now nex-agent
journalctl -u nex-agent -f
curl -s 127.0.0.1:13133/stats     # sent counts and last_error
```

A group membership change (`docker`, `adm`) needs `systemctl restart
nex-agent`. To tail log files or enable integrations, see
[agent.md](agent.md) and [integrations.md](integrations.md); the files must be
readable by `nex-agent`.

## Hardening in the unit files

Both units run as an unprivileged user with no capabilities,
`NoNewPrivileges`, a read-only file system except their `StateDirectory`
(`ProtectSystem=strict`), private `/tmp`, no kernel tunables, modules or
logs, a `@system-service` system call filter and only `AF_INET`, `AF_INET6`
and `AF_UNIX` sockets. The server additionally gets no `/home`, no devices
and its own user namespace. Check with `systemd-analyze security nex-server`.

To change a setting, use a drop-in rather than editing the unit:

```sh
sudo systemctl edit nex-server   # e.g. [Service] MemoryMax=1500M
```

To listen on a port below 1024 (e.g. `:443`), add
`AmbientCapabilities=CAP_NET_BIND_SERVICE` and
`CapabilityBoundingSet=CAP_NET_BIND_SERVICE` in a drop-in.

## Upgrade

```sh
sudo install -m 0755 nex-server nexctl /usr/local/bin/
sudo systemctl restart nex-server   # migrations run at start
```

Take a backup first ([backup.md](backup.md)); a backup made by a newer
version cannot be restored into an older one. Upgrade the server before the
agents.

## Uninstall

```sh
sudo systemctl disable --now nex-agent nex-server
sudo rm /etc/systemd/system/nex-{server,agent}.service /usr/local/bin/{nex-server,nex-agent,nexctl}
sudo rm -r /var/lib/nex /var/lib/nex-agent /etc/nex   # deletes all data
sudo userdel nex; sudo userdel nex-agent
```
