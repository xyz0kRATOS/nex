// Event batching and delivery. Beacons are JSON sent as text/plain, a
// "simple" CORS request that needs no preflight and works with sendBeacon.

export type RumEvent = Record<string, string | number | undefined>;

/** Sends one beacon body; `unloading` prefers navigator.sendBeacon. */
export type Send = (body: string, unloading: boolean) => void;

/** Largest beacon body (the server accepts 64 KiB by default; sendBeacon allows 64 KB in flight). */
export const MAX_BODY = 60_000;
/** Most events per beacon (the server's limit). */
export const MAX_EVENTS = 100;

export function transport(url: string, fetchFn: typeof fetch | undefined, nav?: Navigator): Send {
  return (body, unloading) => {
    try {
      if (unloading && nav?.sendBeacon?.(url, new Blob([body], { type: "text/plain" }))) return;
    } catch {
      // fall through to fetch
    }
    fetchFn?.(url, {
      method: "POST",
      body,
      keepalive: true,
      credentials: "omit",
      headers: { "Content-Type": "text/plain" },
    }).catch(() => undefined);
  };
}

export interface Queue {
  readonly size: number;
  push(e: RumEvent): void;
  /** Sends everything queued, split into beacons under MAX_BODY and MAX_EVENTS. */
  flush(unloading: boolean): void;
}

export function newQueue(send: Send, envelope: (events: RumEvent[]) => object, flushAt = 30): Queue {
  let events: RumEvent[] = [];
  const sendPart = (part: RumEvent[], unloading: boolean): void => {
    const body = JSON.stringify(envelope(part));
    if (new TextEncoder().encode(body).length <= MAX_BODY) send(body, unloading);
    else if (part.length > 1) {
      const mid = part.length >> 1;
      sendPart(part.slice(0, mid), unloading);
      sendPart(part.slice(mid), unloading);
    }
    // A single event over the limit is dropped (the server would refuse it).
  };
  const q: Queue = {
    get size() {
      return events.length;
    },
    push(e) {
      events.push(e);
      if (events.length >= flushAt) q.flush(false);
    },
    flush(unloading) {
      const all = events;
      events = [];
      for (let i = 0; i < all.length; i += MAX_EVENTS) sendPart(all.slice(i, i + MAX_EVENTS), unloading);
    },
  };
  return q;
}
