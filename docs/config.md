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

If you name a file (1 or 2) and it doesn't exist, startup fails. If none of 3â€“4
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
| `server.ai.enabled` | `NEX_SERVER_AI_ENABLED` |
| `server.ai.api_key` | `NEX_SERVER_AI_API_KEY` |
| `server.ai.model` | `NEX_SERVER_AI_MODEL` |
| `server.prometheus.enabled` | `NEX_SERVER_PROMETHEUS_ENABLED` |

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

## AI features

Off by default. See [AI features](ai.md) for what they do and what data
leaves the server.

| Key | Default | Meaning |
|---|---|---|
| `server.ai.enabled` | `false` | Turn on AI incident summaries and "Ask". Requires `api_key`. |
| `server.ai.api_key` | `""` | Anthropic API key (secret). Prefer `NEX_SERVER_AI_API_KEY`. |
| `server.ai.model` | `claude-opus-5-5` | Claude model id. |
| `server.ai.effort` | `medium` | `low`, `medium` or `high`: how much the model thinks (cost and latency vs depth). Empty omits it, for models without effort. |
| `server.ai.timeout` | `1m30s` | One model request (5sâ€“10m). |
| `server.ai.max_tokens` | `8192` | Output cap per model response, thinking included (1024â€“64000). |
| `server.ai.auto_summaries` | `true` | Summarize incidents in the background as they open, change (at most every 5 minutes) and resolve. Off: only on request. |
| `server.ai.ask_max_steps` | `8` | Model requests per question (1â€“20); the last may not call tools. |
| `server.ai.ask_token_budget` | `200000` | Input + output tokens per question (10000â€“2000000). |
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

## Secrets

`server.auth.bootstrap_admin_password`, `server.ai.api_key` and `agent.server.token` are secrets.
`config print` shows them as `<redacted>`. Prefer passing them as environment
variables (for example from a `.env` file that is not committed) over writing
them in `nex.yaml`.
