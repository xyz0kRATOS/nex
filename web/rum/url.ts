// URL scrubbing: page paths become low-cardinality routes, and nothing after
// "?" or "#" ever leaves the browser. The server repeats the same rules.

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/** Whether a path segment looks like a variable value (id, uuid, hash, email, token). */
export function looksLikeId(s: string): boolean {
  const digits = (s.match(/\d/g) ?? []).length;
  return (
    s.includes("@") ||
    s.length > 40 ||
    /^\d+$/.test(s) ||
    (s.length >= 8 && digits > 0 && /^[0-9a-f]+$/i.test(s)) ||
    UUID.test(s) ||
    (s.length >= 16 && digits >= 4 && /[a-z]/i.test(s))
  );
}

/** "/products/123/reviews?page=2" -> "/products/:id/reviews". */
export function routeOf(path: string): string {
  const p = path.split(/[?#]/)[0] ?? "";
  const segs = p.split("/").filter(Boolean);
  return "/" + segs.map((s) => (s !== ":id" && looksLikeId(s) ? ":id" : s)).join("/");
}

/**
 * Scrubs a fetch/XHR URL: same-origin URLs become a route; others keep their
 * origin plus the route. Returns [scrubbed, sameOrigin, origin].
 */
export function scrubUrl(url: string, base: string): [string, boolean, string] {
  try {
    const u = new URL(url, base);
    const same = u.origin === new URL(base).origin;
    const r = routeOf(u.pathname);
    return [same ? r : u.origin + r, same, u.origin];
  } catch {
    return ["/", false, ""];
  }
}
