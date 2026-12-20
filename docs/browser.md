# Browser monitoring (RUM)

nex can watch your website from your visitors' browsers: page loads, Core Web
Vitals, JavaScript errors and the API calls each page makes, linked to the
backend traces those calls produced. A small script (about 3.5 KB gzipped,
no dependencies, no cookies) sends the data to nex-server; the dashboard's
**Browser** page shows it.

## Install

1. Create a **browser token** on the server, naming the service the data is
   recorded under and the origins (scheme, host, port) of your site:

   ```sh
   docker compose exec nex-server nexctl token create --kind browser --name shop \
     --service shop-web --origin https://shop.example.com --origin https://www.shop.example.com
   ```

   `--service` defaults to the token name. `--origin` may be repeated (or
   comma-separated); `https://*.example.com` matches every subdomain. Without
   `--origin` any site may use the token: fine for trying it out, not for
   production (see [Security](#security)).

2. Add the script to every page, as early as convenient (it is `async`, so it
   never blocks rendering):

   ```html
   <script src="https://nex.example.com/rum/nex-rum.js" data-key="nexb_…" async></script>
   ```

   The Browser page's **Set up** panel shows the tag with the
   content-hashed script path (`/rum/nex-rum.<hash>.js`), which is cached
   forever; `/rum/nex-rum.js` is cached for an hour so updates reach you
   after a server upgrade.

Page views appear on the Browser page within a minute. nex-server must be
reachable from your visitors' browsers over HTTPS (the script and `POST
/v1/rum` are on the dashboard port), so put it behind TLS as described in the
[README](../README.md).

### Configure from JavaScript

Leave out `data-key` and call `init` yourself, for example to decide on
consent first:

```html
<script src="https://nex.example.com/rum/nex-rum.js"></script>
<script>
  window.nexRum.init({
    key: "nexb_…",
    sampleRate: 0.5,
    traceOrigins: ["https://api.example.com", /^https:\/\/[a-z]+\.example\.com\//],
    scrubUrl: (path) => path.replace(/^\/orders\/[^/]+/, "/orders/:id"),
  });
</script>
```

`window.nexRum` also has `captureError(err)` (report a caught error),
`flush()` and `traceparent()` (the current page view's header value, for
requests the script doesn't see, such as WebSockets).

## Options

| Attribute | `init` option | Default | What it does |
|---|---|---|---|
| `data-key` | `key` | (required) | Browser token. |
| `data-endpoint` | `endpoint` | `/v1/rum` on the server the script came from | Where beacons go. |
| `data-sample-rate` | `sampleRate` | `1` | Fraction of sessions monitored (0–1). Decided once per session. |
| `data-trace-origins` | `traceOrigins` | none | Comma-separated API origins on *other* hosts that get a `traceparent` header (`init` also takes regular expressions matched against the URL). |
| `data-track-fetch="false"` | `trackFetch: false` | on | Don't record fetch/XHR calls (and don't add `traceparent`). |
| `data-respect-dnt="false"` | `respectDnt: false` | on | By default nothing is sent when the browser signals Do Not Track or Global Privacy Control. |
| `data-disable` | `disabled: true` | | Turn the script off (e.g. render the attribute until the visitor consents). |
| | `scrubUrl` | replaces ids with `:id` | Function from `location.pathname` to the reported route. |
| | `flushInterval` | `10000` | Milliseconds between sends while the page is open. |

## What is collected

| Data | Stored as | Notes |
|---|---|---|
| **Page load**: navigation start, load time, TTFB, DOMContentLoaded, load event, navigation type | A root span named after the **route** (`/products/:id`), kind INTERNAL. Page loads are the browser service's requests on the Services page (rate, latency); a page load whose JavaScript threw before it finished counts as an error. | |
| **SPA route change** (`history.pushState`/`replaceState`, back/forward) | Another root span with `browser.navigation.type=route_change`, lasting until the network has been quiet for 100 ms after the next paint (at most 10 s, or until the page is hidden: a visitor leaving mid-load still counts). | Each route view gets its own trace. |
| **fetch / XHR**: method, URL, status, duration | CLIENT spans under the page span. A status of 0 (network error, CORS failure, blocked) is an error. | The query string and fragment are never sent; ids in the path become `:id`. |
| **JavaScript errors**: `window.onerror` and unhandled promise rejections, type, message, stack, file, line, column | ERROR logs of the browser service with `exception.*` and `code.*` attributes, linked to the page view's trace. They are fingerprinted like backend errors, so they appear on the Errors page and can open incidents. | At most 25 per page view; repeats of the same error are sent once. |
| **Core Web Vitals**: LCP, INP, CLS, plus FCP and TTFB | Metrics `browser.web_vital.lcp`, `.inp`, `.fcp`, `.ttfb` (ms) and `.cls` with a `route` label; one point per page view. | Sent when the page is hidden or the route changes (that is when INP and CLS are final). A page without layout shifts reports a CLS of 0 (in browsers that measure layout shifts: Chromium-based ones). |
| **Session**: a random 64-bit id kept in `sessionStorage` (one per tab, gone when it closes) | `session.id` attribute | No cookies, no user ids. |
| **Browser, browser major version, OS, device type** | Attributes | Derived on the server from the `User-Agent` header, which is not stored. |

Every span and log carries `url.path` (the route), `browser.name`,
`browser.version`, `os.name`, `device.type` and `session.id`. The resource
has `service.name` (from the token), `telemetry.sdk.name=nex-rum` and
`telemetry.sdk.language=webjs`.

### Core Web Vitals thresholds

The dashboard rates the 75th percentile of each vital with Google's
thresholds:

| Vital | Good | Needs improvement | Poor |
|---|---|---|---|
| LCP (Largest Contentful Paint) | ≤ 2.5 s | ≤ 4 s | > 4 s |
| INP (Interaction to Next Paint) | ≤ 200 ms | ≤ 500 ms | > 500 ms |
| CLS (Cumulative Layout Shift) | ≤ 0.1 | ≤ 0.25 | > 0.25 |
| FCP (First Contentful Paint) | ≤ 1.8 s | ≤ 3 s | > 3 s |
| TTFB (Time to First Byte) | ≤ 0.8 s | ≤ 1.8 s | > 1.8 s |

The script measures them with `PerformanceObserver` in the way the web.dev
definitions describe (CLS: largest session window of shifts not caused by
input; INP: longest interaction, ignoring one outlier per 50). Browsers that
don't expose an entry type (not every browser supports LCP, INP or CLS)
simply don't report that vital. Percentiles come from raw metric points, so
the vitals table covers at most `server.retention.metrics_raw` (7 days by
default).

## Linking page views to backend traces

The script creates a trace for each page view and sends a W3C
`traceparent` header on every same-origin fetch/XHR, so your backend's OTel
SDK continues that trace: the server spans become children of the browser's
fetch span. In the dashboard:

- the Browser page's **Slowest page views** link to the trace waterfall,
  marked "with backend spans" when the backend joined;
- the service map shows an edge from the browser service to each backend it
  calls;
- JavaScript errors carry the page view's trace id, so **Logs** links them to
  the trace.

Cross-origin APIs only get the header when listed in `data-trace-origins`,
because a custom header turns the request into one that needs a CORS
preflight. Your API must then answer it with
`Access-Control-Allow-Headers: traceparent` (most CORS middleware takes a
list of allowed headers).

## Privacy

- No cookies or persistent identifiers: the session id lives in
  `sessionStorage` and dies with the tab. Do Not Track and Global Privacy
  Control are honoured by default.
- URLs are scrubbed in the browser before sending: query strings and
  fragments are dropped, and path segments that look like ids (numbers,
  UUIDs, hex strings, long tokens, anything with `@`) become `:id`. Use
  `scrubUrl` for paths that still carry personal data (for example
  `/u/jane-doe`). The server applies the same rules again.
- IP addresses are not stored. User-Agent strings are reduced to browser,
  major version, OS and device type on the server.
- **Error messages and stack traces are sent as they are.** If your code puts
  personal data in exception messages, scrub them before they're thrown or
  set `data-disable` until consent. Messages are capped at 1,000 characters
  and stacks at 8 KB.
- Whether you need consent depends on your jurisdiction; `data-disable` and
  `init()` let you start the script only after it.

## Security

Browser tokens (`nexb_…`) are **public**: anyone can read them in your page
source. nex treats them that way:

- they can only send browser data to `POST /v1/rum`. They are refused on
  OTLP, `POST /api/v1/events` and every read endpoint, and ingest or read
  tokens are refused on `/v1/rum` (an ingest token in page source would leak
  write access to all of your telemetry);
- their data is always recorded under the service fixed when the token was
  created, so a page can't pose as a backend service;
- with origins configured, beacons whose `Origin` header isn't listed are
  refused, and CORS headers are only sent to listed origins (never with
  credentials).

A determined attacker can still send fake browser data with the token (the
`Origin` header is only enforced by browsers). Limits keep that cheap for
the server: see the [threat model](security.md#browser-monitoring). Revoke
and replace a token with `nexctl token revoke` if it is abused.

## Server settings

`server.rum` in `nex.yaml` (see [configuration](config.md#browser-monitoring)):

| Setting | Default | Meaning |
|---|---|---|
| `enabled` | `true` | Serve the script and accept beacons. |
| `max_body_bytes` | `64KiB` | Largest beacon. |
| `token_requests_per_minute` | `6000` | Beacons per browser token (your whole site; a visitor sends about one every 10 s while active). |
| `ip_requests_per_minute` | `120` | Beacons per visitor address (IPv6 per /64). Behind a proxy, set `server.http.trusted_proxies`. |
| `max_routes` | `200` | Distinct routes per token; further ones are recorded as `/(other)`. |

These limits replace the per-token ingest quotas of `server.limits` (which
apply to ingest tokens only; `nexctl token create --rate` is refused for
browser tokens). The other `server.limits` protections (cardinality caps,
attribute limits) and `server.sampling` head sampling still apply to browser
data, as to any data sent straight to the server.

`GET /api/v1/status` reports `rum.beacons`, `rum.events`, `rum.dropped`
(events that failed validation) and `rum.rejected` (refused requests).

## Limitations

- The route cap is kept in memory and refills after a restart.
- Vitals are sent once per page view, when the page is first hidden or the
  route changes; interactions after a visitor returns to a hidden tab are
  not counted.
- Two vitals of the same route recorded in the same millisecond overwrite
  each other (metric points are keyed by series and time).
- Resource timings (images, scripts, CSS) and long tasks are not collected.
- Routes come from `location.pathname`: an app using a hash-based router
  (`/#/orders`) is reported as a single route.
