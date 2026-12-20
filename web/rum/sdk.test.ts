import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { MAX_BODY, MAX_EVENTS, newQueue, transport, type RumEvent } from "./batch";
import { randomHex, traceparent } from "./ids";
import { optionsFrom } from "./options";
import { session, start, type Options } from "./rum";
import { looksLikeId, routeOf, scrubUrl } from "./url";
import { trackVitals } from "./vitals";

describe("ids", () => {
  it("makes lowercase hex ids of the right length", () => {
    const t = randomHex(16);
    expect(t).toMatch(/^[0-9a-f]{32}$/);
    expect(randomHex(8)).toMatch(/^[0-9a-f]{16}$/);
    expect(randomHex(16)).not.toBe(t);
  });
  it("never returns an all-zero id", () => {
    expect(randomHex(8, (a) => a)).toBe("0000000000000001");
  });
  it("formats traceparent", () => {
    expect(traceparent("4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7")).toBe(
      "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
    );
  });
});

describe("url scrubbing", () => {
  it.each([
    ["", "/"],
    ["/", "/"],
    ["/products/12345", "/products/:id"],
    ["/products/12345/reviews?page=2#top", "/products/:id/reviews"],
    ["/u/550e8400-e29b-41d4-a716-446655440000", "/u/:id"],
    ["/c/deadbeef0123", "/c/:id"],
    ["/users/jane@example.com/settings", "/users/:id/settings"],
    ["/blog/how-to-ship-faster", "/blog/how-to-ship-faster"],
    ["/v2/api", "/v2/api"],
    ["/s/abc123def456ghi789", "/s/:id"],
    ["//x//y", "/x/y"],
  ])("routeOf(%j) = %j", (path, want) => {
    expect(routeOf(path)).toBe(want);
  });
  it("keeps words", () => {
    expect(looksLikeId("checkout")).toBe(false);
    expect(looksLikeId("a".repeat(41))).toBe(true);
  });
  it("scrubs fetch URLs", () => {
    const base = "https://shop.test/cart?x=1";
    expect(scrubUrl("/api/items/42?token=secret", base)).toEqual([
      "/api/items/:id",
      true,
      "https://shop.test",
    ]);
    expect(scrubUrl("https://api.test/v1/u/1234?q=1", base)).toEqual([
      "https://api.test/v1/u/:id",
      false,
      "https://api.test",
    ]);
    expect(scrubUrl("http://[bad", base)).toEqual(["/", false, ""]);
  });
});

describe("queue", () => {
  const env = (events: RumEvent[]) => ({ key: "k", events });

  it("sends when full and on flush, in beacons of at most MAX_EVENTS", () => {
    const sent: string[] = [];
    const q = newQueue((b) => sent.push(b), env, 3);
    q.push({ t: "error" });
    q.push({ t: "error" });
    expect(sent).toHaveLength(0);
    q.push({ t: "error" });
    expect(sent).toHaveLength(1);
    expect(q.size).toBe(0);
    for (let i = 0; i < 2; i++) q.push({ t: "page" });
    q.flush(true);
    expect(sent).toHaveLength(2);

    const big = newQueue((b) => sent.push(b), env, 1000);
    for (let i = 0; i < MAX_EVENTS + 5; i++) big.push({ t: "error" });
    sent.length = 0;
    big.flush(false);
    expect(sent.map((b) => JSON.parse(b).events.length)).toEqual([MAX_EVENTS, 5]);
  });

  it("splits beacons over MAX_BODY and drops single oversized events", () => {
    const sent: string[] = [];
    const q = newQueue((b) => sent.push(b), env, 1000);
    const msg = "é".repeat(12_000); // 24 KB in UTF-8
    for (let i = 0; i < 4; i++) q.push({ t: "error", msg });
    q.push({ t: "error", msg: "x".repeat(MAX_BODY) });
    q.flush(false);
    expect(sent.length).toBeGreaterThanOrEqual(2);
    for (const b of sent) expect(new TextEncoder().encode(b).length).toBeLessThanOrEqual(MAX_BODY);
    expect(sent.reduce((n, b) => n + JSON.parse(b).events.length, 0)).toBe(4);
  });

  it("uses sendBeacon while unloading and fetch otherwise", () => {
    const fetchFn = vi.fn(() => Promise.resolve(new Response(null)));
    const beacon = vi.fn(() => true);
    const send = transport(
      "https://nex.test/v1/rum",
      fetchFn as unknown as typeof fetch,
      {
        sendBeacon: beacon,
      } as unknown as Navigator,
    );
    send("{}", true);
    expect(beacon).toHaveBeenCalledOnce();
    expect(fetchFn).not.toHaveBeenCalled();
    send("{}", false);
    expect(fetchFn).toHaveBeenCalledWith(
      "https://nex.test/v1/rum",
      expect.objectContaining({ method: "POST", keepalive: true, credentials: "omit" }),
    );
    beacon.mockReturnValue(false); // queue full: fall back to fetch
    send("{}", true);
    expect(fetchFn).toHaveBeenCalledTimes(2);
  });
});

