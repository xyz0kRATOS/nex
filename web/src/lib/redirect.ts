/**
 * Where to go after signing in. Only same-app paths are allowed (no
 * "//host" or absolute URLs), and never the login page itself, which would
 * nest redirects.
 */
export function safeRedirect(target: unknown): string {
  if (typeof target !== "string" || !target.startsWith("/") || target.startsWith("//")) return "/services";
  if (target === "/login" || target.startsWith("/login?") || target.startsWith("/login/")) return "/services";
  return target;
}
