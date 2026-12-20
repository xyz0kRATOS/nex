// Thin fetch wrapper for the nex REST API. The dashboard authenticates with
// the session cookie set by /api/v1/auth/login (same origin, HttpOnly).

export class ApiError extends Error {
  status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

type Params = Record<string, string | number | boolean | undefined | null>;

export function buildUrl(path: string, params?: Params): string {
  const qs = new URLSearchParams();
  for (const [k, v] of Object.entries(params ?? {})) {
    if (v !== undefined && v !== null && v !== "") qs.set(k, String(v));
  }
  const s = qs.toString();
  return `/api/v1${path}${s ? `?${s}` : ""}`;
}

let onUnauthorized: (() => void) | null = null;

/** Called when any request gets a 401 (session expired). */
export function setUnauthorizedHandler(fn: () => void) {
  onUnauthorized = fn;
}

async function request<T>(method: string, path: string, params?: Params, body?: unknown): Promise<T> {
  const res = await fetch(buildUrl(path, params), {
    method,
    credentials: "same-origin",
    headers: body !== undefined ? { "Content-Type": "application/json" } : undefined,
    body: body !== undefined ? JSON.stringify(body) : undefined,
  });
  if (res.status === 204) return undefined as T;
  let data: unknown;
  const text = await res.text();
  try {
    data = text ? JSON.parse(text) : null;
  } catch {
    data = null;
  }
  if (!res.ok) {
    const msg = (data as { error?: string } | null)?.error ?? `${res.status} ${res.statusText}`;
    if (res.status === 401 && path !== "/auth/login" && path !== "/auth/me") onUnauthorized?.();
    throw new ApiError(res.status, msg);
  }
  return data as T;
}

export const api = {
  get: <T>(path: string, params?: Params) => request<T>("GET", path, params),
  post: <T>(path: string, body?: unknown) => request<T>("POST", path, undefined, body),
  put: <T>(path: string, body: unknown) => request<T>("PUT", path, undefined, body),
  // Writes always carry a JSON body: the server rejects cookie-authenticated
  // writes without Content-Type application/json (CSRF protection).
  del: (path: string) => request<void>("DELETE", path, undefined, {}),
};