type Cb = (list: { getEntries(): Record<string, unknown>[] }) => void;

/** A PerformanceObserver stand-in: tests emit entries by type. */
function fakeObserver(unsupported: string[] = [], supportedEntryTypes?: string[]) {
  const subs = new Map<string, Cb>();
  class PO {
    static supportedEntryTypes = supportedEntryTypes;
    constructor(private cb: Cb) {}
    observe(o: { type: string }) {
      if (unsupported.includes(o.type)) throw new TypeError("unsupported");
      subs.set(o.type, this.cb);
    }
  }
  const emit = (type: string, ...entries: Record<string, unknown>[]) =>
    subs.get(type)?.({ getEntries: () => entries });
  return { PO, emit, subs };
}

describe("vitals", () => {
  it("tracks LCP, FCP, CLS and INP", () => {
    const { PO, emit } = fakeObserver();
    const v = trackVitals(PO as never);
    expect(v.read()).toEqual({ cls: 0 }); // no layout shift yet: the best score, not unknown

    emit("largest-contentful-paint", { startTime: 900 });
    emit("largest-contentful-paint", { startTime: 1800 });
    emit(
      "paint",
      { name: "first-paint", startTime: 300 },
      { name: "first-contentful-paint", startTime: 400 },
    );
    // Session window 1: 0.1 + 0.05; window 2 (after a 1 s gap): 0.2; input-driven shifts ignored.
    emit("layout-shift", { startTime: 1000, value: 0.1 }, { startTime: 1500, value: 0.05 });
    emit(
      "layout-shift",
      { startTime: 3000, value: 0.2 },
      { startTime: 3100, value: 5, hadRecentInput: true },
    );
    emit("event", { interactionId: 1, duration: 80 }, { interactionId: 1, duration: 120 });
    emit("event", { interactionId: 2, duration: 300 }, { interactionId: 0, duration: 999 });
    emit("first-input", { interactionId: 3, duration: 50 });

    expect(v.read()).toEqual({ lcp: 1800, fcp: 400, cls: 0.2, inp: 300 });
  });

  it("ignores one outlier per 50 interactions", () => {
    const { PO, emit } = fakeObserver();
    const v = trackVitals(PO as never);
    for (let i = 1; i <= 60; i++) emit("event", { interactionId: i, duration: i === 7 ? 2000 : 100 + i });
    expect(v.read().inp).toBe(160); // the 2000 ms outlier is skipped
  });

  it("caps CLS session windows at 5 s", () => {
    const { PO, emit } = fakeObserver();
    const v = trackVitals(PO as never);
    for (let t = 0; t <= 6000; t += 500) emit("layout-shift", { startTime: t, value: 0.01 });
    expect(v.read().cls).toBeCloseTo(0.1); // ten shifts in the first window, the rest in a new one
  });

  it("reports LCP once and restarts CLS/INP on reset", () => {
    const { PO, emit } = fakeObserver();
    const v = trackVitals(PO as never);
    emit("largest-contentful-paint", { startTime: 1000 });
    emit("layout-shift", { startTime: 10, value: 0.3 });
    emit("event", { interactionId: 1, duration: 200 });
    v.reset();
    expect(v.read()).toEqual({ cls: 0 });
    emit("event", { interactionId: 5, duration: 64 });
    expect(v.read()).toEqual({ cls: 0, inp: 64 });
  });

  it("survives missing or partial PerformanceObserver support", () => {
    expect(trackVitals(undefined).read()).toEqual({});
    const { PO, emit, subs } = fakeObserver(["event", "layout-shift"]);
    const v = trackVitals(PO as never);
    expect(subs.has("event")).toBe(false);
    emit("largest-contentful-paint", { startTime: 5 });
    expect(v.read()).toEqual({ lcp: 5 });
  });

  it("reports no CLS where layout shifts are not supported", () => {
    // Browsers without layout-shift (Firefox, Safari) don't throw on observe;
    // they leave it out of supportedEntryTypes.
    const { PO, subs } = fakeObserver([], ["largest-contentful-paint", "paint", "event"]);
    const v = trackVitals(PO as never);
    expect(subs.has("layout-shift")).toBe(false);
    expect(v.read()).toEqual({});
  });
});

