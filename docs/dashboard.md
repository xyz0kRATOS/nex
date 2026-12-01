# Dashboard

The dashboard is built into nex-server: open `http://<server>:8080` and sign in.
On first start the admin password is printed once in the server log
(`docker compose logs nex-server | grep "first admin"`), unless you set
`NEX_ADMIN_PASSWORD`. Change it with `nexctl user passwd --email admin@localhost`.

Every view keeps its state in the URL (time range, query, filters), so you can
bookmark or share any page.

## Time range and refresh

The picker in the top bar offers relative ranges (last 5 minutes to 7 days)
and absolute ones. Relative ranges move with the clock: with auto-refresh on
(30s by default, per browser), the view follows new data. **Drag across any
time-series chart to zoom** into that window.

## Pages

| Page | What it shows |
|---|---|
| **Services** | Every service with throughput, error rate and p50/p95/p99 latency over the range, sortable; totals; the dependency table (caller → callee with error rate and latency per edge). |
| **Service detail** | Throughput, error rate and latency charts; deploy and container lifecycle events as dashed markers; container CPU and memory; **where its errors start** (see below); its dependencies and callers with per-edge error rate and p95/p99; top error signatures; recent warnings and errors. |
| **Dependency** | One caller → callee edge: call rate, error rate and p50/p95/p99 latency over time, measured on the caller's side. Open it from the dependency tables. |
| **Logs: search** | Full-text and field search (see below), newest first, with paging. Click a row for its attributes, host and container, trace link, "all logs of this trace" and "same error" (fingerprint) filters. |
| **Logs: live tail** | Streams matching records as they arrive (Server-Sent Events). Pause, clear; if the browser falls behind, skipped lines are counted rather than slowing ingestion. |
| **Errors** | Warning-and-above messages grouped by signature (ids, numbers, IPs and quoted values ignored), with counts and first/last seen; click a pattern to see its log lines. |
| **Traces** | Trace search by service, root operation, minimum duration and errors, newest or **slowest** first. A trace opens as a waterfall (below). |
| **Metrics** | Every metric nex has stored, with aggregation (avg/max/min/sum/last/rate) and grouping (by service, host, container or each series). The resolution (raw, 1-minute, 1-hour) is chosen from the range. |
| **Infrastructure** | Host CPU and memory over time; per-host CPU, memory, total memory, fullest disk and uptime; per-container CPU (share of its limit), memory, share of its memory limit and restart count. |

## Trace waterfall

Each span is a bar on a shared time ruler, nested under its parent; collapse
subtrees with the arrows. Colours identify services; failing spans are red.

- **Critical path** (dark band): the chain of work that determined how long
  the request took. Work off this path ran in parallel and did not delay the
  response. "Critical path only" hides everything else.
- **origin**: a failing span none of whose children failed. That is where the
  error started; failing spans above it only passed it on.
- **hot**: the span with the most self time (its duration minus time spent
  waiting on children), usually the first thing to optimise.

The span panel shows status, self time and time on the critical path,
attributes, recorded exceptions with stack traces, span events, and the logs
written while the span was active. When a trace's parent spans were not
received (sampling, an uninstrumented hop), it says so and shows the
fragments as separate roots.

## Where errors start

For a service, nex samples its 100 most recent failing traces, finds the
error origin in each, and groups them. When most failures start in a
dependency, the page says so ("80% of these failures started in a dependency,
not in checkout itself"), with the dependency's operation, error message and
an example trace. This is how nex separates "checkout is broken" from
"checkout is failing because payments is".

Calls to things that are not instrumented (databases, external APIs) appear
by peer name, e.g. `payments → postgresql:payments`. They are attributed
about 30 seconds after the call, once nex has waited for a matching server
span, so the newest half-minute of their call-rate charts under-counts.

## Log search syntax

```
service:checkout level:>=warn "payment declined" -timeout
```

| Term | Meaning |
|---|---|
| `word`, `"a phrase"` | full-text match |
| `-word`, `-service:x` | exclude |
| `service:pay*` | service name, `*` wildcards |
| `level:error`, `level:>=warn` | severity class or bound |
| `trace_id:…`, `span_id:…` | records linked to a trace or span |
| `fp:N` | one error signature |
| `host:…`, `container:…` | source host or container |
| `attr.KEY:VALUE` | attribute equality |

## Themes

Dark by default; switch in the sidebar. The choice is remembered per browser.

## Security

The dashboard is served with a strict Content-Security-Policy (same-origin
scripts and connections only, no framing). It loads no fonts, scripts or
images from other sites. Sessions use an HttpOnly cookie; see
[security.md](security.md).
