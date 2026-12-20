// nex browser monitoring: page loads, SPA route changes, fetch/XHR calls,
// JavaScript errors and Core Web Vitals, sent to nex-server's /v1/rum.
// See docs/browser.md. No cookies, no third-party dependencies.

import { newQueue, transport, type RumEvent } from "./batch";
import { randomHex, traceparent } from "./ids";
import { routeOf, scrubUrl } from "./url";
import { trackVitals, type Vitals } from "./vitals";

export interface Options {
  /** Browser token (nexb_…). */
  key: string;
  /** Beacon URL; defaults to /v1/rum on the server the script was loaded from. */
  endpoint?: string;
  /** Fraction of sessions to monitor, 0–1 (default 1). */
  sampleRate?: number;
  /** Cross-origin API origins (or URL patterns) that get a traceparent header. Same-origin calls always do. */
  traceOrigins?: (string | RegExp)[];
  /** Record fetch/XHR calls (default true). */
  trackFetch?: boolean;
  /** Send nothing when the browser signals Do Not Track or Global Privacy Control (default true). */
  respectDnt?: boolean;
  /** Turns a page path into the route that is reported; the default replaces ids with ":id". */
  scrubUrl?: (path: string) => string;
  /** How often queued events are sent, ms (default 10000). */
  flushInterval?: number;
  /** Turn monitoring off. */
  disabled?: boolean;
}

export interface Rum {
  /** Reports a caught error. */
  captureError(err: unknown): void;
  /** Sends queued events now. */
  flush(): void;
  /** traceparent for the current page view, for requests the script doesn't see. */
  traceparent(): string;
}

interface View {
  trace: string;
  span: string;
  route: string;
  errors: number;
  vitalsSent: boolean;
  seen: Set<string>;
}

type Win = Window & typeof globalThis;

const MAX_ERRORS = 25; // per page view
const SESSION_KEY = "nex_rum";

const clip = (s: unknown, n: number): string | undefined =>
  s === undefined || s === null || s === "" ? undefined : String(s).slice(0, n);
const ms = (v: number | undefined): number | undefined => (v && v > 0 ? Math.round(v) : undefined);

/** Reads or creates the session (random id in sessionStorage) and its sampling decision. */
export function session(w: Win, rate: number): [string, boolean] {
  try {
    const s = w.sessionStorage.getItem(SESSION_KEY);
    if (s && /^[0-9a-f]{16}:[01]$/.test(s)) return [s.slice(0, 16), s.endsWith("1")];
  } catch {
    // storage blocked: a session per page
  }
  const id = randomHex(8);
  const sampled = Math.random() < rate;
  try {
    w.sessionStorage.setItem(SESSION_KEY, id + ":" + (sampled ? 1 : 0));
  } catch {
    // ignore
  }
  return [id, sampled];
}

