// Shareable links. Every view keeps its state in the URL; a relative range
// such as "last 1h" would show a different window to whoever opens the link
// later, so sharing pins it to absolute from/to (unix ms).

import { parseRange, resolveRange } from "./time";

/** Search params with a relative range replaced by the absolute window it covers at `now`. */
export function absoluteSearch(search: Record<string, unknown>, now: number): Record<string, unknown> {
  const [from, to] = resolveRange(parseRange(search), now);
  const out: Record<string, unknown> = {};
  for (const [k, v] of Object.entries(search)) {
    // A live tail has no fixed window: share the search over the same span.
    if (k === "range" || k === "live" || v === undefined) continue;
    out[k] = v;
  }
  out.from = Math.round(from);
  out.to = Math.round(to);
  return out;
}

/** Absolute URL for a view. `stringify` encodes search params (the router's own encoder). */
export function shareUrl(
  origin: string,
  pathname: string,
  search: Record<string, unknown>,
  now: number,
  stringify: (s: Record<string, unknown>) => string,
): string {
  const qs = stringify(absoluteSearch(search, now));
  return origin + pathname + (qs && !qs.startsWith("?") ? `?${qs}` : qs);
}
