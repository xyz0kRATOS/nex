// Browser monitoring (docs/browser.md): API types, Core Web Vitals
// thresholds and the install snippet.

import type { ErrorGroup, REDPoint } from "../api/types";

export type VitalName = "lcp" | "inp" | "cls" | "fcp" | "ttfb";

export interface VitalStat {
  p75: number;
  count: number;
}

export interface RouteVitals {
  route: string; // "" = all pages
  vitals: Partial<Record<VitalName, VitalStat>>;
}

export interface PageStat {
  route: string;
  loads: number;
  errors: number;
  error_rate: number;
  p50_ms: number;
  p75_ms: number;
  p95_ms: number;
}

export interface Breakdown {
  name: string;
  count: number;
}

export interface PageView {
  trace_id: string;
  route: string;
  start: string;
  duration_ms: number;
  browser: string;
  linked: boolean;
}

export interface BrowserOverview {
  services: string[];
  service: string;
  loads: REDPoint[];
  totals: PageStat;
  pages: PageStat[];
  vitals: RouteVitals[];
  browsers: Breakdown[];
  os: Breakdown[];
  devices: Breakdown[];
  slowest: PageView[];
}

export interface BrowserResponse {
  overview: BrowserOverview;
  errors: ErrorGroup[];
  js_errors: number;
  setup: { enabled: boolean; script_path: string; endpoint: string };
}

export type Rating = "good" | "needs-improvement" | "poor";

/** Google's Core Web Vitals thresholds at the 75th percentile: [good up to, poor above]. */
export const THRESHOLDS: Record<VitalName, [number, number]> = {
  lcp: [2500, 4000],
  inp: [200, 500],
  cls: [0.1, 0.25],
  fcp: [1800, 3000],
  ttfb: [800, 1800],
};

export const VITALS: { key: VitalName; label: string; title: string }[] = [
  { key: "lcp", label: "LCP", title: "Largest Contentful Paint: when the main content has rendered" },
  { key: "inp", label: "INP", title: "Interaction to Next Paint: responsiveness to clicks, taps and keys" },
  { key: "cls", label: "CLS", title: "Cumulative Layout Shift: how much the page jumps around" },
  { key: "fcp", label: "FCP", title: "First Contentful Paint: when anything first rendered" },
  { key: "ttfb", label: "TTFB", title: "Time to First Byte: server and network time for the document" },
];

export function rate(v: VitalName, p75: number): Rating {
  const [good, poor] = THRESHOLDS[v];
  if (p75 <= good) return "good";
  if (p75 <= poor) return "needs-improvement";
  return "poor";
}

/** CSS colour class for a rating (shared .ok/.warn/.err). */
export const ratingClass = (r: Rating): string => (r === "good" ? "ok" : r === "poor" ? "err" : "warn");

export function fmtVital(v: VitalName, p75: number): string {
  if (v === "cls") return p75.toFixed(p75 < 0.01 ? 3 : 2);
  return p75 >= 1000 ? `${(p75 / 1000).toFixed(2)} s` : `${Math.round(p75)} ms`;
}

/** The script tag to paste into a site. */
export function snippet(origin: string, scriptPath: string, token = "nexb_YOUR_BROWSER_TOKEN"): string {
  const src = origin.replace(/\/+$/, "") + (scriptPath || "/rum/nex-rum.js");
  return `<script src="${src}" data-key="${token}" async></script>`;
}

/** Shares of a breakdown, largest first, with the tail folded into "Other" past `top`. */
export function shares(items: Breakdown[], top = 6): { name: string; count: number; share: number }[] {
  const total = items.reduce((n, b) => n + b.count, 0);
  if (!total) return [];
  const head = items.slice(0, top);
  const rest = items.slice(top).reduce((n, b) => n + b.count, 0);
  const out = head.map((b) => ({ ...b, share: b.count / total }));
  if (rest) {
    const other = out.find((b) => b.name === "Other");
    if (other) {
      other.count += rest;
      other.share = other.count / total;
    } else out.push({ name: "Other", count: rest, share: rest / total });
  }
  return out;
}
