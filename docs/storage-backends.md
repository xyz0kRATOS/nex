# Storage backends

nex-server keeps telemetry (logs, traces, metrics and the rollups computed
from them) behind one Go interface, `store.TelemetryStore`. The only
implementation is embedded SQLite, which fits the target of a single small
machine (up to ~50 services and a few thousand events per second; see the
[server benchmark](benchmarks/server.md)). The interface exists so a
ClickHouse backend can be added later for larger installs as a contained
piece of work. **ClickHouse is not implemented**; this page describes the
boundary, the conformance suite a backend must pass, and design notes for a
ClickHouse backend.

## Selecting a backend

```yaml
server:
  data_dir: /var/lib/nex
  storage:
    backend: sqlite # the only valid value today
```

`nex-server config validate` rejects any other value (`clickhouse` with
"not implemented yet").

## What is behind the interface

| Behind `store.TelemetryStore` (data plane) | Not behind it (control plane, always SQLite `meta.db`) |
|---|---|
| Log records and their full-text index | Users, sessions, API and browser tokens |
| Spans and per-trace summaries | Incidents and their action log |
| Raw metric points and histogram points | Alert channels, rules, rule state, silences, notification log |
| 1-minute and 1-hour rollups: metric min/max/sum/count/last, RED and edge totals with latency sketches, error-signature counts | Uptime checks and results |
| Dimension tables: resources, services, metric series, error signatures (templates) | Saved searches, dashboards |
| Lifecycle and deploy events | SLO and log-based metric definitions |
| Small persistent state (`KV`, e.g. hourly-rollup progress), retention | Token usage counters |

The control plane is small, transactional and relational, and stays in
SQLite even when telemetry moves elsewhere: a ClickHouse deployment would
still open `meta.db` for it (and `nexctl` only ever touches it).

## Packages

```
internal/server/store/            backend-neutral: row types (Batch, LogRow, SpanRow, ...),
                                  the TelemetryStore interface and its query/row types,
                                  Writer (bounded queue that coalesces batches)
internal/server/store/sqlite/     the SQLite backend (partitioned files, schema, id caches,
                                  every telemetry SQL statement); also exposes Meta *sql.DB
internal/server/store/storetest/  the conformance suite
```

Consumers (`ingest`, the aggregator, `query`, `promapi`, the hourly rollup
and retention jobs, `incidents`, the API) depend only on `store`. Only
`server.go` (wiring) and `nexctl` import `store/sqlite`.

## The interface

`TelemetryStore` is the union of eight smaller interfaces. Methods are
domain operations rather than SQL; read methods either return small results
or stream rows to a callback, so hot paths make one interface call per
query, not per row. All methods are safe for concurrent use except `Write`,
which only the Writer calls.

| Interface | Methods | Used by |
|---|---|---|
| `TelemetryWriter` | `Write(batch)`, `MergeRollups`, `PutRollups(resolution)`, `InsertEvents`, `UpsertFingerprints` | Writer, aggregator, hourly rollup job, ingest, events API |
| `Dimensions` | `ResourceID`, `OverflowResourceID`, `SeriesID`, `OverflowSeriesID`, `SetLimits`, `Cardinality`, `TouchService`, `ServiceList`, `FlushMeta`, `Resources`, `ResourceIDs`, `ServicesWithResourceAttr` | ingest (hot path, cached), query, promapi, incidents |
| `LogReader` | `SearchLogs` (page + opaque cursor), `CountLogs`, `LogHistogram`, `FingerprintTemplate` | log search/export, alert rules, log counts, top errors |
| `TraceReader` | `SearchTraces`, `TraceSpans`, `FailingTraceIDs`, `SpanAttrCounts`, `SlowestSpans` | trace search and detail, error origins, browser monitoring |
| `MetricReader` | `FindSeries`, `MetricNames`, `MetricCatalog`, `ScanPoints`, `ScanHistograms`, `HistogramBounds` | metric queries, PromQL, browser vitals |
| `RollupReader` | `ScanRED`, `REDPairs`, `ScanMetricRollups`, `ErrorCounts` | services, RED, edges, health, SLOs, anomaly detection, PromQL, hourly rollups |
| `EventReader` | `Events` | events, deploy checks, health |
| `Maintenance` | `KV`, `SetKV`, `Oldest`, `DropExpired`, `PruneFingerprints`, `PruneEvents`, `Usage`, `Ping`, `Close` | jobs, status, readiness |

