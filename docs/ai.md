# AI features (optional)

nex can use Claude, Anthropic's model, for two things:

- **Incident summaries**: a plain-English account of what happened, the
  likely root cause and next steps, shown on each incident.
- **Ask**: a dashboard page (and `POST /api/v1/ask`) where you ask a question
  about your services in plain English, such as "why did payments fail at
  3pm?", and get an answer built from real queries, with the queries listed
  and links to the traces, logs and incidents used.

Both are **off by default**. Everything else in nex, including detection and
the rule-based root cause, works without them.

## What leaves your server

When enabled, nex sends data to Anthropic's API (`api.anthropic.com`):

- for summaries: the incident's title, services, signals, rule-based analysis
  and timeline, the top warning/error log templates of the affected services,
  and the spans (service, operation, status message, peer) of one example
  failing trace;
- for questions: the question, and the results of the read-only queries the
  model chooses to run: service and dependency statistics, log lines, error
  signatures, traces, metrics, deploy and container events, and incidents.

Log lines and error messages can contain anything your services write. Only
enable this if that data may be sent to Anthropic under your agreement with
them, and keep secrets out of logs. See [Security](security.md#ai-features-optional).

## Setup

```yaml
server:
  ai:
    enabled: true
    # api_key: prefer the environment variable below
```

```sh
NEX_SERVER_AI_ENABLED=true
NEX_SERVER_AI_API_KEY=sk-ant-...   # from https://platform.claude.com
```

The server logs `AI features enabled` at startup. All settings are in
[Configuration](config.md#ai-features).

## Model

The default model is `claude-opus-5-5`, Anthropic's current Opus model and
their recommended default: summaries and questions need careful reasoning
over noisy evidence, and its adaptive thinking spends more effort only where
needed. `server.ai.effort` (default `medium`) trades depth for cost and
latency. You can set any Claude model id in `server.ai.model`; a cheaper
model lowers cost at some loss of quality.

For the models that support it, requests enable Anthropic's server-side
refusal fallback: if a safety classifier declines a request, the API
re-serves it on a suitable model instead of failing it.

## Incident summaries

With `auto_summaries: true` (the default), a background worker writes a
summary when an incident opens, at most every 5 minutes while it is open, and
once more when it resolves. The **Regenerate** button asks for a new one at
any time (once per incident per minute). With `auto_summaries: false`,
summaries are only written on request.

The model gets the rule-based analysis as its starting point and is told to
ground every statement in the data, prefer the rule-based root cause unless
the evidence contradicts it, and suggest specific next steps. Its reply is
structured (what happened, root cause, next steps) and checked before it is
stored. A failed attempt keeps the previous summary and shows the error.

Summaries never block detection: they run off the detection loop with a
timeout, and the queue drops work rather than wait.

## Ask

The model answers with a bounded loop of **read-only** tools backed by the
same query engine as the dashboard:

| Tool | Data |
|---|---|
| `list_services` | Services with request rate, error rate, p95/p99 |
| `service_red` | One service's rate, errors and p95 over time |
| `list_dependencies` | Service-to-service calls with error rate and p95 |
| `search_logs` | Logs, with the [search syntax](api.md#search-syntax-q) (≤50 lines, bodies truncated) |
| `top_errors` | Most frequent warning+ log signatures |
| `search_traces` / `get_trace` | Trace summaries; one trace's spans (≤80, errors first) |
| `list_metrics` / `query_metric` | Metric names; one metric aggregated over time |
| `list_events` | Deploys and container events |
| `list_incidents` / `get_incident` | Incidents with their rule-based analysis |

Relative times in the question ("at 3pm") are resolved against the server's
current time in UTC unless you say otherwise. Tool time ranges default to the
last hour and are capped at 7 days.

Limits per question: `ask_max_steps` model requests (default 8; the last one
may not call tools, so the model must answer with what it has),
`ask_token_budget` tokens (default 200,000), 12 KB per tool result, a
5-minute deadline, and `user_requests_per_hour` questions plus summary
regenerations per user or API token (default 30). The answer says when it
was cut short.

Questions are allowed with a dashboard session or a read token.

## Safety

- Telemetry is untrusted: anyone who can make your services log text can
  try to instruct the model. It is passed as data with instructions not to
  follow it, and the model can only call read-only tools, so the worst a
  crafted log line can do is mislead an answer. Check the linked evidence.
- Answers and summaries are rendered as plain text with a small markdown
  subset (bold, code, lists, http(s) links), never as HTML.
- The API key is redacted from `config print` and never logged. Errors are
  reported by HTTP status only.

## Cost

Each summary is one model request with a few thousand input tokens. A
question takes one request per step; the conversation is prompt-cached, so
later steps mostly pay for new tokens. The token budget and per-user limit
bound the worst case. Watch usage in the Claude Console.

## Limitations

- Summaries describe what nex's data shows; they can still be wrong, so the
  panel links back to the evidence and labels the model.
- Ask has no memory between questions.
- The model sees at most the bounded slices of data the tools return; very
  broad questions get partial answers.
- nex talks to the Messages API with a small built-in HTTP client
  (`internal/server/ai/messages.go`, API version `2026-10-21`) rather than the
  Anthropic Go SDK, which would double the server binary. Like the SDKs, it
  retries 408/409/429/5xx and connection errors twice with backoff, honouring
  `retry-after` and `x-should-retry`; `server.ai.timeout` bounds the whole
  call, retries included.