describe("script tag options", () => {
  it("reads data attributes", () => {
    const s = {
      dataset: {
        key: "nexb_abc",
        sampleRate: "0.25",
        traceOrigins: "https://api.shop.test, https://cdn.test",
        trackFetch: "false",
        disable: "",
      },
    } as unknown as HTMLScriptElement;
    expect(optionsFrom(s)).toEqual({
      key: "nexb_abc",
      endpoint: undefined,
      sampleRate: 0.25,
      traceOrigins: ["https://api.shop.test", "https://cdn.test"],
      trackFetch: false,
      respectDnt: true,
      disabled: true,
    });
    expect(optionsFrom(null)).toBeUndefined();
    expect(optionsFrom({ dataset: {} } as unknown as HTMLScriptElement)).toBeUndefined();
  });
});

// ------------------------------------------------------------ the script ---

interface Beacon {
  key: string;
  session: string;
  sent_at: number;
  events: Record<string, unknown>[];
}

function fakeWindow(path = "/products/42?ref=x") {
  const on: Record<string, ((e?: unknown) => void)[]> = {};
  const docOn: Record<string, (() => void)[]> = {};
  const store = new Map<string, string>();
  const beacons: Beacon[] = [];
  const calls: [RequestInfo | URL, RequestInit | undefined][] = [];
  const loc = new URL("https://shop.test" + path);
  const doc = {
    readyState: "complete",
    visibilityState: "visible",
    addEventListener: (t: string, f: () => void) => (docOn[t] ??= []).push(f),
  };
  const navigator: Record<string, unknown> = {
    sendBeacon: (_url: string, b: Blob) => {
      void b.text().then((t) => beacons.push(JSON.parse(t) as Beacon));
      return true;
    },
  };
  const w = {
    navigator,
    document: doc,
    location: loc,
    performance: {
      timeOrigin: Date.now() - 2000,
      now: () => 2000,
      getEntriesByType: () => [
        {
          type: "navigate",
          startTime: 0,
          responseStart: 120,
          domContentLoadedEventEnd: 700,
          loadEventEnd: 1500,
        },
      ],
    },
    sessionStorage: {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => store.set(k, v),
    },
    fetch: (input: RequestInfo | URL, init?: RequestInit) => {
      calls.push([input, init]);
      const url = String(input instanceof Request ? input.url : input);
      if (url.includes("/v1/rum") && init?.body) beacons.push(JSON.parse(String(init.body)) as Beacon);
      if (url.includes("/fail")) return Promise.reject(new TypeError("Failed to fetch"));
      return Promise.resolve(new Response(null, { status: url.includes("missing") ? 404 : 200 }));
    },
    history: {
      pushState(_s: unknown, _t: string, url: string) {
        const u = new URL(url, loc.href);
        loc.pathname = u.pathname;
      },
      replaceState() {},
    },
    addEventListener: (t: string, f: (e?: unknown) => void) => (on[t] ??= []).push(f),
    requestAnimationFrame: (cb: () => void) => setTimeout(cb, 16),
  };
  const fire = (t: string, e?: unknown) => on[t]?.forEach((f) => f(e));
  const hide = () => {
    doc.visibilityState = "hidden";
    docOn["visibilitychange"]?.forEach((f) => f());
  };
  return { w: w as unknown as Window & typeof globalThis, beacons, calls, store, fire, hide, navigator };
}

const opts: Options = { key: "nexb_test", endpoint: "https://nex.test/v1/rum" };
const events = (bs: Beacon[]) => bs.flatMap((b) => b.events);

