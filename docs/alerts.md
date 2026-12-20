# Alerts, notifications and uptime checks

nex tells people when something is wrong through **notification channels**.
Three things send notifications:

- **Incidents** that nex detects on its own ([how](incidents.md)): when one
  opens and when it resolves (on its own or by hand), and when an admin
  reopens it, to every channel with `incidents: true`.
- **Alert rules** you define: thresholds on a service's request rate, errors
  or latency, on any metric, or on the number of matching log lines.
- **Uptime checks**: HTTP(S) and TCP checks that the server runs itself.

**Silences** mute notifications for a time, or every week during a
maintenance window. Everything is managed on the dashboard's **Alerts** and
**Uptime** pages (changes need an admin), or through the
[REST API](api.md#alerts-and-uptime).

Delivery never slows down ingest or detection: notifications go into a
bounded queue (128 per worker) and are sent by two background workers, each
channel always by the same worker so its messages arrive in order. A failed
delivery (network error, timeout, HTTP 429 or 5xx) is retried after 5s, 30s
and 2m; other 4xx responses are not retried. A retry is dropped if a newer
notification for the same alert was queued meanwhile, so a late "firing"
never arrives after its "resolved". Every outcome (sent, failed, silenced,
dropped) is kept in the notification log for 30 days.

Set `server.http.public_url` (e.g. `https://nex.example.com`) so
notifications link to the incident, the uptime check, or (for alert rules
and test notifications) the **Alerts** page. Without it they carry no link.

## Channels

Add channels on **Alerts → Channels** (stored in `meta.db`) or in `nex.yaml`
under `server.alerts.channels` (read-only in the dashboard). Every channel
has a **Test** button that sends a test notification right away and shows the
result.

```yaml
server:
  http:
    public_url: https://nex.example.com
  alerts:
    channels:
      ops-slack:
        type: slack
        url: https://hooks.slack.com/services/T000/B000/XXXX
        incidents: true             # also send detected incidents here
```

Secrets (`url`, `routing_key`, `secret`, `password`) are masked as
`<redacted>` by `config print` and by the API; the dashboard never shows them
again after saving, and leaving a secret field blank when editing keeps the
stored value. Channels are a map, so unlike scalar settings they can't come
from environment variables: either keep `nex.yaml` readable only by the
server, or add the channel in the dashboard. Channels added there are stored
in plain text in `meta.db` (nex needs them to send), so protect the data
directory like any credential store.

| Type | Settings | Notes |
|---|---|---|
| `slack` | `url` | An [incoming webhook](https://api.slack.com/messaging/webhooks) URL. Text from telemetry is escaped, so it can't produce `@channel` mentions. |
| `discord` | `url` | Channel settings → Integrations → Webhooks → Copy URL. Mentions are disabled. |
| `teams` | `url` | A Teams **Workflows** webhook ("Post to a channel when a webhook request is received") or a legacy incoming webhook. nex posts an Adaptive Card. |
| `pagerduty` | `routing_key`, optional `url` | The Integration Key of an Events API v2 integration. Firing triggers an alert and resolving resolves it (same `dedup_key`, `nex:<alert key>`). Use `url: https://events.eu.pagerduty.com/v2/enqueue` for EU accounts. |
| `email` | `smtp_host`, `smtp_port`, `smtp_tls`, `username`, `password`, `from`, `to` | `smtp_tls: starttls` (default, port 587) fails if the server can't upgrade; `tls` is implicit TLS (465); `none` (25) sends in plaintext and refuses to send a password except to localhost. |
| `webhook` | `url`, optional `secret` | A JSON `POST` for anything else; see below. |

Redirects are never followed: a webhook URL that redirects is treated as a
failure.

### Generic webhook format

```http
POST /your/endpoint
Content-Type: application/json
User-Agent: nex/<version>
X-Nex-Event: rule.firing
X-Nex-Timestamp: 1772366400                        (only with a secret)
X-Nex-Signature: sha256=5d41402abc4b2a76b9719d911017c592...   (only with a secret)

{
  "version": 1,
  "kind": "rule",                    // incident, rule, uptime or test
  "state": "firing",                 // firing or resolved
  "key": "rule:3:checkout",          // the same for firing and resolved
  "title": "slow checkout (checkout)",
  "summary": "…",
  "severity": "critical",            // info, warning, critical
  "services": ["checkout"],
  "source": "slow checkout",         // rule or check name
  "url": "https://nex.example.com/alerts",
  "time": "2026-03-01T12:00:00Z",
  "fields": [{"name": "Condition", "value": "p95 of checkout > 500 ms over 5m"}],
  "incident_id": 12                  // incident events only
}
```

With a `secret`, verify the request by computing
`HMAC-SHA256(secret, X-Nex-Timestamp + "." + raw body)`, hex-encoding it,
comparing it with the part after `sha256=` in constant time, and rejecting
timestamps more than a few minutes old (replays). Use the raw request body
as received, before any JSON parsing. For example, in Python, with `secret`
as bytes (`b"..."`) and `body` the raw bytes:

```python
expected = hmac.new(secret, f"{ts}.".encode() + body, hashlib.sha256).hexdigest()
ok = hmac.compare_digest(expected, sig.removeprefix("sha256=")) and abs(time.time() - int(ts)) < 300
```

## Alert rules

A rule measures one thing over a **window** (e.g. the last 5 minutes),
compares it with a **threshold**, and fires when the condition has held for
its **for** duration. Rules are evaluated every `server.alerts.eval_interval`
(1 minute by default). Request and metric rules read the 1-minute rollups and
end at the last complete minute (about 90 seconds ago, so the data is
complete); log rules count up to now.

Each series of a rule moves through:

```
ok ──condition true──▶ pending ──held for "for"──▶ firing ──condition false──▶ ok
                          └──condition false──▶ ok          (sends "resolved")
         (sends "firing")
```

A series that disappears (for example a service with no requests in the
window, for a latency rule) counts as recovered. If a query fails, the state
is kept and the error shows on the rule. Disabling or deleting a rule
resolves its firing series. States survive restarts.

### Kinds

| Kind | Measures | Options |
|---|---|---|
| **Service requests** (`red`) | `p50`, `p95`, `p99` latency (ms), `error_rate` (0–1), `rate` (requests/s), `errors`, `calls` (counts in the window) | `service` (empty: every service, each alerting on its own), `operation`, `min_calls` (skip latency and error rate below this many requests) |
| **Metric** (`metric`) | Any metric, per minute with `agg` (`avg`, `min`, `max`, `sum`, `last`, `rate` for counters), then combined over the window the same way | `labels` (equality filters; `service`, `host`, `container` also work), `group_by` (one series per label combination; empty: one series) |
| **Log count** (`log`) | How many log records match a search in the window | `query`: the [Logs search syntax](api.md#search-syntax-q) |

### Examples

p95 latency of `checkout` above 500 ms for 5 minutes:

```json
{"name": "slow checkout", "kind": "red", "service": "checkout", "signal": "p95",
 "op": ">", "threshold": 500, "window": "5m", "for": "5m",
 "severity": "critical", "channels": ["ops-slack", "oncall"]}
```

Any service with more than 5% errors (at least 20 requests in 10 minutes):

```json
{"name": "error rate", "kind": "red", "signal": "error_rate", "min_calls": 20,
 "op": ">", "threshold": 0.05, "window": "10m", "for": "2m", "channels": ["ops-slack"]}
```

Traffic to `api` stopped (fewer than 0.1 requests/s):

```json
{"name": "api traffic", "kind": "red", "service": "api", "signal": "rate",
 "op": "<", "threshold": 0.1, "window": "10m", "for": "5m", "channels": ["oncall"]}
```

Disk over 90% on any host:

```json
{"name": "disk full", "kind": "metric", "metric": "system.filesystem.utilization",
 "agg": "max", "group_by": ["host"], "op": ">", "threshold": 0.9,
 "window": "5m", "for": "10m", "severity": "warning", "channels": ["ops-slack"]}
```

More than 10 payment timeouts in 5 minutes:

```json
{"name": "payment timeouts", "kind": "log",
 "query": "service:payments level:error timeout", "op": ">", "threshold": 10,
 "window": "5m", "for": "0s", "channels": ["ops-slack"]}
```

The editor's **Preview** button evaluates a rule against current data before
you save it. Limits: 200 rules, windows from 1 minute to 6 hours, `for` up to
24 hours.

## Silences and maintenance windows

A silence mutes matching notifications: they are recorded in the log as
`silenced` but not sent. Matchers, all optional (an empty silence mutes
everything):

- **Alert type**: incidents, alert rules or uptime checks.
- **Service** (`*` wildcards): matches if any of the alert's services match.
- **Rule or check name** (`*` wildcards).
- **Incident #**: one incident.

A one-off silence has a start and an end. A **recurring** silence has a
weekly window (days, from, until, IANA time zone; an end earlier than the
start crosses midnight, e.g. Saturday 22:00–02:00; equal times cover 24
hours) and is only active inside it, and between its optional start and end.

Silences apply to resolved notifications too. If a silence muted the
"firing" message, the "resolved" one is muted as well while the silence is
active, but if the silence has ended by then, the recovery is sent.

## Uptime checks

**Uptime → New check** runs a check every `interval` (30s to 24h) from the
nex server:

- **HTTP(S)**: `GET`, `HEAD` or `POST` (empty body) to a URL. Up when the
  status is the expected one (default: any 2xx or 3xx) and, if set, the body
  (first 1 MiB) contains `body_contains`. Redirects are followed only with
  `follow_redirects` (at most 5). Each request opens a new connection, so the
  latency includes connecting and the TLS handshake. Invalid or untrusted
  certificates fail the check. `cert_expiry_days` (e.g. 14) sends a warning
  when the certificate expires within that many days, and a resolution once
  it is renewed.
- **TCP**: connects to `host:port`.

A check alerts (`<name> is down`) after `failure_threshold` consecutive
failures (default 3), and sends a recovery on the next success. Results
(status, latency, error) are kept for `server.alerts.uptime_history` (7 days)
and drive the 24-hour and 7-day uptime percentages and the latency and
availability charts. At most 100 checks; four run at a time.

> **Security:** checks run from the server's network and can reach internal
> addresses, cloud metadata endpoints and anything else the server can. That
> is often the point (checking internal services), so nex doesn't block
> private addresses; instead only **admins** can create or change checks and
> channels. Error messages show the status code or connection error, never
> the response body. Give the admin role only to people you would trust with
> network access from the server.

## Configuration

| Key | Default | Meaning |
|---|---|---|
| `server.alerts.enabled` | `true` | Evaluate rules, run uptime checks and send notifications. When false, objects can still be managed but nothing runs or is sent. |
| `server.alerts.eval_interval` | `1m` | How often rules are evaluated (at least 10s). |
| `server.alerts.notify_timeout` | `10s` | Per delivery attempt (1s to 2m). |
| `server.alerts.uptime_history` | `7d` | How long uptime results are kept. |
| `server.alerts.channels` | `{}` | Channels from the file, keyed by name. |
| `server.http.public_url` | `""` | Dashboard address for links in notifications. |

Resource use is small: each rule is one query per evaluation (on the
1-minute rollups or one count over the log index), and each uptime result is
one row in `meta.db` (100 checks every minute for 7 days is about a million
rows, roughly 50 MB).
