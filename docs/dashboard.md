# Dashboard

The dashboard is built into nex-server: open `http://<server>:8080` and sign in.
On first start the admin password is printed once in the server log
(`docker compose logs nex-server | grep "first admin"`), unless you set
`NEX_ADMIN_PASSWORD`. Change it with `nexctl user passwd --email admin@localhost`.

Every view keeps its state in the URL (time range, query, filters), so you can
bookmark or share any page. **Copy link** in the top bar copies the current
view with a relative range ("last 1h") turned into the absolute window it
covers now, so whoever opens the link later sees the same data.

## Time range and refresh

The picker in the top bar offers relative ranges (last 5 minutes to 7 days)
and absolute ones. Relative ranges move with the clock: with auto-refresh on
(30s by default, per browser), the view follows new data. **Drag across any
time-series chart to zoom** into that window.

## Pages

| Page | What it shows |
|---|---|
| **Incidents** | Open and resolved incidents with their likely cause. An incident shows its root-cause explanation with confidence, reasons and evidence links; error-rate and p95 charts of the affected services; a **timeline** from deploys and crashes through anomalies to recovery; its signals; and the other candidates considered. Acknowledge, assign, add notes, link a postmortem, and (admins) resolve or reopen; these actions appear in the timeline. With [AI features](ai.md) on, an AI summary panel with a Regenerate button. A pulsing pill in the sidebar shows open incidents on every page. See [Incidents](incidents.md). |
| **Ask** | Only with [AI features](ai.md) on. Ask a question in plain English ("why did payments fail at 3pm?"); the answer lists the queries the model ran and links to the traces, logs and incidents it used. |
| **Alerts** | What is firing now (rule series and failing uptime checks), alert **rules** with an editor and live preview, **silences** (one-off or weekly maintenance windows), notification **channels** with a Test button, and the notification log. Editing needs an admin. See [Alerts](alerts.md). |
| **Uptime** | HTTP(S) and TCP checks: status, 24-hour and 7-day uptime, average latency and days until the certificate expires; select a check for latency and availability charts over the chosen range and its recent failures. |
| **Services** | Every service with its health score, throughput, error rate and p50/p95/p99 latency over the range, sortable; totals; the dependency table (caller → callee with error rate and latency per edge). |
| **Service map** | The dependency graph, built from traces: callers on the left, nodes coloured by health with throughput, error rate and p95; edges sized by call rate, coloured by error rate and labelled with p95. Databases and external APIs appear dashed. Click a service for its health breakdown, an edge for its history; hover to highlight neighbours. |
| **Service detail** | Throughput, error rate and latency charts; deploy and container lifecycle events as dashed markers; container CPU and memory; its **health breakdown**; **where its errors start** (see below); its dependencies and callers with per-edge error rate and p95/p99; top error signatures; recent warnings and errors. |
| **Dependency** | One caller → callee edge: call rate, error rate and p50/p95/p99 latency over time, measured on the caller's side. Open it from the dependency tables. |
| **Logs: search** | Full-text and field search (see below), newest first, with paging. Click a row for its attributes, host and container, trace link, "all logs of this trace" and "same error" (fingerprint) filters. |
| **Logs: live tail** | Streams matching records as they arrive (Server-Sent Events). Pause, clear; if the browser falls behind, skipped lines are counted rather than slowing ingestion. |
| **Errors** | Warning-and-above messages grouped by signature (ids, numbers, IPs and quoted values ignored), with counts and first/last seen; click a pattern to see its log lines. |
| **Browser** | Real user monitoring from the [browser script](browser.md): page loads per minute and load time, JavaScript errors per page load, **Core Web Vitals** (LCP, INP, CLS, FCP, TTFB at p75) per route coloured good / needs improvement / poor, slowest routes, top JavaScript errors (linking to their logs), browser, OS and device breakdowns, and the slowest page views linking to their traces (marked when backend spans joined). A **Set up** panel shows the script tag to install. |
| **Traces** | Trace search by service, root operation, minimum duration and errors, newest or **slowest** first. A trace opens as a waterfall (below). |
| **Metrics** | Every metric nex has stored, with aggregation (avg/max/min/sum/last/rate) and grouping (by service, host, container or each series). The resolution (raw, 1-minute, 1-hour) is chosen from the range. |
| **Dashboards** | Your own and shared dashboards of panels (see below). |
| **SLOs** | Service level objectives with SLI, error budget left, 1h/6h/24h burn rates and a budget burn-down chart. See [SLOs](slo.md). |
| **Log-based metrics** | (from Metrics) Define a metric that counts log records matching a search. See [SLOs and log-based metrics](slo.md#log-based-metrics). |
| **Infrastructure** | Host CPU and memory over time; per-host CPU, memory, total memory, fullest disk and uptime; per-container CPU (share of its limit), memory, share of its memory limit and restart count. |
| **Admin** | (admins only) Users, API tokens, the audit log and the effective settings. See [Administration](admin.md). |

## Deploy markers and regressions

Deploys (`POST /api/v1/events` with `kind: deploy`) appear as dashed vertical
lines on the service page, Metrics and dashboard charts; hover a line for the
deploy's title and time. On the service page each deploy is compared with
the 15 minutes before it: if the error rate or p95 got clearly worse in the
15 minutes after, the page shows a **possible regression** banner, the line
turns red and the events table says why (thresholds in [API](api.md)).

## Saved searches

On the Logs page, **☆ Save** stores the current query with its time range
(relative ranges stay relative). **Saved ▾** lists yours and shared ones;
click one to open it. Any user can save private searches; admins can share
them with everyone.

## Custom dashboards

**Dashboards → Create**, then **✎ Edit** to add panels:

| Panel | Shows |
|---|---|
| Metric chart | any metric, with aggregation and grouping as on the Metrics page |
| Service RED chart | a service's (or operation's) request rate, error rate or p50/p95/p99 |
| Log count chart | records matching a log search over time |
| Stat tile | one number: last, avg, sum, min or max of any of the above over the range |