export function start(w: Win, o: Options): Rum | undefined {
  const nav = w.navigator,
    doc = w.document,
    perf = w.performance,
    loc = w.location;
  if (o.disabled || !o.key || !o.endpoint) return;
  if (
    o.respectDnt !== false &&
    (nav.doNotTrack === "1" || (nav as { globalPrivacyControl?: boolean }).globalPrivacyControl)
  )
    return;
  const [sid, sampled] = session(w, o.sampleRate ?? 1);
  if (!sampled) return;

  const endpoint = new URL(o.endpoint, loc.href).href;
  const origFetch = w.fetch?.bind(w);
  const q = newQueue(transport(endpoint, origFetch, nav), (events) => ({
    key: o.key,
    sent_at: Date.now(),
    session: sid,
    events,
  }));
  const route = () => String(o.scrubUrl ? o.scrubUrl(loc.pathname) : routeOf(loc.pathname)).slice(0, 200);
  const vitals = trackVitals(w.PerformanceObserver as never);
  const newView = (): View => ({
    trace: randomHex(16),
    span: randomHex(8),
    route: route(),
    errors: 0,
    vitalsSent: false,
    seen: new Set(),
  });
  let view = newView();
  let pending = 0,
    lastActivity = 0,
    pageSent = false,
    // Ends the route view still being measured, if any (see routeChanged).
    endRoute: (() => void) | undefined;

  const sendVitals = () => {
    if (view.vitalsSent) return;
    view.vitalsSent = true;
    const v: Vitals = vitals.read();
    if (!Object.keys(v).length) return;
    const e: RumEvent = { t: "vitals", ts: Date.now(), trace: view.trace, route: view.route };
    for (const [k, x] of Object.entries(v)) e[k] = k === "cls" ? Math.round(x * 1e4) / 1e4 : Math.round(x);
    q.push(e);
  };

  const sendPage = () => {
    if (pageSent) return;
    pageSent = true;
    const n = perf.getEntriesByType?.("navigation")[0] as PerformanceNavigationTiming | undefined;
    q.push({
      t: "page",
      ts: Math.round(perf.timeOrigin + (n?.startTime ?? 0)) || Date.now(),
      trace: view.trace,
      span: view.span,
      route: view.route,
      nav: n?.type ?? "navigate",
      dur: ms(n?.loadEventEnd) ?? Math.round(perf.now()),
      ttfb: ms(n?.responseStart),
      dcl: ms(n?.domContentLoadedEventEnd),
      load: ms(n?.loadEventEnd),
      errors: view.errors,
    });
  };
  if (doc.readyState === "complete") setTimeout(sendPage);
  else w.addEventListener("load", () => setTimeout(sendPage));

  // --- errors
  const capture = (
    kind: unknown,
    msg: unknown,
    stack?: unknown,
    file?: unknown,
    line?: number,
    col?: number,
  ) => {
    const sig = `${kind}${msg}${line}`;
    if (view.errors >= MAX_ERRORS || view.seen.has(sig)) return;
    view.seen.add(sig);
    view.errors++;
    q.push({
      t: "error",
      ts: Date.now(),
      trace: view.trace,
      span: view.span,
      route: view.route,
      kind: clip(kind, 100),
      msg: clip(msg, 1000),
      stack: clip(stack, 8000),
      file: clip(String(file ?? "").split(/[?#]/)[0], 300),
      line,
      col,
    });
  };
  const captureError = (err: unknown) =>
    err instanceof Error ? capture(err.name, err.message, err.stack) : capture("Error", err);
  w.addEventListener("error", (e: ErrorEvent) => {
    if (!e.message && !e.error) return; // resource load failures carry neither
    const err = e.error as Error | undefined;
    capture(err?.name ?? "Error", err?.message ?? e.message, err?.stack, e.filename, e.lineno, e.colno);
  });
  w.addEventListener("unhandledrejection", (e: PromiseRejectionEvent) => {
    const r: unknown = e.reason;
    if (r instanceof Error) capture(r.name, r.message, r.stack);
    else capture("UnhandledRejection", r);
  });

  // --- fetch and XHR
  const traceTo = (same: boolean, origin: string, url: string) =>
    same || (o.traceOrigins ?? []).some((p) => (typeof p === "string" ? p === origin : p.test(url)));
  const ours = (url: string) => {
    try {
      return new URL(url, loc.href).href.startsWith(endpoint);
    } catch {
      return false;
    }
  };
  const begin = () => {
    pending++;
    lastActivity = Date.now();
  };
  const end = (v: View, method: string, url: string, startedAt: number, status: number, span: string) => {
    pending = Math.max(0, pending - 1);
    lastActivity = Date.now();
    q.push({
      t: "fetch",
      ts: startedAt,
      trace: v.trace,
      span,
      parent: v.span,
      route: v.route,
      method,
      url,
      status,
      dur: lastActivity - startedAt,
    });
  };

  if (o.trackFetch !== false && origFetch) {
    w.fetch = function (input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
      const isReq = typeof Request !== "undefined" && input instanceof Request;
      const url = isReq ? input.url : String(input);
      if (ours(url)) return origFetch(input, init);
      const [scrubbed, same, origin] = scrubUrl(url, loc.href);
      const v = view,
        span = randomHex(8),
        t0 = Date.now();
      const method = String(init?.method ?? (isReq ? input.method : "GET")).toUpperCase();
      if (traceTo(same, origin, url)) {
        const h = new Headers(init?.headers ?? (isReq ? input.headers : undefined));
        h.set("traceparent", traceparent(v.trace, span));
        init = { ...init, headers: h };
      }
      begin();
      return origFetch(input, init).then(
        (r) => {
          end(v, method, scrubbed, t0, r.status, span);
          return r;
        },
        (err: unknown) => {
          end(v, method, scrubbed, t0, 0, span);
          throw err;
        },
      );
    };
  }

  const X = w.XMLHttpRequest?.prototype as
    (XMLHttpRequest & { _nex?: [string, string]; open: (...a: unknown[]) => void }) | undefined;
  if (o.trackFetch !== false && X) {
    const open = X.open,
      send = X.send;
    X.open = function (this: typeof X & object, ...a: unknown[]) {
      this._nex = [String(a[0]).toUpperCase(), String(a[1])];
      return open.apply(this, a);
    };
    X.send = function (this: typeof X & object, body?: Document | XMLHttpRequestBodyInit | null) {
      const m = this._nex;
      if (m && !ours(m[1])) {
        const [scrubbed, same, origin] = scrubUrl(m[1], loc.href);
        const v = view,
          span = randomHex(8),
          t0 = Date.now();
        if (traceTo(same, origin, m[1]))
          try {
            this.setRequestHeader("traceparent", traceparent(v.trace, span));
          } catch {
            // not opened
          }
        begin();
        this.addEventListener("loadend", () => end(v, m[0], scrubbed, t0, this.status, span));
      }
      return send.call(this, body);
    };
  }

  // --- SPA route changes
  const routeChanged = () => {
    if (route() === view.route) return;
    sendPage(); // in case the route changes before the load event
    sendVitals();
    vitals.reset();
    const v = (view = newView()),
      t0 = Date.now();
    // A flag, not painted !== t0: the paint can land in the same millisecond.
    let painted = t0,
      didPaint = false;
    w.requestAnimationFrame?.(() =>
      setTimeout(() => {
        painted = Date.now();
        didPaint = true;
      }),
    );
    // The soft navigation ends when the network has been quiet for 100 ms
    // after the next paint (at most 10 s).
    const finish = () => {
      if (endRoute !== finish) return; // already sent
      endRoute = undefined;
      const now = Date.now();
      q.push({
        t: "page",
        ts: t0,
        trace: v.trace,
        span: v.span,
        route: v.route,
        nav: "route_change",
        dur: Math.max(painted, Math.min(lastActivity, now)) - t0,
        errors: v.errors,
      });
    };
    endRoute?.(); // the previous route view, if it was still loading
    endRoute = finish;
    const check = () => {
      if (endRoute !== finish) return; // sent early: the page was hidden
      const now = Date.now();
      if (view === v && pending > 0 && now - t0 < 10_000) return void setTimeout(check, 50);
      if (view === v && (now - lastActivity < 100 || !didPaint) && now - t0 < 10_000)
        return void setTimeout(check, 50);
      finish();
    };
    setTimeout(check, 50);
  };
  for (const k of ["pushState", "replaceState"] as const) {
    const orig = w.history[k];
    w.history[k] = function (this: History, ...a: Parameters<History["pushState"]>) {
      const r = orig.apply(this, a);
      routeChanged();
      return r;
    };
  }
  w.addEventListener("popstate", routeChanged);

  // --- delivery
  const hide = () => {
    sendPage();
    endRoute?.(); // a route view still loading is reported as it stands, not lost
    sendVitals();
    q.flush(true);
  };
  doc.addEventListener("visibilitychange", () => doc.visibilityState === "hidden" && hide());
  w.addEventListener("pagehide", hide);
  setInterval(() => q.size && q.flush(false), o.flushInterval ?? 10_000);

  return {
    captureError,
    flush: () => q.flush(false),
    traceparent: () => traceparent(view.trace, view.span),
  };
}
