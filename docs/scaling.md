# Scaling and protection

nex targets a small box (1 vCPU, 2 GB) handling about 2,000 events per
second. Three mechanisms keep one noisy or misbehaving client from taking it
down, and cut storage when you have more traces than you want to keep:

- **Ingest quotas**: rate limits per ingest token.
- **Cardinality limits**: caps on distinct resources, metric series and
  attribute sizes.
- **Trace sampling**: tail-based in the agent, head-based on the server.
  RED metrics and service edges stay exact either way.

All three are configured in `nex.yaml` ([configuration reference](config.md)).
With the defaults, quotas are unlimited, cardinality caps are generous and
sampling is off.

## Ingest quotas

Each ingest token has a token bucket per dimension. Quotas apply to ingest
tokens only: read tokens can't send data, and browser (RUM) tokens are
limited per token and per visitor address by `server.rum` instead (see
[Browser monitoring](browser.md#server-settings)).


| Setting | Default | Counts |
|---|---|---|
| `server.limits.logs_per_second` | `0` (unlimited) | log records |
| `server.limits.spans_per_second` | `0` | spans |
| `server.limits.points_per_second` | `0` | metric data points (histograms count once per point) |
| `server.limits.bytes_per_second` | `0B` | uncompressed OTLP protobuf bytes |
| `server.limits.burst` | `10s` | bucket size, as seconds of the rate |

A request is admitted while its buckets have tokens left; it may take them
negative (one large request is not rejected outright), and the debt delays
the next request. A request over quota is **rejected whole**: nothing from it
is stored. Clients get gRPC `RESOURCE_EXHAUSTED` with a `RetryInfo` delay, or
HTTP `429` with `Retry-After`. nex-agent treats that as retryable: it keeps
the batch in its disk spool and backs off, so throttling delays data instead
of losing it (unless the spool cap is reached).

Override the rates for one token (0 = the global default, `unlimited` = no
limit for that token):

```sh
nexctl token create --kind ingest --name edge-1 --rate logs=2000,bytes=5MiB
nexctl token update nexi_AbCd --rate spans=unlimited   # ID or PREFIX from token list
nexctl token list        # RATES column
```

Running servers pick up changes within 30 seconds (the token cache).

`GET /api/v1/status` reports `quotas`: per token, the records and bytes
accepted, requests throttled (by the limit that was hit) and the effective
limits.

The check costs about 50 ns and no allocations per request (a read-locked map
lookup and one mutex); bytes are measured only when a bytes rate applies.

## Cardinality limits

Each distinct resource (service instance, container, host) and each metric
series (name + resource + labels) gets a row in `meta.db` and an entry in an
in-memory id cache. A client sending a request id as a metric label, or a new
`container.id` per request, would grow both without bound. The caps:

| Setting | Default | |
|---|---|---|
| `server.limits.max_resources` | `10000` | distinct active resources |
| `server.limits.max_series` | `100000` | distinct active metric series |
| `server.limits.max_series_per_metric` | `20000` | active series of one metric name |
| `server.limits.active_window` | `1h` | resources and series unseen this long stop counting |
| `server.limits.max_attributes` | `128` | attributes kept per log record, span, resource or point |
| `server.limits.max_attribute_value_bytes` | `4KiB` | longer values are cut (at a UTF-8 boundary) |

"Active" means seen within `active_window`; entries are swept from the cache
every 30 seconds, so normal churn (redeployed containers) frees room by
itself. Past a cap:

- A **new metric series** is folded into its metric's overflow series: same
  name and resource, the single label `otel_metric_overflow="true"` (the
  OpenTelemetry SDK convention). The overflow series shows that data was
  cut and roughly how much; its values mix many series, so read them as a
  signal, not as a precise aggregate. Overflow series have their own budget
  (a tenth of `max_series`, at least 100); past that, points of new series
  are dropped.
- A **new resource** is mapped to an overflow resource for its service
  (`otel_metric_overflow="true"`). Logs, spans and metrics keep their service
  name. Past the overflow budget, all such data shares one global overflow
  resource.
- Known series and resources keep working normally.

Each case is counted in `ingested` in `/api/v1/status`
(`series_overflow_points`, `series_dropped_points`, `resource_overflow`,
`attributes_dropped`, `attributes_truncated`) and logged as a warning at most
once a minute per metric.

To find the offender:

```sh
curl -H "Authorization: Bearer $NEXR" 'http://nex:8080/api/v1/metrics/cardinality?limit=20'
```

returns active and rejected counts for resources and series against their
caps, and the metrics with the most active series (and the most rejected new
series). A cache hit costs no allocation; a miss past a cap is rejected
before touching `meta.db`, so a cardinality flood costs a map lookup per item.

## Trace sampling

### In the agent: tail-based

```yaml
agent:
  sampling:
    enabled: true
    probability: 0.1    # share of ordinary traces kept
    decision_wait: 10s  # how long a trace's spans are buffered
    slow_threshold: 1s  # any span this long keeps the trace
    max_spans: 50000    # memory bound
    services:
      payments: { slow_threshold: 300ms }
```

The agent buffers spans by trace id. When a trace's window closes it keeps
the whole trace if any span has status `ERROR` or an HTTP 5xx status
(`http.response.status_code` / `http.status_code`), or lasted at least the
service's slow threshold. Otherwise it keeps it with `probability`, decided
from a hash of the trace id, so every agent that sees part of the trace makes
the same choice. Spans arriving after the decision follow it (decisions are
remembered for the last `max_spans` traces). When the buffer reaches
`max_spans`, the oldest traces are decided early, so memory is bounded at
roughly `max_spans` spans (about 1 KB each for typical spans). On shutdown,
everything buffered is decided and flushed to the pipeline.

The agent's `/stats` endpoint reports `sampling`: traces kept for errors,
slowness and by probability, traces sampled out, spans kept and stubbed, and
traces decided early.

### On the server: head-based

For SDKs that send straight to the server, without an agent:

```yaml
server:
  sampling:
    enabled: true
    probability: 0.1
    keep_errors: true
```

Each span is stored if its trace id hash falls under `probability` (the same
hash as the agent, so all spans of a trace agree), or if it is itself an
error and `keep_errors` is on (errors of unsampled traces appear as partial
traces). The server cannot see the rest of a trace when it decides, so it
cannot keep slow traces the way the agent does; prefer agent sampling.
Spans that an agent already sampled are recognized (their scope carries
`nex.sampling.decided`) and not sampled again.

### Why RED metrics stay exact

Service request rates, error rates, latency percentiles and the service map
are computed by the server from spans at ingest. If sampled-out spans never
arrived, those numbers would undercount by the sampling factor. Instead:

- **Server sampling** happens after aggregation: every span feeds the RED
  and edge aggregates, and only the sampled ones are written to disk.
- **Agent sampling** does not discard spans of dropped traces: it sends them
  as **stubs**, stripped to what aggregation reads (ids, parent id, name,
  kind, start/end, status code, the HTTP status and peer attributes such as
  `db.system` or `peer.service`) and marked `nex.sampled_out=true`. The
  server aggregates stubs like any span and stores nothing for them.

So request, error and latency totals and edges are identical with or without
sampling (a test asserts equality on a mixed workload, for both modes),
rather than estimates scaled by an adjusted count. The cost is that stubs
still cross the network, but at a fraction of a full span's size, and the
disk, CPU and index costs of storage apply only to kept traces.
`ingested.sampled_out_spans` in `/api/v1/status` counts stubs and
head-sampled spans.

### Limitations

- A trace that spans several agents can be split: if one agent sees an error
  and another does not, the first keeps its part and the second may stub its
  part. The probabilistic choice always agrees; error and slow overrides are
  local to each agent.
- Spans arriving after their decision has been forgotten (more than
  `max_spans` traces later) start a new decision for that trace.
- Log records and metrics are never sampled; use quotas for those.