Backends may also implement optional capabilities that callers
type-assert for. `store.Backupper` (`BackupFiles`, `SnapshotFile`,
`SchemaVersions`, `Dir`) is how [backups](backup.md) take consistent
per-file snapshots while ingest continues; the SQLite backend implements it
with SQLite's online backup API. A ClickHouse backend would omit it (the
backup endpoint then answers 501) and rely on ClickHouse's own backups, with
`meta.db` still backed up as a file.

See the doc comments in `internal/server/store/backend.go` for the exact
contract of each method. Conventions:

- **Time units:** logs, spans and events in unix nanoseconds; raw metric
  points in unix milliseconds; rollup rows in unix seconds at the start of
  their minute or hour. Ranges are half-open `[from, to)` except `Events`,
  whose upper bound is inclusive.
- **Filters are backend-neutral.** `store.LogFilter` carries the parsed
  search: full-text words and phrases (case-insensitive), negated words,
  service globs, severity bounds, trace/span id, error signature, resource
  ids (resolved from `host:`/`container:` terms with `ResourceIDs`; an empty
  non-nil list matches nothing) and attribute equality tests (a missing
  attribute matches a negated test). Globs use `*` and, like SQL `LIKE`,
  match ASCII case-insensitively; exact values match exactly.
- **Attributes** travel as JSON objects (`LogRow.Attrs`, `SpanRow.Attrs`),
  span events as a JSON array, histogram bounds and counts as JSON arrays.
- **Sketches** (latency quantiles, `internal/sketch`) are written as
  `*sketch.Sketch` and read back encoded (`sketch.Decode`). Merging two
  sketches adds their bucket counts, so it is associative and commutative.
- **Ordering:** `Ordered` scans deliver rows in ascending timestamp order
  within each storage period, periods newest first (SQLite: per partition
  file). Consumers aggregate per series or bucket and sort where order
  matters; they must not assume a global order across periods.
- **Rollup writes:** `MergeRollups` adds into existing 1-minute rows
  (counts and sums add, sketches merge, min/max combine, `last` replaces), so
  data replayed late from an agent's spool is counted. `PutRollups` replaces
  rows (the hourly job rebuilds whole hours from the minute rows).
- **Retention** is by period: `DropExpired(kind, cutoff)` removes data whose
  whole period ended by the cutoff and reports the periods dropped.

### Writes

`store.Writer` is backend-neutral: a bounded queue (backpressure surfaces as
`RESOURCE_EXHAUSTED` / 429 to clients) that coalesces batches for up to
200ms or 20,000 rows and calls the backend's `Write` once per coalesced
batch from a single goroutine. The SQLite backend splits the batch by daily
partition and writes each part in one transaction. A batch-oriented backend
gets large inserts for free.

## Conformance suite

`storetest.Run(t, open)` runs 19 write-then-query scenarios against a fresh
store per scenario. Data spans several UTC days so time-partitioned
backends are exercised across boundaries. It covers:

- dimensions: stable ids, resource lookup, host/container globs (and their
  case rules), resource-attribute search, cardinality caps and overflow
  ids, service activity;
- the Writer: queueing, draining on shutdown, commit callback, stats;
- logs: newest-first pagination through an opaque cursor without loss or
  repeats (including equal timestamps), the half-open window, every filter
  kind and their combination, `CountLogs` agreeing with search, the
  histogram, error signature upsert/prune;
- traces: newest-first and slowest-first search, each filter, summaries
  merged across days, full span round trip, failing traces, attribute
  group counts, slowest spans;
- metrics: series lookup and ordering, name and catalog listings, raw point
  ranges, replacement and ordering, callback errors stopping a scan,
  histogram points and bounds;
- rollups: merge semantics across a day boundary, key filters (`nil` vs
  empty string), sketches, edge rows, distinct pairs, replacement at 1h,
  error counts raw and as totals;
- events (inclusive bound, service filter, limit, prune), `KV`, `Oldest`,
  `Usage`, `Ping`, and retention of logs, spans and points.

The SQLite backend runs it in `TestConformance`
(`internal/server/store/sqlite/conformance_test.go`); a new backend adds the
same three-line test. Passing the suite plus the existing end-to-end tests
(which go through the interface) is the bar for a backend.

## Design notes: a ClickHouse backend

Not implemented. What it would need, mapped onto the interface:

**Tables** (one database, `PARTITION BY toYYYYMMDD(ts)` for raw data,
`toYYYYMM(ts)` for hourly rollups):

