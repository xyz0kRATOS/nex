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
| **Service detail** | Throughput, error rate and latency charts; deploy and container lifecycle events as dashed markers; container CPU and memory; the service's top error signatures; recent warnings and errors. |
| **Logs: search** | Full-text and field search (see below), newest first, with paging. Click a row for its attributes, host and container, trace link, "all logs of this trace" and "same error" (fingerprint) filters. |
| **Logs: live tail** | Streams matching records as they arrive (Server-Sent Events). Pause, clear; if the browser falls behind, skipped lines are counted rather than slowing ingestion. |
| **Errors** | Warning-and-above messages grouped by signature (ids, numbers, IPs and quoted values ignored), with counts and first/last seen; click a pattern to see its log lines. |
| **Traces** | Trace search by service, minimum duration and errors. A trace shows its spans as a tree with timing bars, span attributes, and every log carrying the trace id. (The full waterfall with critical path arrives in M5.) |
| **Metrics** | Every metric nex has stored, with aggregation (avg/max/min/sum/last/rate) and grouping (by service, host, container or each series). The resolution (raw, 1-minute, 1-hour) is chosen from the range. |
| **Infrastructure** | Host CPU and memory over time; per-host CPU, memory, total memory, fullest disk and uptime; per-container CPU (share of its limit), memory, share of its memory limit and restart count. |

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
