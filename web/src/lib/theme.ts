import { useSyncExternalStore } from "react";

export type Theme = "dark" | "light";

const KEY = "nex.theme";
const listeners = new Set<() => void>();

function read(): Theme {
  try {
    const v = localStorage.getItem(KEY);
    if (v === "light" || v === "dark") return v;
  } catch {
    // storage unavailable (private mode): fall through to the default
  }
  return "dark";
}

let current: Theme = read();

export function applyTheme(t: Theme) {
  current = t;
  document.documentElement.dataset.theme = t;
  try {
    localStorage.setItem(KEY, t);
  } catch {
    // ignore
  }
  listeners.forEach((l) => l());
}

/** Initialise <html data-theme> before first render. */
export function initTheme() {
  document.documentElement.dataset.theme = current;
}

export function useTheme(): [Theme, (t: Theme) => void] {
  const t = useSyncExternalStore(
    (cb) => {
      listeners.add(cb);
      return () => listeners.delete(cb);
    },
    () => current,
  );
  return [t, applyTheme];
}