| Table | Engine | Order key | Notes |
|---|---|---|---|
| `logs` | MergeTree | `(service, ts)` | `id UInt64` (e.g. a per-insert sequence or `generateSnowflakeID()`) for the cursor; `attrs Map(LowCardinality(String), String)`; `body String` with a full-text index (below); `fp Int64`, bloom filter skip indexes on `trace_id`, `fp`. |
| `spans` | ReplacingMergeTree | `(trace_id, span_id)` | Replace on the same key, like SQLite's `INSERT OR REPLACE`; a projection or skip index on `(service, start)`. |
| `traces` | AggregatingMergeTree | `trace_id` | `min(start)`, `max(end)`, `sum(spans)`, `sum(errors)`, root via `argMaxIf(root_service, ..., root_service != '')`. Merging across days is then native (SQLite merges partition rows in Go). |
| `points`, `hist_points` | ReplacingMergeTree | `(series_id, ts)` | |
| `metric_rollup_1m/1h` | AggregatingMergeTree | `(series_id, ts)` | `min`, `max`, `sum`, `count`, `argMax(last, ts)`. |
| `service_red_1m/1h`, `service_edges_1m/1h` | AggregatingMergeTree | `(service, operation, ts)` | `calls`, `errors`, `dur_sum` summed; the sketch as `Map(Int32, UInt64)` of bucket counts summed with `sumMap`, plus its zero count. |
| `error_counts_1m/1h` | AggregatingMergeTree | `(service, fp, ts)` | `sum(count)`, `max(sev)`. |

**Rollup writes.** `MergeRollups` must not read-modify-write (SQLite does,
inside one transaction): insert the deltas and let the aggregating engine
merge them, reading with `GROUP BY` (or `FINAL`) so unmerged parts are
combined. The nex sketch is a sparse map of logarithmic buckets, so storing
the buckets as a `Map` makes it mergeable inside ClickHouse; quantiles and
`CountAtMost` are still computed in Go from the merged buckets (encode
them into the `sketch` binary format for `REDRow.Sketch`). The hourly
rollup could become a materialized view from the minute tables, with
`PutRollups(Res1h)` a no-op and `KV("rollup1h_upto")` still recording
progress for SLO queries.

**Full-text search.** `LogFilter.Words` are case-insensitive token and
phrase matches (SQLite FTS5, `unicode61` tokenizer with diacritics folded).
In ClickHouse: a `text` (inverted) index or `tokenbf_v1` skip index on
`lower(body)`, `hasTokenCaseInsensitive(body, w)` for single words and
`positionCaseInsensitiveUTF8(body, phrase) > 0` for phrases (the index
narrows granules, the function confirms). Without positive words, negated
words are substring tests (`NOT ilike`). Diacritic folding has no exact
equivalent; the conformance suite only uses ASCII text.

**Attributes.** `attrs['key'] = 'value'` for equality; a missing key yields
`''` in a `Map`, so a negated test must be `NOT (mapContains(attrs, k) AND
attrs[k] = v)` to keep "missing matches negation". Span attribute grouping
(`SpanAttrCounts`) is `GROUP BY attrs['browser.name'], ...`.

**Globs** translate to `ilike` with `%`, `_` and `\` escaped, matching the
ASCII case-insensitivity of SQLite `LIKE` (exact values use `=`).

**Ordering and cursors.** `SearchLogs` sorts by `(ts DESC, id DESC)` and
encodes `ts:id` as the cursor, like SQLite. `Ordered` scans can sort
`ORDER BY toDate(ts) DESC, ts` to keep the per-period contract, or fully
ascending.

**Retention.** `TTL ts + INTERVAL n DAY DELETE` with
`ttl_only_drop_parts = 1` drops whole parts, the equivalent of deleting a
SQLite file; `DropExpired` can also `ALTER TABLE ... DROP PARTITION` for
partitions past the cutoff and report them, so the job keeps logging
what it dropped.

**Dimensions.** Resource and series ids are assigned on the ingest hot
path from in-memory caches with cardinality caps. The simplest ClickHouse
backend keeps these tables (and services, error signature templates,
events) in `meta.db` by reusing the SQLite backend's dimension code, and
stores only the high-volume tables in ClickHouse. Queries that join a
dimension (series by name, resources by host) resolve ids first and then
filter by id, which is already how the query engine works.

**Batching.** ClickHouse wants few, large inserts; the Writer already
coalesces up to 20,000 rows, and `async_insert = 1` covers bursts.

## Known quirks kept for compatibility

These behaviours come from the SQLite implementation; they were kept
unchanged when the interface was introduced, and a new backend may differ
where the contract leaves room:

- A trace whose summary lands in two daily partitions (spans on both sides
  of midnight) is listed once with spans and errors added, but its start,
  duration and root come from the newest day's summary.
- The Prometheus API accumulates delta sums and RED counters in scan order;
  for a range crossing a period boundary this produces a counter reset at
  the boundary, which `rate()` and `increase()` mostly absorb.
