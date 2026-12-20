// Core Web Vitals from PerformanceObserver, following the web.dev
// definitions in simplified form:
//   LCP: start time of the last largest-contentful-paint entry
//   FCP: the first-contentful-paint paint entry
//   CLS: the largest session window of layout shifts without recent input
//        (shifts < 1s apart, window at most 5s)
//   INP: the longest interaction, ignoring one outlier per 50 interactions

export interface Vitals {
  lcp?: number;
  fcp?: number;
  cls?: number;
  inp?: number;
}

interface Entry {
  name: string;
  startTime: number;
  duration: number;
  value?: number;
  hadRecentInput?: boolean;
  interactionId?: number;
}

type ObserverCtor = (new (cb: (list: { getEntries(): Entry[] }) => void) => {
  observe(o: Record<string, unknown>): void;
}) & { supportedEntryTypes?: readonly string[] };

export interface VitalsTracker {
  /** Current values; LCP and FCP are reported only for the first view. */
  read(): Vitals;
  /** Starts a new view (SPA route change): CLS and INP restart. */
  reset(): void;
}

export function trackVitals(PO: ObserverCtor | undefined): VitalsTracker {
  let lcp: number | undefined, fcp: number | undefined;
  let cls: number | undefined,
    win = 0,
    first = 0,
    last = 0;
  let longest: number[] = []; // longest interaction durations, descending (top 10)
  let seen = new Map<number, number>();
  let interactions = 0;
  let hard = true;

  /** Observes an entry type; false when the browser doesn't support it. */
  const observe = (type: string, cb: (e: Entry) => void, opts?: Record<string, unknown>): boolean => {
    if (!PO) return false;
    // Browsers ignore unsupported types (with a console warning) rather than throw.
    if (PO.supportedEntryTypes && !PO.supportedEntryTypes.includes(type)) return false;
    try {
      new PO((l) => l.getEntries().forEach(cb)).observe({ type, buffered: true, ...opts });
      return true;
    } catch {
      return false; // entry type not supported by this browser
    }
  };

  observe("largest-contentful-paint", (e) => (lcp = e.startTime));
  observe("paint", (e) => {
    if (e.name === "first-contentful-paint") fcp = e.startTime;
  });
  const layoutShifts = observe("layout-shift", (e) => {
    if (e.hadRecentInput) return;
    cls ??= 0;
    if (win && e.startTime - last < 1000 && e.startTime - first < 5000) win += e.value ?? 0;
    else {
      win = e.value ?? 0;
      first = e.startTime;
    }
    last = e.startTime;
    cls = Math.max(cls, win);
  });
  // A page that never shifts has a CLS of 0 (the best score): report it, or
  // the CLS percentiles would only count pages that did shift.
  if (layoutShifts) cls ??= 0;
  const interaction = (e: Entry) => {
    const id = e.interactionId;
    if (!id) return;
    const prev = seen.get(id);
    if (prev === undefined) interactions++;
    if (prev !== undefined && prev >= e.duration) return;
    seen.set(id, e.duration);
    if (seen.size > 100) seen = new Map([...seen].slice(-50));
    const i = prev === undefined ? -1 : longest.indexOf(prev);
    if (i >= 0) longest.splice(i, 1);
    longest.push(e.duration);
    longest.sort((a, b) => b - a);
    longest = longest.slice(0, 10);
  };
  observe("event", interaction, { durationThreshold: 40 });
  observe("first-input", interaction);

  return {
    read() {
      const v: Vitals = {};
      if (hard) {
        if (lcp !== undefined) v.lcp = lcp;
        if (fcp !== undefined) v.fcp = fcp;
      }
      if (cls !== undefined) v.cls = cls;
      if (longest.length) v.inp = longest[Math.min(Math.floor(interactions / 50), longest.length - 1)];
      return v;
    },
    reset() {
      hard = false;
      cls = cls === undefined ? undefined : 0;
      win = 0;
      longest = [];
      seen = new Map();
      interactions = 0;
    },
  };
}
