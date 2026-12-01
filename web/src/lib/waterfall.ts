// Pure helpers for the trace waterfall (no DOM), unit-tested.
import type { Span } from "../api/types";

export interface Row {
  span: Span;
  depth: number;
  /** ms from trace start */
  offset: number;
  hasChildren: boolean;
  /** number of descendants (shown when collapsed) */
  descendants: number;
}

/** Depth-first span order under their parents; orphans become roots. */
export function buildRows(spans: Span[], collapsed: Set<string> = new Set()): Row[] {
  if (!spans.length) return [];
  const ids = new Set(spans.map((s) => s.span_id));
  const kids = new Map<string, Span[]>();
  for (const s of spans) {
    const p =
      s.parent_span_id && ids.has(s.parent_span_id) && s.parent_span_id !== s.span_id ? s.parent_span_id : "";
    const list = kids.get(p);
    if (list) list.push(s);
    else kids.set(p, [s]);
  }
  for (const list of kids.values()) list.sort((a, b) => Date.parse(a.start) - Date.parse(b.start));
  const t0 = Math.min(...spans.map((s) => Date.parse(s.start)));

  const count = (id: string, seen = new Set<string>()): number => {
    if (seen.has(id)) return 0;
    seen.add(id);
    return (kids.get(id) ?? []).reduce((n, c) => n + 1 + count(c.span_id, seen), 0);
  };
  const out: Row[] = [];
  const visited = new Set<string>();
  const walk = (parent: string, depth: number) => {
    for (const s of kids.get(parent) ?? []) {
      if (visited.has(s.span_id)) continue;
      visited.add(s.span_id);
      const children = kids.get(s.span_id) ?? [];
      out.push({
        span: s,
        depth,
        offset: Date.parse(s.start) - t0,
        hasChildren: children.length > 0,
        descendants: count(s.span_id),
      });
      if (!collapsed.has(s.span_id)) walk(s.span_id, depth + 1);
    }
  };
  walk("", 0);
  return out;
}

/** Evenly spaced "nice" ruler ticks (ms) for a trace duration. */
export function rulerTicks(totalMs: number, target = 5): number[] {
  if (totalMs <= 0) return [0];
  const raw = totalMs / target;
  const mag = Math.pow(10, Math.floor(Math.log10(raw)));
  const step = [1, 2, 2.5, 5, 10].map((m) => m * mag).find((s) => s >= raw) ?? raw;
  const ticks: number[] = [];
  for (let t = 0; t <= totalMs + 1e-9; t += step) ticks.push(Number(t.toFixed(6)));
  return ticks;
}

/** The exception recorded on a span (OTel "exception" event), if any. */
export function exceptionOf(span: Span): { type?: string; message?: string; stacktrace?: string } | null {
  const ev = span.events?.find((e) => e.name === "exception");
  if (!ev) return null;
  return {
    type: ev.attrs?.["exception.type"],
    message: ev.attrs?.["exception.message"],
    stacktrace: ev.attrs?.["exception.stacktrace"],
  };
}