describe("start", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it("respects Do Not Track, Global Privacy Control, disabled and sampling", () => {
    const a = fakeWindow();
    a.navigator.doNotTrack = "1";
    expect(start(a.w, opts)).toBeUndefined();
    expect(start(a.w, { ...opts, respectDnt: false })).toBeDefined();

    const b = fakeWindow();
    b.navigator.globalPrivacyControl = true;
    expect(start(b.w, opts)).toBeUndefined();
    expect(start(fakeWindow().w, { ...opts, disabled: true })).toBeUndefined();
    expect(start(fakeWindow().w, { ...opts, key: "" })).toBeUndefined();

    const c = fakeWindow();
    expect(start(c.w, { ...opts, sampleRate: 0 })).toBeUndefined();
    expect(c.store.get("nex_rum")).toMatch(/^[0-9a-f]{16}:0$/);
    // The sampling decision sticks for the session.
    expect(start(c.w, { ...opts, sampleRate: 1 })).toBeUndefined();
  });

  it("keeps one session id per tab", () => {
    const a = fakeWindow();
    const [id, sampled] = session(a.w, 1);
    expect(sampled).toBe(true);
    expect(session(a.w, 0)).toEqual([id, true]);
  });

  it("reports the page load, fetches with traceparent, errors and vitals", async () => {
    const a = fakeWindow();
    const rum = start(a.w, { ...opts, traceOrigins: ["https://api.shop.test"] })!;
    vi.advanceTimersByTime(1);

    await a.w.fetch("/api/items/42?token=secret", { method: "post" });
    await a.w.fetch("https://api.shop.test/v1/cart");
    await a.w.fetch(new Request("https://other.test/x/missing"));
    await expect(a.w.fetch("https://shop.test/fail")).rejects.toThrow();

    const hdr = (i: number) => new Headers(a.calls[i]?.[1]?.headers).get("traceparent");
    const tp = rum.traceparent();
    const trace = tp.split("-")[1];
    expect(hdr(0)).toMatch(new RegExp(`^00-${trace}-[0-9a-f]{16}-01$`));
    expect(hdr(1)).toMatch(/^00-/);
    expect(hdr(2)).toBeNull(); // cross-origin and not allowlisted: no header (it would need a CORS preflight)

    a.fire("error", {
      message: "Uncaught TypeError: x is undefined",
      error: new TypeError("x is undefined"),
      filename: "https://shop.test/app.js?v=3",
      lineno: 3,
      colno: 9,
    });
    a.fire("error", {
      message: "Uncaught TypeError: x is undefined",
      error: new TypeError("x is undefined"),
      filename: "https://shop.test/app.js?v=3",
      lineno: 3,
      colno: 9,
    });
    a.fire("error", {}); // a failed <img>: ignored
    a.fire("unhandledrejection", { reason: "nope" });
    rum.captureError(new RangeError("bad range"));

    a.hide();
    await vi.runOnlyPendingTimersAsync();
    const ev = events(a.beacons);
    expect(a.beacons[0]?.key).toBe("nexb_test");
    expect(a.beacons[0]?.session).toMatch(/^[0-9a-f]{16}$/);

    const page = ev.find((e) => e.t === "page")!;
    expect(page).toMatchObject({
      route: "/products/:id",
      nav: "navigate",
      dur: 1500,
      ttfb: 120,
      dcl: 700,
      trace,
    });

    const fetches = ev.filter((e) => e.t === "fetch");
    expect(fetches.map((f) => [f.method, f.url, f.status])).toEqual([
      ["POST", "/api/items/:id", 200],
      ["GET", "https://api.shop.test/v1/cart", 200],
      ["GET", "https://other.test/x/missing", 404],
      ["GET", "/fail", 0],
    ]);
    expect(fetches.every((f) => f.parent === page.span && f.trace === trace)).toBe(true);
    expect(JSON.stringify(ev)).not.toContain("secret");

    const errors = ev.filter((e) => e.t === "error");
    expect(errors.map((e) => [e.kind, e.msg])).toEqual([
      ["TypeError", "x is undefined"],
      ["UnhandledRejection", "nope"],
      ["RangeError", "bad range"],
    ]);
    expect(errors[0]).toMatchObject({ file: "https://shop.test/app.js", line: 3, col: 9, span: page.span });
    // The beacon itself is not recorded as a fetch.
    expect(fetches.some((f) => String(f.url).includes("/v1/rum"))).toBe(false);
  });

  it("caps errors per page view", async () => {
    const a = fakeWindow();
    const rum = start(a.w, opts)!;
    for (let i = 0; i < 40; i++) rum.captureError(new Error("boom " + i));
    rum.flush();
    await vi.runOnlyPendingTimersAsync();
    expect(events(a.beacons).filter((e) => e.t === "error")).toHaveLength(25);
  });

  it("starts a new page view on SPA route changes", async () => {
    const a = fakeWindow("/");
    const rum = start(a.w, opts)!;
    const first = rum.traceparent();
    a.w.history.pushState({}, "", "/orders/123?tab=2");
    expect(rum.traceparent()).not.toBe(first);
    a.w.history.pushState({}, "", "/orders/456"); // same route: same view
    const second = rum.traceparent();
    expect(second).not.toBe(first);
    await vi.advanceTimersByTimeAsync(500);
    rum.flush();
    await vi.runOnlyPendingTimersAsync();
    const pages = events(a.beacons).filter((e) => e.t === "page");
    expect(pages.map((p) => [p.route, p.nav])).toEqual([
      ["/", "navigate"],
      ["/orders/:id", "route_change"],
    ]);
    expect(pages[1]?.trace).toBe(second.split("-")[1]);
  });

  it("ends a route view whose paint lands in the same millisecond", async () => {
    const a = fakeWindow("/");
    // Nothing to repaint: the frame callback runs at once, so the paint is
    // recorded at the route change's own timestamp.
    (a.w as unknown as { requestAnimationFrame: (cb: () => void) => void }).requestAnimationFrame = (cb) =>
      cb();
    const rum = start(a.w, opts)!;
    a.w.history.pushState({}, "", "/orders/123");
    await vi.advanceTimersByTimeAsync(500); // well under the 10 s cap
    rum.flush();
    await vi.runOnlyPendingTimersAsync();
    const routes = events(a.beacons).filter((e) => e.t === "page" && e.nav === "route_change");
    expect(routes).toHaveLength(1);
  });

  it("reports a route view still loading when the page is hidden", async () => {
    const a = fakeWindow("/");
    const rum = start(a.w, opts)!;
    a.w.history.pushState({}, "", "/orders/123");
    const view = rum.traceparent().split("-")[1];
    void a.w.fetch("/api/slow"); // keeps the route view open (pending request)
    a.hide(); // the visitor leaves before the view settles
    await vi.advanceTimersByTimeAsync(0); // the unload beacon is all a leaving page sends
    const routeViews = () => events(a.beacons).filter((e) => e.t === "page" && e.nav === "route_change");
    expect(routeViews()).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(11_000); // the view's own check must not send it again
    rum.flush();
    await vi.runOnlyPendingTimersAsync();
    const routes = routeViews();
    expect(routes).toHaveLength(1);
    expect(routes[0]?.trace).toBe(view);
    expect(routes[0]?.route).toBe("/orders/:id");
  });

  it("uses a custom scrubber and can skip fetch tracking", async () => {
    const a = fakeWindow("/secret/path");
    const rum = start(a.w, { ...opts, scrubUrl: () => "/custom", trackFetch: false })!;
    const f = a.w.fetch;
    await f("/api/x");
    vi.advanceTimersByTime(1);
    rum.flush();
    await vi.runOnlyPendingTimersAsync();
    const ev = events(a.beacons);
    expect(ev.find((e) => e.t === "page")?.route).toBe("/custom");
    expect(ev.some((e) => e.t === "fetch")).toBe(false);
  });

  it("records XHR calls and adds traceparent to same-origin ones", async () => {
    const a = fakeWindow();
    const headers: Record<string, string> = {};
    class XHR {
      status = 0;
      private done?: () => void;
      open(_m: string, _u: string) {}
      setRequestHeader(k: string, v: string) {
        headers[k] = v;
      }
      addEventListener(_t: string, f: () => void) {
        this.done = f;
      }
      send() {
        this.status = 201;
        this.done?.();
      }
    }
    (a.w as unknown as { XMLHttpRequest: typeof XHR }).XMLHttpRequest = XHR;
    const rum = start(a.w, opts)!;
    const x = new XHR();
    x.open("put", "/api/users/99?x=1");
    x.send();
    const beaconXhr = new XHR();
    beaconXhr.open("POST", "https://nex.test/v1/rum");
    beaconXhr.send();
    rum.flush();
    await vi.runOnlyPendingTimersAsync();
    const fetches = events(a.beacons).filter((e) => e.t === "fetch");
    expect(fetches.map((f) => [f.method, f.url, f.status])).toEqual([["PUT", "/api/users/:id", 201]]);
    expect(headers.traceparent).toMatch(/^00-[0-9a-f]{32}-[0-9a-f]{16}-01$/);
  });
});
