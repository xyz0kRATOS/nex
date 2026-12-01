// Time ranges live in the URL (?range=1h or ?from=..&to=..) so views are
// shareable. Relative ranges are sent to the API as "now-1h" and resolved by
// the server, so a refresh always moves the window forward.

export interface TimeRange {
  /** Relative range like "15m", "1h", "7d"; empty when absolute. */
  range?: string;
  /** Absolute bounds as unix milliseconds. */
  from?: number;
  to?: number;
}

export const PRESETS = ["5m", "15m", "1h", "3h", "6h", "12h", "24h", "3d", "7d"] as const;

export const DEFAULT_RANGE: TimeRange = { range: "1h" };

const UNIT_MS: Record<string, number> = { s: 1e3, m: 6e4, h: 36e5, d: 864e5 };

/** Duration like "15m" -> milliseconds (0 if invalid). */
export function durationMs(d: string): number {
  const m = /^(\d+)([smhd])$/.exec(d.trim());
  if (!m || !m[1] || !m[2]) return 0;
  return Number(m[1]) * (UNIT_MS[m[2]] ?? 0);
}

/** Query-string values for the API. */
export function apiRange(r: TimeRange): { from: string; to: string } {
  if (r.from != null && r.to != null) return { from: String(r.from), to: String(r.to) };
  return { from: `now-${r.range ?? "1h"}`, to: "now" };
}

/** Concrete [from, to] in unix ms for charts. */
export function resolveRange(r: TimeRange, now = Date.now()): [number, number] {
  if (r.from != null && r.to != null) return [r.from, r.to];
  return [now - (durationMs(r.range ?? "1h") || 36e5), now];
}

/** Human label for the picker button. */
export function rangeLabel(r: TimeRange): string {
  if (r.from != null && r.to != null) {
    const f = new Date(r.from);
    const t = new Date(r.to);
    const opts: Intl.DateTimeFormatOptions = {
      month: "short",
      day: "numeric",
      hour: "2-digit",
      minute: "2-digit",
    };
    return `${f.toLocaleString(undefined, opts)} – ${t.toLocaleString(undefined, opts)}`;
  }
  return `Last ${r.range ?? "1h"}`;
}

/** Parse URL search params into a TimeRange (defaults to the last hour). */
export function parseRange(search: Record<string, unknown>): TimeRange {
  const from = Number(search.from);
  const to = Number(search.to);
  if (isFinite(from) && isFinite(to) && from > 0 && to > from) return { from, to };
  const range = typeof search.range === "string" && durationMs(search.range) > 0 ? search.range : "1h";
  return { range };
}

/** A sensible chart step for a range span (aim for ~120 points). */
export function stepFor(r: TimeRange): string {
  const [f, t] = resolveRange(r);
  const secs = Math.max(60, Math.round((t - f) / 1000 / 120));
  if (secs < 3600) return `${Math.ceil(secs / 60)}m`;
  return `${Math.ceil(secs / 3600)}h`;
}
