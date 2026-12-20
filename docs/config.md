# Configuration reference

nex-server and nex-agent read the same file, `nex.yaml`. Each uses the
top-level `log` section plus its own `server` or `agent` section, so one file
can serve both on a single host.

The annotated file [`configs/nex.example.yaml`](../configs/nex.example.yaml)
lists every option with its default. A test fails if it drifts from the
built-in defaults, so it is always current.

## Where the file is found

1. `--config FILE` on the command line
2. `$NEX_CONFIG`
3. `./nex.yaml`
4. `/etc/nex/nex.yaml` (Windows: `%ProgramData%\nex\nex.yaml`)

If you name a file (1 or 2) and it doesn't exist, startup fails. If none of 3–4
exist, the defaults and environment variables are used.

Unknown keys are rejected, so a typo like `htpp:` fails loudly instead of being
ignored.

## Environment overrides

Every scalar setting can be set with `NEX_` plus its upper-cased path joined
by underscores. Precedence: defaults < file < environment.

| YAML path | Environment variable |
|---|---|
| `log.level` | `NEX_LOG_LEVEL` |
| `server.http.listen` | `NEX_SERVER_HTTP_LISTEN` |
| `server.http.trusted_proxies` | `NEX_SERVER_HTTP_TRUSTED_PROXIES` (comma-separated) |
| `server.storage.backend` | `NEX_SERVER_STORAGE_BACKEND` |
| `server.retention.logs` | `NEX_SERVER_RETENTION_LOGS` |
| `server.auth.bootstrap_admin_password` | `NEX_SERVER_AUTH_BOOTSTRAP_ADMIN_PASSWORD` |
| `agent.server.endpoint` | `NEX_AGENT_SERVER_ENDPOINT` |
| `agent.server.token` | `NEX_AGENT_SERVER_TOKEN` |
| `agent.server.token_file` | `NEX_AGENT_SERVER_TOKEN_FILE` |
| `server.auth.agent_token_file` | `NEX_SERVER_AUTH_AGENT_TOKEN_FILE` |
| `server.auth.oidc.enabled` | `NEX_SERVER_AUTH_OIDC_ENABLED` |
| `server.auth.oidc.client_secret` | `NEX_OIDC_CLIENT_SECRET` or `NEX_SERVER_AUTH_OIDC_CLIENT_SECRET` (the latter wins) |
| `server.auth.oidc.admin_groups` | `NEX_SERVER_AUTH_OIDC_ADMIN_GROUPS` (comma-separated) |
| `server.auth.oidc.password_login` | `NEX_SERVER_AUTH_OIDC_PASSWORD_LOGIN` |
| `agent.pipeline.spool_max_bytes` | `NEX_AGENT_PIPELINE_SPOOL_MAX_BYTES` |
| `server.incidents.enabled` | `NEX_SERVER_INCIDENTS_ENABLED` |
| `server.incidents.sensitivity` | `NEX_SERVER_INCIDENTS_SENSITIVITY` |
| `server.ai.enabled` | `NEX_SERVER_AI_ENABLED` |
| `server.ai.api_key` | `NEX_SERVER_AI_API_KEY` |
| `server.ai.model` | `NEX_SERVER_AI_MODEL` |
| `agent.collectors.prometheus.docker_discovery` | `NEX_AGENT_COLLECTORS_PROMETHEUS_DOCKER_DISCOVERY` |
| `agent.collectors.eventlog.channels` | `NEX_AGENT_COLLECTORS_EVENTLOG_CHANNELS` (comma-separated) |
| `agent.redaction.emails` | `NEX_AGENT_REDACTION_EMAILS` |
| `agent.redaction.drop_keys` | `NEX_AGENT_REDACTION_DROP_KEYS` (comma-separated) |
| `server.http.public_url` | `NEX_SERVER_HTTP_PUBLIC_URL` |
| `server.alerts.enabled` | `NEX_SERVER_ALERTS_ENABLED` |
| `server.alerts.eval_interval` | `NEX_SERVER_ALERTS_EVAL_INTERVAL` |
| `server.alerts.notify_timeout` | `NEX_SERVER_ALERTS_NOTIFY_TIMEOUT` |
| `server.alerts.uptime_history` | `NEX_SERVER_ALERTS_UPTIME_HISTORY` |
| `server.prometheus.enabled` | `NEX_SERVER_PROMETHEUS_ENABLED` |
| `server.limits.logs_per_second` | `NEX_SERVER_LIMITS_LOGS_PER_SECOND` |
| `agent.sampling.probability` | `NEX_AGENT_SAMPLING_PROBABILITY` |
| `server.rum.enabled` | `NEX_SERVER_RUM_ENABLED` |
| `server.audit.retention` | `NEX_SERVER_AUDIT_RETENTION` |
| `server.backup.enabled` | `NEX_SERVER_BACKUP_ENABLED` |

