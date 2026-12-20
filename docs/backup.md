# Backup and restore

nex-server keeps everything in its data directory (`server.data_dir`,
`/var/lib/nex` by default): `meta.db` (users, tokens, alert rules and
channels, dashboards, saved searches, SLOs, incidents, uptime checks, and the
resource/series dimension tables) plus one SQLite file per day (per month for
1-hour rollups) of logs, spans, metrics and rollups.

A backup is a single `.tar.gz` holding a **consistent snapshot of each file**,
taken with SQLite's online backup API while the server keeps ingesting, and a
`manifest.json` listing every file with its SHA-256, size, schema version and
the period it covers. Three ways to make one:

| How | Where it runs | Needs |
|---|---|---|
| `nexctl backup` | anywhere that can reach the server's HTTP port | a backup token |
| `nex-server backup` | on the server host / in the server container | read access to the data directory |
| Scheduled (`server.backup`) | inside nex-server | `server.backup.enabled: true` |

Restore is offline: `nex-server restore` with the server stopped.

## On-demand backups

### Over the API: `nexctl backup`

Create a backup token once (it can download backups and nothing else, but a
backup contains password and token hashes, so treat it like an admin
credential):

```sh
nexctl token create --kind backup --name nightly   # prints nexk_...
```

Then, from any machine:

```sh
export NEX_BACKUP_TOKEN=nexk_...
nexctl backup --server https://nex.example.com --out nex-$(date +%F).tar.gz
nexctl backup --server http://127.0.0.1:8080 --out - | ssh backup-host 'cat > nex.tar.gz'
```

`nexctl` checks every file's SHA-256 against the manifest as it downloads and
only keeps the file (written as `FILE.tmp`, renamed at the end) if the archive
is complete and intact. It verifies an `https://` server against the system
CA store; for a self-signed or private-CA certificate set
`SSL_CERT_FILE=/etc/nex/ca.pem`. Options:

| Flag | Meaning |
|---|---|
| `--out FILE` / `--out -` | where to write (required); `-` is stdout |
| `--server URL` | server base URL (default `$NEX_SERVER_URL`, else `server.http.listen` from `nex.yaml` on this host) |
| `--token`, `--token-file` | the backup token (default `$NEX_BACKUP_TOKEN`) |
| `--meta-only` | only `meta.db`: users, tokens, rules, dashboards, incidents... no telemetry. Small and fast |
| `--since T`, `--until T` | only telemetry partitions overlapping `[since, until)`; `meta.db` is always included. `T` is RFC 3339, `YYYY-MM-DD` (UTC), or a duration ago such as `7d` |

