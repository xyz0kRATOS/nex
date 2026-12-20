# Grafana (Prometheus-compatible API)

nex serves the part of the Prometheus HTTP API that Grafana's **Prometheus
data source** uses, so you can chart nex metrics and service RED data in an
existing Grafana. Queries are written in a subset of PromQL, evaluated by
nex itself against its own storage; nothing is sent to a Prometheus server.

The API is under `/prometheus/api/v1` on the server's HTTP port, read-only,
and on by default (`server.prometheus.enabled`, see
[configuration](config.md#prometheus-api)).

## Data source setup

1. Create a read token:

   ```sh
   docker compose exec nex-server nexctl token create --kind read --name grafana
   ```

2. In Grafana: **Connections → Data sources → Add → Prometheus**.
   - **Prometheus server URL:** `https://nex.example.com/prometheus`
     (`http://nex-server:8080/prometheus` from a container on the same
     Compose network).
   - **Authentication:** none. Under **HTTP headers**, add
     `Authorization` with the value `Bearer nexr_…` (your token).
   - **Performance → Prometheus type:** `Prometheus`; leave the version on
     the detected one (nex reports `2.53.0` from `/status/buildinfo`).
   - **HTTP method:** POST (default) or GET; both work.
3. **Save & test.** Grafana runs `1+1` and lists metric names.

Read tokens can only read: the API has no write endpoints, and alerting /
recording rules (`/api/v1/rules`) are answered with an empty list.

### Authentication and CSRF

Every endpoint accepts a **read token** (`Authorization: Bearer nexr_…`) or a
**dashboard session cookie**, like the [REST API](api.md). Grafana uses the
token. Because Prometheus clients send queries as form-encoded `POST`s, which
a cross-site HTML form can also send, a `POST` authenticated by the session
**cookie** must come from the same origin (`Sec-Fetch-Site: same-origin`, or a
matching `Origin` header); otherwise it is refused with 403. Token-authenticated
requests carry no ambient credentials and are not checked. Ingest tokens are
refused.

## Metric names and labels

| nex data | Prometheus series |
|---|---|
| Metric `http.server.request.count` (OTel name) | `http_server_request_count`: every character outside `[a-zA-Z0-9_:]` becomes `_`; a leading digit gets a `_` prefix. The original name also works quoted: `{"http.server.request.count"}`. |
| Point attributes (`http.method`) | Labels with the same mapping (`http_method`). |
| Resource | `service`, `host`, `container` labels. |
| Gauge | Gauge, as stored. |
| Monotonic sum (counter), cumulative | Counter, as stored: `rate()` / `increase()` work, resets included. |
| Monotonic sum, **delta** temporality | Counter made cumulative by summing deltas from the start of the queried window, so `rate()` / `increase()` work. Absolute values are relative to the window. |
| Non-monotonic sum (up-down counter) | Gauge. |
| Histogram `http.server.duration` | `http_server_duration_bucket{le="…"}` (cumulative buckets, `+Inf` = count), `http_server_duration_sum`, `http_server_duration_count`. |
| Log-based metric `log.payment_errors` | `log_payment_errors`, a counter (`rate()`, `increase()`). |

If two stored names map to the same Prometheus name (`a.b` and `a_b`), both
are returned under it. `/api/v1/metadata` reports each name's type and unit.

### Synthetic RED metrics

nex's per-minute request totals (from traces) are exposed as:

| Series | Type | Labels |
|---|---|---|
| `nex_requests_total` | counter | `service`, `operation` |
| `nex_errors_total` | counter | `service`, `operation` |
| `nex_request_duration_seconds` | gauge per minute (hour) of data | `service`, `operation`, `quantile` = `0.5`, `0.95`, `0.99` |
| `nex_request_duration_seconds_bucket` | counter (histogram buckets) | `service`, `operation`, `le` = 0.005 … 10, `+Inf` |
| `nex_request_duration_seconds_sum`, `_count` | counter | `service`, `operation` |
| `nex_edge_requests_total`, `nex_edge_errors_total`, `nex_edge_request_duration_seconds{quantile}`, `nex_edge_request_duration_seconds_bucket/_sum/_count` | as above | `parent`, `child` |

`quantile` series come straight from nex's latency sketches (1% accurate) for
one minute (or hour) of traffic of one operation; averaging them across
operations is not a percentile. To aggregate, use the buckets:
`histogram_quantile(0.95, sum by (le) (rate(nex_request_duration_seconds_bucket{service="shop"}[5m])))`.
Bucket counts are estimated from the same sketches.

## Resolution

Like the [metric query API](api.md#metrics), each selector reads:

- **raw points** when the step is under a minute or the range selector is
  under 5 minutes, the data is within `retention.metrics_raw`, and the query
  spans at most 2 days;
- else **1-minute rollups** (step under an hour or range under 2 hours,
  within `retention.metrics_1m`, span at most 62 days);
- else **1-hour rollups**.

A rollup sample is stamped at the end of its minute or hour. On rollups a
gauge's value is the bucket average and `min_over_time` / `max_over_time` use
the bucket's real minimum / maximum. RED metrics and log-based metrics exist
only as rollups. Histograms are stored only as raw points, so their buckets
are available within `metrics_raw` retention.

Use a range of at least 4× the resolution, e.g. `rate(x[$__rate_interval])`
in Grafana, or `[5m]` on 1-minute data: with fewer than two samples in a
window, `rate()` returns nothing. As in Prometheus, `rate()` and `increase()`
extrapolate to the window's edges, so on sparse data `increase()` is an
estimate, not an exact count.

## Supported PromQL

- **Selectors:** `name{label="v", label!="v", label=~"re", label!~"re"}`,
  quoted names `{"dotted.name"}`, range selectors `[5m]`, `offset 1h`
  (including negative). Regexes are RE2, fully anchored as in Prometheus
  (`.` also matches newlines), at most 1 KiB. Instant selectors look back 5
  minutes.
- **Range functions:** `rate`, `irate`, `increase`, `delta`, `idelta`,
  `changes`, `resets`, `avg_over_time`, `min_over_time`, `max_over_time`,
  `sum_over_time`, `count_over_time`, `last_over_time`, `present_over_time`.
- **Other functions:** `histogram_quantile`, `abs`, `ceil`, `floor`, `round`
  (with optional `to_nearest`), `sqrt`, `exp`, `ln`, `log2`, `log10`, `sgn`,
  `clamp`, `clamp_min`, `clamp_max`, `time()`, `vector()`, `scalar()`.
- **Aggregations:** `sum`, `avg`, `min`, `max`, `count`, `group`, `stddev`,
  `stdvar`, `topk`, `bottomk`, `quantile`, with `by (…)` or `without (…)`
  before or after the argument.
- **Binary operators:** `+ - * / % ^`; comparisons `== != > < >= <=` (filter,
  or `bool` for 0/1); `and`, `or`, `unless`; between scalars, vector and
  scalar, or two vectors with **one-to-one** matching (`on (…)`,
  `ignoring (…)`). Precedence and associativity follow Prometheus.
- Parentheses, unary minus, numbers (`1e3`, `0x1f`, `Inf`, `NaN`), strings,
  `# comments`.

Not supported (answered with a `bad_data` error that lists what is):
subqueries, the `@` modifier, `group_left` / `group_right`,
`label_replace` / `label_join`, `absent`, `predict_linear`, `deriv`,
`count_values`, native histograms, exemplars (always empty) and rules.

## Endpoints

All under `/prometheus/api/v1`. Responses use the Prometheus format:
`{"status":"success","data":…}` or
`{"status":"error","errorType":"bad_data","error":"…"}`. Timestamps are
float unix seconds; sample values are strings (`"NaN"`, `"+Inf"`).

| Endpoint | Notes |
|---|---|
| `GET/POST /query` | `query`, `time` (unix seconds or RFC 3339; default now), `timeout`. Result types `vector`, `scalar`, `matrix` (for `x[5m]`), `string`. |
| `GET/POST /query_range` | `query`, `start`, `end`, `step` (seconds or a duration like `15s`), `timeout`. Always a `matrix`. |
| `GET/POST /series` | `match[]` (required, up to 20), `start`, `end`, `limit`. |
| `GET/POST /labels` | `match[]`, `start`, `end`, `limit`. |
| `GET /label/{name}/values` | `match[]`, `start`, `end`, `limit`. `__name__` without `match[]` lists every metric name. |
| `GET /metadata` | `metric`, `limit`. |
| `GET /status/buildinfo` | Emulated Prometheus version. |
| `GET/POST /format_query` | The parsed query, normalized. |
| `GET/POST /query_exemplars`, `GET /rules`, `GET /alerts` | Always empty. |

`start`/`end` default to the last 24 hours on the listing endpoints, which
return at most 10,000 entries (with a warning when cut).

### Limits

| Limit | Default | Error |
|---|---|---|
| Query length | 16 KiB | `bad_data` |
| Request body | 256 KiB | `bad_data` |
| Selectors per query / matchers per selector / nesting | 32 / 32 / 64 | `bad_data` |
| Steps per series (`max_points`) | 11,000 | `bad_data`, as Prometheus |
| Series per query (`max_series`) | 500 | `execution` (422) |
| Samples loaded + points computed (`max_samples`) | 5,000,000 | `execution` (422) |
| Evaluation time (`timeout`) | 30s | `timeout` (503) |
| Concurrent queries (`max_concurrent`) | 4; others wait within their timeout | `timeout` (503) |

## Example: RED dashboard for one service

Import this in Grafana (**Dashboards → New → Import**), pick the nex data
source for `DS_NEX`, and choose a service.

```json
{
  "title": "nex RED",
  "__inputs": [{ "name": "DS_NEX", "type": "datasource", "pluginId": "prometheus", "label": "nex" }],
  "templating": {
    "list": [
      {
        "name": "service",
        "type": "query",
        "datasource": { "type": "prometheus", "uid": "${DS_NEX}" },
        "query": { "query": "label_values(nex_requests_total, service)", "refId": "service" },
        "refresh": 2
      }
    ]
  },
  "time": { "from": "now-6h", "to": "now" },
  "panels": [
    {
      "title": "Requests / s",
      "type": "timeseries",
      "gridPos": { "x": 0, "y": 0, "w": 8, "h": 8 },
      "datasource": { "type": "prometheus", "uid": "${DS_NEX}" },
      "targets": [
        {
          "refId": "A",
          "expr": "sum by (operation) (rate(nex_requests_total{service=\"$service\"}[$__rate_interval]))",
          "legendFormat": "{{operation}}"
        }
      ],
      "fieldConfig": { "defaults": { "unit": "reqps" } }
    },
    {
      "title": "Error ratio",
      "type": "timeseries",
      "gridPos": { "x": 8, "y": 0, "w": 8, "h": 8 },
      "datasource": { "type": "prometheus", "uid": "${DS_NEX}" },
      "targets": [
        {
          "refId": "A",
          "expr": "sum(rate(nex_errors_total{service=\"$service\"}[$__rate_interval])) / sum(rate(nex_requests_total{service=\"$service\"}[$__rate_interval]))",
          "legendFormat": "errors"
        }
      ],
      "fieldConfig": { "defaults": { "unit": "percentunit", "min": 0 } }
    },
    {
      "title": "Latency",
      "type": "timeseries",
      "gridPos": { "x": 16, "y": 0, "w": 8, "h": 8 },
      "datasource": { "type": "prometheus", "uid": "${DS_NEX}" },
      "targets": [
        {
          "refId": "A",
          "expr": "histogram_quantile(0.5, sum by (le) (rate(nex_request_duration_seconds_bucket{service=\"$service\"}[$__rate_interval])))",
          "legendFormat": "p50"
        },
        {
          "refId": "B",
          "expr": "histogram_quantile(0.95, sum by (le) (rate(nex_request_duration_seconds_bucket{service=\"$service\"}[$__rate_interval])))",
          "legendFormat": "p95"
        },
        {
          "refId": "C",
          "expr": "histogram_quantile(0.99, sum by (le) (rate(nex_request_duration_seconds_bucket{service=\"$service\"}[$__rate_interval])))",
          "legendFormat": "p99"
        }
      ],
      "fieldConfig": { "defaults": { "unit": "s" } }
    }
  ],
  "schemaVersion": 39
}
```

Grafana's `label_values(metric, label)` variable queries use
`/label/{name}/values` with `match[]`, which nex supports.

## Checking from the command line

```sh
TOKEN=nexr_…
curl -H "Authorization: Bearer $TOKEN" \
  --data-urlencode 'query=sum by (service) (rate(nex_requests_total[5m]))' \
  --data-urlencode "start=$(( $(date +%s) - 3600 ))" \
  --data-urlencode "end=$(date +%s)" --data-urlencode step=60 \
  https://nex.example.com/prometheus/api/v1/query_range
```