With Docker Compose, `.env` only fills in the variables `compose.yaml`
names (`NEX_DOMAIN`, `NEX_ADMIN_PASSWORD`, ...). To pass any other `NEX_*`
setting to a container, add an `env_file` in a `compose.override.yaml`; see
[Deploying nex](deploy.md#vps-walkthrough).

Two extra variables are not config fields:

- `NEX_CONFIG`: path of the config file (see above).
- `NEX_HOSTNAME`: overrides the host name the agent reports.

Lists of strings are comma-separated. Lists of objects (`agent.collectors.files`,
`agent.collectors.prometheus.targets`, `agent.integrations`,
`agent.redaction.custom`) and maps (`agent.resource`, `server.incidents.services`,
`server.alerts.channels`)
can only be set in the file.

## Value formats

- **Durations:** Go syntax plus days: `500ms`, `10s`, `12h`, `7d`, `1d12h`.
- **Sizes:** `4096` (bytes), `1KB`/`1MB`/`1GB` (powers of 1000),
  `1KiB`/`1MiB`/`1GiB` (powers of 1024).
- **Listen addresses:** `[host]:port`, e.g. `:8080` or `127.0.0.1:13133`.

## Validation

Both programs validate before starting, and you can check without starting:

```sh
nex-server config validate
nex-agent  config validate
```

Rules include: listen addresses must have a port; TLS needs both files;
retention values must be at least 1h and satisfy
`metrics_raw <= metrics_1m <= metrics_1h`; the agent endpoint must be
`host:port`; each `files` entry needs at least one `include` glob and a known
`format`; scrape target URLs must be `http://` or `https://` with intervals of
at least 1s; integration types must be known presets; custom redaction
patterns must compile (RE2 syntax); incident sensitivities must be `low`,
`medium` or `high` (per-service `error_rate` between 0 and 1);
`server.http.public_url` must be an absolute http(s) URL;
`server.auth.session_ttl` is at least 5m; `server.audit.retention` at least 1d;
`server.storage.backend` must be `sqlite` (the only backend implemented;
`clickhouse` is rejected as not implemented yet);
`server.alerts.eval_interval` is at least 10s, `notify_timeout` between 1s and
2m and `uptime_history` at least 1h; `server.rum` limits are within the
ranges listed under [Browser monitoring](#browser-monitoring); `server.backup.interval` is at
least 1h and `keep` at least 1; and each channel needs a valid name and
the settings its type requires (for example a webhook `url`, a PagerDuty
`routing_key`, or an email `smtp_host`, `from` and `to`). See
[Incidents](incidents.md) for what the detection settings do and
[Alerts](alerts.md) for channels.

## Storage

| Key | Default | Meaning |
|---|---|---|
| `server.data_dir` | `/var/lib/nex` (Windows: `%ProgramData%\nex\server`) | Where `meta.db` and, with the SQLite backend, the telemetry files live. |
| `server.storage.backend` | `sqlite` | Telemetry storage backend. Only `sqlite` is implemented. |

Storage goes through a backend interface so a ClickHouse backend can be added
for larger installs; see [Storage backends](storage-backends.md).

## AI features

Off by default. See [AI features](ai.md) for what they do and what data
leaves the server.

| Key | Default | Meaning |
|---|---|---|
| `server.ai.enabled` | `false` | Turn on AI incident summaries and "Ask". Requires `api_key`. |
| `server.ai.api_key` | `""` | Anthropic API key (secret). Prefer `NEX_SERVER_AI_API_KEY`. |
| `server.ai.model` | `claude-opus-5-5` | Claude model id. |
| `server.ai.effort` | `medium` | `low`, `medium` or `high`: how much the model thinks (cost and latency vs depth). Empty omits it, for models without effort. |
| `server.ai.timeout` | `1m30s` | One model request (5s–10m). |
| `server.ai.max_tokens` | `8192` | Output cap per model response, thinking included (1024–64000). |
| `server.ai.auto_summaries` | `true` | Summarize incidents in the background as they open, change (at most every 5 minutes) and resolve. Off: only on request. |
| `server.ai.ask_max_steps` | `8` | Model requests per question (1–20); the last may not call tools. |
| `server.ai.ask_token_budget` | `200000` | Input + output tokens per question (10000–2000000). |
| `server.ai.user_requests_per_hour` | `30` | Questions plus summary regenerations per user or API token. |

Validation requires `api_key` when `enabled` is true.

## Prometheus API

The Prometheus-compatible query API for Grafana. See [Grafana](grafana.md).

| Key | Default | Meaning |
|---|---|---|
| `server.prometheus.enabled` | `true` | Serve `/prometheus/api/v1/*` (read tokens or sessions only). |
| `server.prometheus.timeout` | `30s` | One query's evaluation (1s–10m). A `timeout` request parameter can only shorten it. |
| `server.prometheus.max_series` | `500` | Series one query may select (1–100000). |
| `server.prometheus.max_points` | `11000` | Steps per series in a range query (100–100000). |
| `server.prometheus.max_samples` | `5000000` | Samples loaded plus points computed by one query (10000–500000000); bounds memory. |
| `server.prometheus.max_concurrent` | `4` | Queries evaluated at once (1–64); others wait up to their timeout. |

## Limits and sampling

Flood and cardinality protection, and trace sampling. See
[Scaling and protection](scaling.md) for how they behave.

| Key | Default | Meaning |
|---|---|---|
| `server.limits.logs_per_second` | `0` | Log records per second per ingest token (0 = unlimited). |
| `server.limits.spans_per_second` | `0` | Spans per second per token. |
| `server.limits.points_per_second` | `0` | Metric data points per second per token. |
| `server.limits.bytes_per_second` | `0B` | Uncompressed OTLP bytes per second per token. |
| `server.limits.burst` | `10s` | Bucket size, in seconds of each rate (1s–1h). |
| `server.limits.max_resources` | `10000` | Distinct active resources (0 = unlimited). |
| `server.limits.max_series` | `100000` | Distinct active metric series. |
| `server.limits.max_series_per_metric` | `20000` | Active series per metric name. |
| `server.limits.active_window` | `1h` | Unseen this long, a resource or series stops counting (at least 1m). |
| `server.limits.max_attributes` | `128` | Attributes kept per record (0 = unlimited). |
| `server.limits.max_attribute_value_bytes` | `4KiB` | Longer attribute values are truncated (0 = unlimited, else at least 64). |
| `server.sampling.enabled` | `false` | Head-sample spans sent straight to the server. |
| `server.sampling.probability` | `0.1` | Share of traces stored (0–1), by trace-id hash. |
| `server.sampling.keep_errors` | `true` | Also store error spans of unsampled traces. |
| `agent.sampling.enabled` | `false` | Tail-based sampling in the agent. |
| `agent.sampling.probability` | `0.1` | Share of ordinary traces kept (0–1). |
| `agent.sampling.decision_wait` | `10s` | How long a trace's spans are buffered (1s–5m). |
| `agent.sampling.slow_threshold` | `1s` | A span this long keeps its trace (0 = off). |
| `agent.sampling.max_spans` | `50000` | Buffered spans; past it the oldest traces are decided early. |
| `agent.sampling.services` | `{}` | Per-service `slow_threshold` (file only). |

Per-token rate overrides live on the token (`nexctl token create|update
--rate logs=…,spans=…,points=…,bytes=…`), not in this file. They apply to
ingest tokens only; browser tokens are limited by `server.rum` below.

## Browser monitoring

See [Browser monitoring](browser.md).

| Key | Default | Meaning |
|---|---|---|
| `server.rum.enabled` | `true` | Serve `/rum/nex-rum.js` and accept beacons on `POST /v1/rum` (which also needs a browser token). |
| `server.rum.max_body_bytes` | `64KiB` | Largest beacon (1KiB–1MiB). |
| `server.rum.token_requests_per_minute` | `6000` | Beacons per browser token, i.e. per site. |
| `server.rum.ip_requests_per_minute` | `120` | Beacons per client address (IPv6 per /64). |
| `server.rum.max_routes` | `200` | Distinct page routes per token (1–10000); more are recorded as `/(other)`. |

## Single sign-on

Dashboard sign-in through an OpenID Connect provider; off by default. Full
guide with provider examples: [Single sign-on](sso.md).

| Key | Default | Meaning |
|---|---|---|
| `server.auth.oidc.enabled` | `false` | Offer "Sign in with ..." on the login page. |
| `server.auth.oidc.issuer` | | Provider issuer URL (`https`; `http` only for localhost). |
| `server.auth.oidc.client_id` | | OAuth client ID. |
| `server.auth.oidc.client_secret` | | OAuth client secret; prefer `NEX_OIDC_CLIENT_SECRET`. |
| `server.auth.oidc.redirect_url` | `<server.http.public_url>/api/v1/auth/oidc/callback` | Callback registered with the provider; one of the two is required. |
| `server.auth.oidc.scopes` | `[openid, email, profile]` | Must include `openid`. |
| `server.auth.oidc.display_name` | `SSO` | Button label. |
| `server.auth.oidc.allowed_email_domains` | `[]` | Only these email domains (exact, lower case); empty = any. |
| `server.auth.oidc.require_email_verified` | `true` | Refuse identities without `email_verified: true`. |
| `server.auth.oidc.email_claim` | `email` | Claim holding the email. |
| `server.auth.oidc.groups_claim` | `groups` | Claim listing groups. |
| `server.auth.oidc.admin_groups` | `[]` | Groups whose members are admins; when set, roles are re-synced at each SSO sign-in. |
| `server.auth.oidc.default_role` | `viewer` | Role for everyone else (`viewer` or `admin`). |
| `server.auth.oidc.auto_create` | `true` | Create accounts at first sign-in. |
| `server.auth.oidc.link_by_email` | `false` | Link an SSO identity to the local account with the same verified email ([why it's off](sso.md#account-linking)). |
| `server.auth.oidc.password_login` | `true` | `false` refuses email/password sign-in while SSO is enabled ([break glass](sso.md#break-glass)). |
## Audit log

| Key | Default | Meaning |
|---|---|---|
| `server.audit.retention` | `365d` | How long audit entries (sign-ins, user and token changes, every admin change) are kept in `meta.db`. At least `1d`. |

See [Administration](admin.md#audit-log) for what is recorded.
## Backups

Scheduled online backups of the data directory. On-demand backups
(`nexctl backup`, `nex-server backup`) and restore work whatever these say;
see [Backup and restore](backup.md).

| Key | Default | Meaning |
|---|---|---|
| `server.backup.enabled` | `false` | Write a backup every `interval`. |
| `server.backup.dir` | `""` | Where scheduled backups go; empty means `<data_dir>/backups`. Copy them off the machine. |
| `server.backup.interval` | `1d` | Time between scheduled backups (at least 1h). |
| `server.backup.keep` | `7` | Scheduled backups kept; older `nex-backup-*.tar.gz` files in `dir` are deleted. |
| `server.backup.meta_only` | `false` | Back up `meta.db` only (users, tokens, rules, dashboards, incidents, ...), no telemetry. |

## Secrets

`server.auth.bootstrap_admin_password`, `server.auth.oidc.client_secret`, `server.ai.api_key`, `agent.server.token`,
`agent.collectors.prometheus.targets[].bearer_token`,
`agent.redaction.hash_salt` and the channel settings `url`, `routing_key`,
`secret` and `password` under `server.alerts.channels` are secrets.
`config print` and the dashboard's Admin, Settings page
([admin.md](admin.md)) show them as `<redacted>`. Prefer passing them as environment
variables (for example from a `.env` file that is not committed) over writing
them in `nex.yaml`.

## Agent data sources and redaction

These `agent` sections are described in detail elsewhere:

| Section | What it does | Docs |
|---|---|---|
| `agent.collectors.prometheus` | Scrape `/metrics` endpoints (static targets and labelled Docker containers) | [agent.md](agent.md#prometheus-scraping) |
| `agent.collectors.eventlog` | Windows Event Log channels | [agent.md](agent.md#windows-event-log) |
| `agent.collectors.kubernetes` | Pod logs, pod metadata, cluster events, kubelet metrics, annotated-pod scraping | [kubernetes.md](kubernetes.md#configuration) |
| `agent.collectors.files[].format` | Log parser for a file (`auto`, `nginx`, `postgres`, `mysql`, `redis`, `caddy`) | [integrations.md](integrations.md#log-parsers) |
| `agent.integrations` | Presets for nginx, Caddy, PostgreSQL, MySQL and Redis | [integrations.md](integrations.md) |
| `agent.redaction` | Mask secrets and personal data before export | [agent.md](agent.md#sensitive-data-redaction) |