The endpoint is `POST /api/v1/admin/backup` (see [API](api.md#backups)); an
admin can also call it with a dashboard session.

### From the data directory: `nex-server backup`

```sh
nex-server backup --config /etc/nex/nex.yaml --out /srv/backups/nex.tar.gz
docker compose exec nex-server nex-server backup --out - > nex.tar.gz
```

It opens the data directory directly, so it works whether nex-server is
running or not, with the same `--meta-only`, `--since` and `--until` flags.

### Scheduled backups

```yaml
server:
  backup:
    enabled: true
    dir: ""        # "" = <data_dir>/backups
    interval: 1d
    keep: 7        # newest scheduled backups kept; older ones deleted
    meta_only: false
```

The server writes `nex-backup-YYYYMMDDTHHMMSSZ.tar.gz` (`-meta` before the
extension for meta-only ones) every `interval`, the first one a minute after
startup if the newest existing backup is older than `interval`. Files are
written as `.tmp` and renamed when complete; after each backup the oldest
files beyond `keep` are deleted (only files with this naming pattern are ever
touched). `GET /api/v1/status` reports the schedule under `backup`:
`last_success_at`, `last_file`, `last_bytes`, `last_duration_ms`,
`last_error`, `next_at`, `kept`, `running`.

**A backup on the same disk is not a backup.** The default directory is
inside the data directory so it works out of the box (including in a single
Docker volume or PVC); copy the files elsewhere (object storage, another
host), or point `dir` at another mounted disk.

## Cost and consistency

- Each file is copied as one transactionally consistent snapshot; files are
  copied one after another, telemetry first and `meta.db` last, so every
  resource and series id the telemetry refers to exists in the backed-up
  `meta.db`. The archive is not a single point in time across files: rows
  written during the backup may be in one day's file and not another's.
- Ingest is not paused. Snapshots read through SQLite's WAL, so writers are
  never blocked; one snapshot of the current day's file may be restarted
  (and then finished in a single step) if it is written to while copying.
- Disk: one file at a time is staged in `<data_dir>/.backup-tmp-*` and
  deleted once added to the archive, so the extra space needed is the largest
  single file plus the archive being written. Memory stays bounded (a few
  MB: page copies and the gzip window).
- CPU: one core; compression is gzip level 1 (fast), and the archive is
  about a third of the data size. Measured with 440 MB of data (7 days of
  logs, spans and metrics): about 5 s on one laptop core and 20 s or more in
  a container limited to 1 vCPU (disk-dependent), giving a 141 MB archive
  with under 12 MB of heap. Restoring it took 2 to 15 s. Schedule backups
  off-peak on small machines.
- Only one backup runs at a time per server: a second API request gets
  `409 Conflict`, and a scheduled backup that finds one running retries a
  minute later.
- Cancelling (`Ctrl-C`, a dropped connection, server shutdown) removes the
  staging files and any partial output file.

## Restore

Restore needs nex-server **stopped**: the server holds a lock on
`<data_dir>/nex.lock`, and `nex-server restore` refuses to run while it is
held.

```sh
systemctl stop nex-server
nex-server restore --config /etc/nex/nex.yaml --from nex-2026-12-20.tar.gz
systemctl start nex-server
```

Run as root (or as the server's user): when root restores into a data
directory owned by another user, such as `nex` with the
[systemd units](linux.md), the restored files are given that owner.

What it does:

1. Refuses a data directory that already holds data, unless `--force`. With
   `--force` the current contents are **moved** (not deleted) into
   `<data_dir>/pre-restore-<time>/`; delete that once you're happy. The lock
   file, `lost+found`, `backups/` and backup leftovers are left alone.
2. Extracts every file into a staging directory inside the data directory,
   checking it as it goes: only `meta.db`, `<kind>/<kind>-<date>.db` and
   `manifest.json` entries are accepted, so absolute paths, `..`, links and
   any other file are refused; every SHA-256 and size must match the
   manifest; nothing may follow the manifest.
3. Checks schema versions: a backup made by a **newer** nex-server is refused
   (upgrade first); one from an **older** version is restored as is and
   migrated by the normal startup migrations.
4. Only then moves the old data aside (with `--force`) and renames the
   verified files into place. If anything fails before this step, the data
   directory is unchanged.

`--from -` reads the archive from stdin. A meta-only backup restores users,
tokens, rules, dashboards, incidents and so on with no telemetry; a
`--since`/`--until` backup restores only the selected days.

### Restore drill

Test your backups before you need them, on any machine:

```sh
mkdir -p /tmp/nex-drill
cat > /tmp/nex-drill/nex.yaml <<'EOF'
server:
  data_dir: /tmp/nex-drill/data
  http: {listen: "127.0.0.1:18080"}
  otlp: {grpc_listen: "127.0.0.1:24317"}
  alerts: {enabled: false}   # don't send notifications from the copy
EOF
nex-server restore --config /tmp/nex-drill/nex.yaml --from nex.tar.gz
nex-server --config /tmp/nex-drill/nex.yaml &
# sign in at http://127.0.0.1:18080 with your usual account and check the data
```

## Upgrading

Take a backup, then replace the server and restart it: schema migrations run
at startup, and data, users and tokens are kept. Upgrade the server before
the agents.

- **Docker Compose:** `git pull` (or set `NEX_VERSION` in `.env` to the new
  release), then `docker compose up -d --build --wait`.
- **systemd:** install the new binaries and `systemctl restart nex-server`
  ([linux.md](linux.md#upgrade)).
- **Kubernetes:** `helm upgrade` with the new chart or image tag.

To go back, stop the new version and restore the backup taken before the
upgrade with the old binary (`--force`). Don't point an older nex-server at
a data directory a newer one has migrated: migrations are one-way.

## What is not in a backup

- **The configuration file** (`nex.yaml`) and anything it points to: TLS
  certificates and keys, the AI API key, channel secrets set in the file,
  `server.auth.agent_token_file`. Keep them in your configuration management.
- **Agent state** (`nex-agent` spool and file-tail checkpoints).
- Telemetry outside `--since`/`--until`, or all of it with `--meta-only`.
- In-memory state: the last few seconds of aggregates not yet flushed (at
  most `15s`) and token "last used" times not yet written (at most `30s`).

Backups are not encrypted. They hold bcrypt password hashes, token hashes
and all your telemetry: store them like the data directory itself, e.g.
`nexctl backup --out - | age -r KEY > nex.tar.gz.age`.

## Examples

### cron

```cron
# /etc/cron.d/nex-backup: 03:15 daily, keep 14 days off the box
15 3 * * * nex NEX_BACKUP_TOKEN=nexk_... nexctl backup --server http://127.0.0.1:8080 --out /srv/backups/nex-$(date +\%F).tar.gz && find /srv/backups -name 'nex-*.tar.gz' -mtime +14 -delete
```

### systemd timer

```ini
# /etc/systemd/system/nex-backup.service
[Unit]
Description=nex backup
[Service]
Type=oneshot
User=nex
Environment=NEX_SERVER_URL=http://127.0.0.1:8080
# Holds NEX_BACKUP_TOKEN=nexk_... (mode 0600: systemd reads it as root).
EnvironmentFile=/etc/nex/backup.env
ExecStart=/bin/sh -c 'nexctl backup --out /srv/backups/nex-$(date +%%F).tar.gz'
```

```ini
# /etc/systemd/system/nex-backup.timer
[Timer]
OnCalendar=*-*-* 03:15:00
RandomizedDelaySec=15m
Persistent=true
[Install]
WantedBy=timers.target
```

```sh
systemctl enable --now nex-backup.timer
```

### Docker Compose

Scheduled backups land in the `nex-data` volume under `backups/`:

```yaml
services:
  nex-server:
    environment:
      NEX_SERVER_BACKUP_ENABLED: "true"
```

Copy them out with `docker compose cp nex-server:/var/lib/nex/backups ./`,
or take one on demand with
`docker compose exec -T nex-server nex-server backup --out - > nex.tar.gz`.
To restore: `docker compose stop nex-server`, then run the restore in a
one-off container on the same volume:

```sh
docker compose run --rm -T --no-deps nex-server restore --from - --force < nex.tar.gz
docker compose start nex-server
```

### Kubernetes

With the Helm chart, the simplest option is scheduled backups on the
server's own volume: `server.env: {NEX_SERVER_BACKUP_ENABLED: "true"}`
(files under `/var/lib/nex/backups` on the PVC).

To keep backups off the server's volume, run `nexctl` from a CronJob (the
`nex-server` image ships it). Store the token in a Secret first:
`kubectl -n nex create secret generic nex-backup --from-literal=token=nexk_...`.

```yaml
apiVersion: batch/v1
kind: CronJob
metadata: {name: nex-backup, namespace: nex}
spec:
  schedule: "15 3 * * *"
  concurrencyPolicy: Forbid
  jobTemplate:
    spec:
      backoffLimit: 2
      template:
        spec:
          restartPolicy: OnFailure
          securityContext: {runAsNonRoot: true, fsGroup: 65532}
          containers:
            - name: backup
              image: ghcr.io/xyz0kratos/nex-server:latest # same version as the server
              # The image is distroless (no shell): nexctl is the entrypoint
              # and replaces latest.tar.gz atomically. Copy it elsewhere or
              # snapshot the volume for history, or use an image with a
              # shell to add dates and an upload step.
              command: ["nexctl", "backup", "--server", "http://nex-server:8080", "--out", "/backups/latest.tar.gz"]
              env:
                - name: NEX_BACKUP_TOKEN
                  valueFrom: {secretKeyRef: {name: nex-backup, key: token}}
              volumeMounts: [{name: backups, mountPath: /backups}]
          volumes:
            - name: backups
              persistentVolumeClaim: {claimName: nex-backups}
```

To restore in Kubernetes: `kubectl -n nex scale statefulset nex-server
--replicas=0`, run a one-off pod with the `nex-server` image that mounts the
server's PVC (`data-nex-server-0`) at `/var/lib/nex` and the archive, with
args `restore --from /backups/latest.tar.gz --force`, then scale back to 1.
