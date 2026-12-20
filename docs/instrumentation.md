# Connecting your applications

nex accepts standard OpenTelemetry (OTLP), so any OTel SDK works. There are
three ways to get data in; most setups use all three.

| What | How | Setup |
|---|---|---|
| Container logs, container and host metrics, restarts/OOM kills | nex-agent's Docker and host collectors | None: run the agent |
| Traces (and optionally metrics/logs) | OTel SDK in your app → agent's local OTLP receiver | Set two environment variables |
| Log files outside Docker | nex-agent file collector | One `files` entry in `nex.yaml` |
| What your website's visitors experience (page loads, Web Vitals, JS errors) | The nex-rum.js script in your pages | One `<script>` tag ([browser monitoring](browser.md)) |

## 1. Run the agent next to your services

On the nex host, the bundled `compose.yaml` already runs one. On every other
host, see [agent.md](agent.md#running-it). The agent listens for OTLP on
`127.0.0.1:4317` (gRPC) and `127.0.0.1:4318` (HTTP). When it runs in Docker
next to your containers, put them on a shared network and use `nex-agent:4317`.

## 2. Point your OTel SDK at it

Every OTel SDK reads the same environment variables:

```sh
OTEL_SERVICE_NAME=checkout
OTEL_EXPORTER_OTLP_ENDPOINT=http://nex-agent:4317   # or http://127.0.0.1:4317 on the host
OTEL_EXPORTER_OTLP_INSECURE=true                    # plaintext to the local agent
```

The agent adds host attributes and the ingest token, batches and buffers, so
the app needs no nex-specific configuration.

On the host that also runs nex-server, the server owns port 4317, so the agent's
receiver is moved (to `127.0.0.1:14317` in [linux.md](linux.md)); use that port
there.

To send straight to the server instead (no agent), point the SDK at
`https://nex.example.com` (443 behind the compose `tls` profile, which takes
both OTLP/gRPC and OTLP/HTTP; `:4317` for gRPC when the server has its own
certificate) and add the token:

```sh
OTEL_EXPORTER_OTLP_HEADERS="authorization=Bearer nexi_…"
```

### Language quick reference

| Language | Packages | Notes |
|---|---|---|
| Go | `go.opentelemetry.io/otel`, `.../sdk`, `.../exporters/otlp/otlptrace/otlptracegrpc`, `go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp` | See `demo/main.go` for a complete minimal example. |
| Node.js | `@opentelemetry/sdk-node`, `@opentelemetry/auto-instrumentations-node` | `node --require @opentelemetry/auto-instrumentations-node/register app.js` |
| Python | `opentelemetry-distro`, `opentelemetry-exporter-otlp` | Run `opentelemetry-bootstrap -a install` once after `pip install` (it adds the instrumentation for the libraries you use, e.g. Flask; without it no spans are created), then `opentelemetry-instrument python app.py` |
| Java | OpenTelemetry Java agent | `java -javaagent:opentelemetry-javaagent.jar -jar app.jar` |
| .NET | `OpenTelemetry.Extensions.Hosting`, `OpenTelemetry.Exporter.OpenTelemetryProtocol` | |

Auto-instrumentation creates SERVER spans for incoming requests and CLIENT
spans for outgoing calls and database queries. That is all nex needs to build
request/error/latency (RED) stats per service and the dependency edges between
services.

## 3. Make logs link to traces

nex links a log record to a trace when the record carries the trace id. With
OTel log exporters this is automatic. For logs written to stdout and collected
by the agent, include the ids in the line. Any of these forms is recognized:

```json
{"level":"error","msg":"charge failed","trace_id":"4bf92f3577b34da6a3ce929d0e0e4736","span_id":"00f067aa0ba902b7"}
```

```
ERROR charge failed trace_id=4bf92f3577b34da6a3ce929d0e0e4736 span_id=00f067aa0ba902b7
```

```
traceparent=00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01
```

Most OTel logging bridges (Go `slog`, Python `logging`, Java Logback/Log4j MDC,
Node pino/winston instrumentations) can inject these fields. `demo/main.go`
shows a ten-line `slog` handler that does it.

Use **JSON logs** where you can: the level and message are read from standard
keys (`level`/`severity`, `msg`/`message`), and other fields become searchable
attributes (`attr.order_id:123`).

## 4. Name your services

The `service.name` shown in nex comes from:

- traces and OTLP data: `OTEL_SERVICE_NAME` (or the `service.name` resource attribute)
- container logs and metrics: the `nex.service` label, then the Compose service
  name, then the container name

Keep them the same for one service (for example, name the Compose service
`checkout` and set `OTEL_SERVICE_NAME=checkout`), so its logs, metrics and
traces line up.

## Browser monitoring

To see your site from your visitors' side (page load times, Core Web
Vitals, JavaScript errors, and which API calls each page made), add the RUM
script with a browser token:

```sh
nexctl token create --kind browser --name shop --service shop-web --origin https://shop.example.com
```

```html
<script src="https://nex.example.com/rum/nex-rum.js" data-key="nexb_…" async></script>
```

The script sends a `traceparent` header on same-origin API calls, so your
backend's OTel SDK continues the page view's trace and the trace waterfall
shows the browser, the fetch and the server spans together. Use `shop-web`
(or similar) for the browser service, not a backend's name. Details:
[Browser monitoring](browser.md).

## 5. Mark deploys

Post an event after each deploy so it appears on timelines:

```sh
curl -X POST https://nex.example.com/api/v1/events \
  -H "Authorization: Bearer $NEX_INGEST_TOKEN" -H "Content-Type: application/json" \
  -d '{"kind":"deploy","service":"checkout","title":"v1.4.2 (abc1234)"}'
```

Container restarts, exits and OOM kills are recorded automatically by the agent.

## Try it with the demo

```sh
docker compose --profile demo up -d --build
# 50% of payment calls fail:
curl -X POST localhost:8082/fault -d '{"mode":"error","error_rate":0.5}'
# add 1.5s latency to the payments database call:
curl -X POST localhost:8082/fault -d '{"mode":"latency","latency_ms":1500}'
curl -X POST localhost:8082/fault -d '{"mode":"none"}'
```
