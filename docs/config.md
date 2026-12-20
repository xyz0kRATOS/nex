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
| `server.retention.logs` | `NEX_SERVER_RETENTION_LOGS` |
| `server.auth.bootstrap_admin_password` | `NEX_SERVER_AUTH_BOOTSTRAP_ADMIN_PASSWORD` |
| `agent.server.endpoint` | `NEX_AGENT_SERVER_ENDPOINT` |
| `agent.server.token` | `NEX_AGENT_SERVER_TOKEN` |
| `agent.server.token_file` | `NEX_AGENT_SERVER_TOKEN_FILE` |
| `server.auth.agent_token_file` | `NEX_SERVER_AUTH_AGENT_TOKEN_FILE` |
| `agent.pipeline.spool_max_bytes` | `NEX_AGENT_PIPELINE_SPOOL_MAX_BYTES` |
| `server.incidents.enabled` | `NEX_SERVER_INCIDENTS_ENABLED` |
| `server.incidents.sensitivity` | `NEX_SERVER_INCIDENTS_SENSITIVITY` |
| `agent.collectors.prometheus.docker_discovery` | `NEX_AGENT_COLLECTORS_PROMETHEUS_DOCKER_DISCOVERY` |
| `agent.collectors.eventlog.channels` | `NEX_AGENT_COLLECTORS_EVENTLOG_CHANNELS` (comma-separated) |
| `agent.redaction.emails` | `NEX_AGENT_REDACTION_EMAILS` |
| `agent.redaction.drop_keys` | `NEX_AGENT_REDACTION_DROP_KEYS` (comma-separated) |

Two extra variables are not config fields:

- `NEX_CONFIG`: path of the config file (see above).
- `NEX_HOSTNAME`: overrides the host name the agent reports.

Lists of strings are comma-separated. Lists of objects (`agent.collectors.files`,
`agent.collectors.prometheus.targets`, `agent.integrations`,
`agent.redaction.custom`) and maps (`agent.resource`, `server.incidents.services`)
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
patterns must compile (RE2 syntax); and incident sensitivities must be `low`, `medium` or `high` (per-service
`error_rate` between 0 and 1). See [Incidents](incidents.md) for what the
detection settings do.

## Secrets

`server.auth.bootstrap_admin_password`, `agent.server.token`,
`agent.collectors.prometheus.targets[].bearer_token` and
`agent.redaction.hash_salt` are secrets.
`config print` shows them as `<redacted>`. Prefer passing them as environment
variables (for example from a `.env` file that is not committed) over writing
them in `nex.yaml`.

## Agent data sources and redaction

These `agent` sections are described in detail elsewhere:

| Section | What it does | Docs |
|---|---|---|
| `agent.collectors.prometheus` | Scrape `/metrics` endpoints (static targets and labelled Docker containers) | [agent.md](agent.md#prometheus-scraping) |
| `agent.collectors.eventlog` | Windows Event Log channels | [agent.md](agent.md#windows-event-log) |
| `agent.collectors.files[].format` | Log parser for a file (`auto`, `nginx`, `postgres`, `mysql`, `redis`, `caddy`) | [integrations.md](integrations.md#log-parsers) |
| `agent.integrations` | Presets for nginx, Caddy, PostgreSQL, MySQL and Redis | [integrations.md](integrations.md) |
| `agent.redaction` | Mask secrets and personal data before export | [agent.md](agent.md#sensitive-data-redaction) |
