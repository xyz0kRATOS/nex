// Formatting helpers shared by pages and charts.

export function fmtMs(ms: number | null | undefined): string {
  if (ms == null || !isFinite(ms)) return "–";
  if (ms === 0) return "0";
  if (ms < 1) return `${(ms * 1000).toFixed(0)}µs`;
  if (ms < 10) return `${ms.toFixed(1)}ms`;
  if (ms < 1000) return `${ms.toFixed(0)}ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(ms < 10_000 ? 2 : 1)}s`;
  return `${(ms / 60_000).toFixed(1)}m`;
}

export function fmtPct(ratio: number | null | undefined, digits = 1): string {
  if (ratio == null || !isFinite(ratio)) return "–";
  const p = ratio * 100;
  if (p > 0 && p < 0.1) return "<0.1%";
  return `${p.toFixed(digits)}%`;
}

/** Percentage with as many decimals as the magnitude needs (chart axes). */
export function fmtPctAuto(ratio: number | null | undefined): string {
  if (ratio == null || !isFinite(ratio)) return "–";
  const p = Math.abs(ratio * 100);
  const digits = p === 0 || p >= 10 ? 0 : p >= 1 ? 1 : p >= 0.1 ? 2 : 3;
  return `${(ratio * 100).toFixed(digits)}%`;
}

export function fmtRate(perSec: number | null | undefined): string {
  if (perSec == null || !isFinite(perSec)) return "–";
  if (perSec === 0) return "0/s";
  if (perSec < 0.1) return `${(perSec * 60).toFixed(1)}/min`;
  if (perSec < 10) return `${perSec.toFixed(2)}/s`;
  return `${fmtNum(perSec)}/s`;
}

export function fmtNum(n: number | null | undefined): string {
  if (n == null || !isFinite(n)) return "–";
  const abs = Math.abs(n);
  if (abs >= 1e9) return `${(n / 1e9).toFixed(1)}B`;
  if (abs >= 1e6) return `${(n / 1e6).toFixed(1)}M`;
  if (abs >= 1e4) return `${(n / 1e3).toFixed(1)}k`;
  if (abs >= 100 || Number.isInteger(n)) return n.toFixed(0);
  return n.toPrecision(3);
}

export function fmtBytes(b: number | null | undefined): string {
  if (b == null || !isFinite(b)) return "–";
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  let i = 0;
  let v = Math.abs(b);
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${b < 0 ? "-" : ""}${v.toFixed(v >= 100 || i === 0 ? 0 : 1)} ${units[i]}`;
}

/** Format a value according to an OTel unit string. */
export function fmtUnit(v: number | null | undefined, unit: string | undefined): string {
  if (v == null || !isFinite(v)) return "–";
  switch (unit) {
    case "1":
      return fmtPct(v);
    case "By":
      return fmtBytes(v);
    case "ms":
      return fmtMs(v);
    case "s":
      return v < 120 ? `${v.toFixed(v < 10 ? 2 : 0)}s` : fmtDuration(v * 1000);
    default:
      return fmtNum(v);
  }
}

export function fmtDuration(ms: number): string {
  const s = Math.floor(ms / 1000);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 48) return `${h}h ${m % 60}m`;
  return `${Math.floor(h / 24)}d ${h % 24}h`;
}

export function fmtAgo(iso: string | Date, now = Date.now()): string {
  const t = typeof iso === "string" ? Date.parse(iso) : iso.getTime();
  if (!isFinite(t)) return "–";
  const d = now - t;
  if (d < 5_000) return "just now";
  return `${fmtDuration(d)} ago`;
}

/** 2026-12-01 10:04:05.123 in local time. */
export function fmtTime(iso: string, withDate = true): string {
  const d = new Date(iso);
  const pad = (n: number, w = 2) => String(n).padStart(w, "0");
  const time = `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}.${pad(d.getMilliseconds(), 3)}`;
  if (!withDate) return time;
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${time}`;
}

/** Health colour class for an error ratio. */
export function errClass(ratio: number): string {
  if (ratio >= 0.05) return "err";
  if (ratio >= 0.01) return "warn";
  return "";
}
