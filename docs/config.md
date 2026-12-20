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

Two extra variables are not config fields:

- `NEX_CONFIG`: path of the config file (see above).
- `NEX_HOSTNAME`: overrides the host name the agent reports.

Lists of strings are comma-separated. Lists of objects (`agent.collectors.files`)
and maps (`agent.resource`, `server.incidents.services`) can only be set in the file.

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
`host:port`; each `files` entry needs at least one `include` glob; and
incident sensitivities must be `low`, `medium` or `high` (per-service
`error_rate` between 0 and 1). See [Incidents](incidents.md) for what the
detection settings do.

## Secrets

`server.auth.bootstrap_admin_password` and `agent.server.token` are secrets.
`config print` shows them as `<redacted>`. Prefer passing them as environment
variables (for example from a `.env` file that is not committed) over writing
them in `nex.yaml`.
