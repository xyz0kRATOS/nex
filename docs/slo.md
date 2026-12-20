# SLOs and log-based metrics

## Service level objectives

An SLO says how often a service should be good over a rolling window. nex
evaluates SLOs from the per-minute RED rollups it already keeps, so defining
one costs nothing at ingest.

| Field | Meaning |
|---|---|
| `service`, `operation` | The service (and optionally one operation, e.g. `GET /cart`) whose SERVER/CONSUMER requests count. |
| `kind` | `availability`: a request is good when it did not fail (span status error, or HTTP 5xx). `latency`: a request is good when it took at most `threshold_ms`. |
| `target` | The good fraction to meet, e.g. `0.999`. |
| `window_days` | Rolling window: 7, 28 or 30 days. |

Create SLOs on the **SLOs** page (admins) or with `POST /api/v1/slos`.

### What is reported

- **SLI**: good / total requests over the window.
- **Error budget**: `1 - target`, the share of requests allowed to be bad.
- **Budget remaining**: `1 - (bad/total) / (1 - target)`. 100% is untouched,
  0% is spent, negative is overspent.
- **Burn rate** over 1h, 6h and 24h: `(bad/total over that period) / (1 - target)`.
  At 1× the budget lasts exactly the window; at 14.4× over an hour, 2% of a
  30-day budget went in that hour. These are the usual multi-window alert
  thresholds (14.4× over 1h, 6× over 6h) and the page colours burn rates
  accordingly.
- **State**: `exhausted` when the budget is spent; `warning` under 25% left or
  burning ≥ 14.4× (1h) or ≥ 6× (6h); `no_data` without requests; else `ok`.
- **Burn-down**: the budget remaining through the window: allowed bad
  requests (budget × all requests in the window) minus bad requests so far.

### Accuracy and cost

The last 24 hours are read from 1-minute rollups, so 1h/6h/24h burn rates are
exact to the minute. Older complete hours come from the 1-hour rollups (built
about 10 minutes after each hour closes), so a 30-day SLO reads about 720
hourly rows plus 1,440 minute rows per operation. Latency SLOs count requests
under the threshold from the latency sketches, which have 1% relative
accuracy: a request up to ~2% slower than the threshold may count as good.
Windows longer than the 1-minute retention (`retention.metrics_1m`, 30 days
by default) still work through the hourly rollups.

### For alerting

`internal/server/slo` exposes `(*Service).BurnRates(ctx, id)`, which returns
the current 1h/6h/24h burn rates from the last 24 hours of 1-minute rollups,
for alert rules to evaluate.

## Log-based metrics

A log-based metric counts the log records matching a search, per minute:

```
name:  payment_declined
query: service:checkout "payment declined"
```

becomes the metric **`log.payment_declined`**, optionally with one series per
service (`group_by_service`). It is an ordinary metric: chart it on the
Metrics page (`agg=sum` for records per bucket, `rate` for records per
second), put it on dashboards, and use it in alert rules.

Define them under **Metrics → Log-based metrics** (admins) or with
`POST /api/v1/log-metrics`. The query uses the [log search syntax](api.md#search-syntax-q);
it must filter something (an empty search would count every record).

### How it works

Counting happens at ingest. Each incoming log record is checked in memory
against every definition (`host:`/`container:` terms against the record's
source, the rest with the same matcher as live tail), and every match adds
one to the metric's 1-minute rollup. The cost is proportional to the number
of definitions (at most 100) and is zero when none are defined: the ingest
path then does a single atomic load per request.

- **Only records received after the metric is defined are counted.** There
  is no backfill over stored logs; for a past period, use a log count panel
  or `GET /api/v1/logs/count`, which scans stored records (up to 7 days).
- Changing a definition's query changes what is counted from then on; the
  name can't change (it identifies the stored series).
- Deleting a definition stops counting; data already counted stays until
  retention removes it.
- Log metrics have no raw points: queries use 1-minute rollups even for
  short ranges, so the newest minute fills in as rollups flush (every 15s).
