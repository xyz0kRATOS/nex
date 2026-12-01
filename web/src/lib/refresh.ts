import { useSyncExternalStore } from "react";

// Auto-refresh interval for dashboard queries (ms; 0 = off), per browser.
const KEY = "nex.refresh";
export const REFRESH_OPTIONS = [
  { label: "Off", ms: 0 },
  { label: "10s", ms: 10_000 },
  { label: "30s", ms: 30_000 },
  { label: "1m", ms: 60_000 },
];

const listeners = new Set<() => void>();
let current = (() => {
  try {
    const raw = localStorage.getItem(KEY);
    const v = Number(raw);
    if (raw !== null && REFRESH_OPTIONS.some((o) => o.ms === v)) return v;
  } catch {
    // ignore
  }
  return 30_000;
})();

export function setRefresh(ms: number) {
  current = ms;
  try {
    localStorage.setItem(KEY, String(ms));
  } catch {
    // ignore
  }
  listeners.forEach((l) => l());
}

export function useRefresh(): number {
  return useSyncExternalStore(
    (cb) => {
      listeners.add(cb);
      return () => listeners.delete(cb);
    },
    () => current,
  );
}

/** refetchInterval for React Query: only for relative ranges (absolute ones don't change). */
export function useRefetchInterval(isRelative: boolean): number | false {
  const ms = useRefresh();
  return isRelative && ms > 0 ? ms : false;
}
