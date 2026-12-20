# Incidents

nex watches every service and opens an **incident** when something stays
unusual. Each incident gets a timeline and a likely root cause, and every step
links to the evidence behind it: logs, traces, metrics, dependencies. All of it
is computed from rules you can read. No external service or LLM is needed;
an [optional AI summary](ai.md) can be added on top.

## Detection

Once a minute, the server evaluates the last complete minute. It waits 90
seconds so that minute's data has been rolled up. Each service is compared
with its **own previous hour**, using the median and the median absolute
deviation (MAD). A few spikes in the baseline therefore don't hide new ones.
A condition must hold for a number of consecutive minutes (the preset's
*persist*) before it counts.

| Signal | Fires when |
|---|---|
| Error rate | The error rate is far above the usual (z-score), above an absolute floor (count and rate), **or** above a level that is always anomalous (10% at medium) even without history. |
| Latency | p95 is a multiple of the usual median, at least N ms higher, and unusual by z-score. Optionally above a fixed per-service p95. |
| Traffic drop | Requests fall well below the usual, for services that normally get steady traffic. |
| Error log burst | Warning-and-above log lines per minute are far above the usual. |
| New error signature | A log signature (see [Errors](dashboard.md#pages)) not seen in the baseline appears repeatedly. |
| CPU / memory saturation | A container uses ≥ 90% of its CPU or memory limit (medium). |
| Crash restart / OOM kill | A container exits with a crash code, or is killed for running out of memory. These stay active for 5 minutes. |

While a signal stays anomalous, its baseline is **frozen** at the hour before
it began. A long outage therefore never becomes "normal". Detection is
stateless: each run re-reads the last three hours from the rollups, so
restarting the server loses nothing.

Relative checks need at least 10 minutes of history for a service. Static
levels (always-anomalous error rate or p95) work from the first minute.

### Sensitivity

| Preset | z | Persist | Always-anomalous error rate | Latency | Saturation |
|---|---|---|---|---|---|
| `low` | 6 | 3 min | 25% | 3× and +100 ms | 95% |
| `medium` (default) | 4 | 2 min | 10% | 2× and +50 ms | 90% |
| `high` | 3 | 1 min | 5% | 1.5× and +25 ms | 85% |

```yaml
server:
  incidents:
    enabled: true
    sensitivity: medium
    services:
      payments:
        sensitivity: high
        error_rate: 0.02 # always anomalous at 2% errors
        p95: 800ms # always anomalous above this p95
      batch-worker:
        disabled: true
```

## Grouping and lifecycle

- An anomaly joins an open incident when its service is the same as one
  already in it, or **directly connected** in the service map (either
  direction). Otherwise it opens a new incident. One failing database
  therefore gives one incident, not one per caller.
- **Severity** is `critical` when any service's error rate reaches 10% or a
  container is killed for out-of-memory; otherwise `warning`.
- An incident **resolves** after 5 minutes without anomalies. Crashes and new
  error signatures stay listed for a while after they happen, but only their
  actual occurrences count as activity. Its analysis is
  then frozen and its timeline ends with *Recovered*.

## Root cause

Candidates are the affected services, the services their failures start in,
and uninstrumented dependencies such as databases and external APIs. Each
rule adds points and one sentence of evidence:

| Rule | Points |
|---|---|
| Failing traces of an affected service start in the candidate (or in its calls to a dependency) | up to +4 (× share of sampled failing traces) |
| Failing traces start in the affected service itself | up to +3 |
| Its first anomaly came before everyone else's | +2 (+1 each on a same-minute tie) |
| Affected services call it, and nothing it calls is failing | +1.5 |
| It was deployed in the 30 minutes before its first anomaly (`POST /api/v1/events`) | +3 |
| A container crashed or was OOM-killed | +2.5 |
| CPU or memory saturation began before its errors or slowdown | +2 |
| Calls from an affected service to it started failing (≥5% and 5× usual) or slowing down (2× p95 and +50 ms) | +3 for an uninstrumented dependency, +1 for a service |

The highest score wins. Confidence is **high** when the score is at least 5
and leads the runner-up by 2, **medium** from 3, otherwise **low**. When no
rule fires, the service where anomalies first appeared is named, with low
confidence. The winner's reasons, the runners-up and their scores are all
shown, so you can see why nex concluded what it did.

The analysis produces one sentence, for example:

> checkout, gateway are failing because payments started failing 1m earlier,
> after its CPU at 96% of its limit.

## Timeline

The timeline merges, in time order:

- deploys and container events (crash exits, OOM kills, unhealthy checks) from
  up to 30 minutes before
- each anomaly's start
- new error signatures, with their message template
- saturation
- degraded calls between services
- recovery

Each entry links to its evidence: the service's warnings and errors in Logs,
failing or slowest traces, an example failing trace, the container metric, or
the caller → callee dependency page. Links open with the incident's time
window.

## Working an incident

Anyone signed in can **acknowledge** an open incident, **assign** it to a
user, add **notes**, and link a **postmortem** (an `http`/`https` URL). Admins
can **resolve** an incident by hand (with an optional note) and **reopen** a
resolved one. Every action is logged with who did it and when, and appears in
the incident's timeline next to the detected events. API tokens can read
incidents but not change them.

Manual state and detection follow two rules:

- **A manually resolved incident stays resolved.** Its signals are muted until
  they recover: an anomaly with the same service, kind and log signature whose
  current run began before the manual resolution is ignored. Only a new
  detection (the signal clears and fires again later) opens a new incident.
  Other anomalies are unaffected, including new ones on the same services.
- **A manually reopened incident is held open.** Detection keeps attaching
  anomalies to it, but it is never auto-resolved; resolve it by hand when done.

Acknowledging, assigning and notes don't affect detection.

## AI summaries (optional)

With [AI features](ai.md) enabled, nex asks Claude for a plain-English
summary of each incident: what happened, the likely root cause and next
steps, grounded in the rule-based analysis, the timeline, the top error
signatures and an example failing trace. It is shown in its own panel,
labelled with the model, and can be regenerated with a button. The
rule-based analysis is always computed and stored first and never depends on
the model.

Summaries are written by a background worker, at most every 5 minutes while
an incident is open and once more when it resolves, so a slow or failing API
never delays detection. Failures keep the previous summary and show the
error.

The Go extension point is `incidents.Summarizer`:

```go
type Summarizer interface {
	Summarize(ctx context.Context, inc incidents.Incident) (string, error)
}
```

## API

See [REST API](api.md#incidents): `GET /api/v1/incidents`,
`GET /api/v1/incidents/{id}` and the incident actions under
`POST /api/v1/incidents/{id}/…`.

## Limits

- One server evaluates everything. With 50 services, a run reads about three
  hours of 1-minute rollups once, then a few minutes per run (older minutes
  are cached).
- Detection uses SERVER/CONSUMER span rollups, so a service needs traces for
  the request signals. Log, saturation and crash signals work without traces.
- The root cause is a ranked hypothesis from the evidence nex has. Treat it as
  the place to start looking, not a verdict.