Panels sit in a 12-column grid: set width (1-12) and height (1-6 rows of
110 px), and reorder them with ◀ ▶ or by dragging while editing. Dashboards
use the shared time picker and auto-refresh, can carry a default range, and
show deploy markers. **⤓ Export** downloads the dashboard as JSON;
**Import JSON…** on the list creates one from such a file. Dashboards are
private to their owner unless an admin marks them shared.

## Downloads

Logs search results, the traces list, a metric query, service RED and every
dashboard panel have **⤓ CSV** and **JSON** download buttons. They download
from the API with `format=csv|json`, so they carry the same filters and range
as the view; a logs download holds up to 10,000 records.

## Health scores

Each service gets a score from 0 to 100 for the **last 15 minutes** ending at
the selected time. It is a weighted average of up to four parts, and the
breakdown shows each part's score, weight, input value and reason:

| Part | Weight | 100 when | 0 when |
|---|---|---|---|
| Errors | 40% | ≤ 0.1% of requests fail | ≥ 10% fail (log scale between) |
| Latency vs baseline | 30% | p95 ≤ 1.2× its own p95 over the previous 24 h | ≥ 4× (log scale) |
| Saturation | 15% | container CPU and memory below 70% of their limits | at 98%; −15 per crash restart and −30 per OOM kill |
| Dependencies | 15% | everything it calls is healthy | call-weighted health of what it calls |

Parts without data are left out and the others reweighted: latency is not
judged until a 24-hour baseline (50+ requests) exists, saturation needs
container metrics, dependencies need outgoing calls. **Healthy** is 80 and
above, **degraded** 50 to 79, **critical** below 50; **unknown** means no
request, resource or dependency data. Hover a score in the services table for
the reasons it is low.

## Trace waterfall

Each span is a bar on a shared time ruler, nested under its parent; collapse
subtrees with the arrows. Colours identify services; failing spans are red.

- **Critical path** (the solid band drawn over a bar): the chain of work that
  determined how long the request took. Work off this path ran in parallel and did not delay the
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

## Themes and small screens

Dark by default; switch in the sidebar. The choice is remembered per browser.

On a phone or a window narrower than 720 px the sidebar becomes a strip of
links above the page (scroll it sideways), panels stack in one column, and
wide tables scroll inside their panel.

## Security

The dashboard is served with a strict Content-Security-Policy (same-origin
scripts and connections only, no framing). It loads no fonts, scripts or
images from other sites. Sessions use an HttpOnly cookie; see
[security.md](security.md).
