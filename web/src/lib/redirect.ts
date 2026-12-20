const BASE = "http://app.invalid";

/**
 * Where to go after signing in. Only same-app paths are allowed, and never
 * the login page itself, which would nest redirects.
 *
 * The target is resolved the way a browser would and must stay on this
 * origin. A prefix check alone is not enough: URL parsers treat "\" like "/"
 * and drop tabs and newlines, so "/\evil.example" or "/\t/evil.example" are
 * protocol-relative URLs to another host.
 */
export function safeRedirect(target: unknown): string {
  const fallback = "/services";
  if (typeof target !== "string" || !target.startsWith("/") || target.startsWith("//")) return fallback;
  let u: URL;
  try {
    u = new URL(target, BASE);
  } catch {
    return fallback;
  }
  if (u.origin !== BASE) return fallback;
  if (u.pathname === "/login" || u.pathname.startsWith("/login/")) return fallback;
  return u.pathname + u.search + u.hash;
}

/**
 * The link that starts single sign-on, carrying where to land afterwards.
 * The server validates `next` again; this keeps the link itself clean.
 */
export function ssoLoginHref(loginUrl: string, target: unknown): string {
  return `${loginUrl}?next=${encodeURIComponent(safeRedirect(target))}`;
}
