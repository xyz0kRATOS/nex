// Pure helpers for the Alerts and Uptime pages (no DOM, unit tested).

import type { AlertChannel, RuleSpec, Silence, SilenceSpec, WeeklyWindow } from "../api/types";
import { fmtMs, fmtNum, fmtPct, fmtRate } from "./format";

export const DAY_NAMES = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"] as const;

export const RED_SIGNALS = [
  { value: "p95", label: "p95 latency (ms)" },
  { value: "p99", label: "p99 latency (ms)" },
  { value: "p50", label: "p50 latency (ms)" },
  { value: "error_rate", label: "error rate (0–1)" },
  { value: "rate", label: "request rate (req/s)" },
  { value: "errors", label: "errors (count)" },
  { value: "calls", label: "requests (count)" },
] as const;

export const METRIC_AGGS = ["avg", "min", "max", "sum", "last", "rate"] as const;

/** Durations as the server accepts them: 90s, 5m, 1h30m, 2d. */
export function isDuration(s: string): boolean {
  return /^(\d+d)?(\d+h)?(\d+m)?(\d+s)?$/.test(s.trim()) && /\d/.test(s);
}

/** Format a rule sample's value by what the rule measures. */
export function fmtRuleValue(rule: Pick<RuleSpec, "kind" | "signal">, v: number): string {
  if (rule.kind === "red") {
    switch (rule.signal) {
      case "p50":
      case "p95":
      case "p99":
        return fmtMs(v);
      case "error_rate":
        return fmtPct(v, 2);
      case "rate":
        return fmtRate(v);
    }
  }
  return fmtNum(v);
}

/** Problems in a rule draft that the form can point out before saving. */
export function ruleProblems(r: RuleSpec): string[] {
  const out: string[] = [];
  if (!r.name.trim()) out.push("Name is required.");
  if (r.kind === "metric" && !r.metric?.trim()) out.push("Choose a metric.");
  if (!isDuration(r.window)) out.push("Window must be a duration such as 5m.");
  if (r.for && !isDuration(r.for)) out.push("“For” must be a duration such as 2m (or empty).");
  if (!Number.isFinite(r.threshold)) out.push("Threshold must be a number.");
  return out;
}

/** "k=v, k2=v2" -> map (blank entries ignored). */
export function parseLabels(s: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const part of s.split(",")) {
    const i = part.indexOf("=");
    if (i <= 0) continue;
    const k = part.slice(0, i).trim();
    if (k) out[k] = part.slice(i + 1).trim();
  }
  return out;
}

export function formatLabels(m: Record<string, string> | undefined): string {
  return Object.entries(m ?? {})
    .map(([k, v]) => `${k}=${v}`)
    .join(", ");
}

/** Comma-separated list -> trimmed non-empty items. */
export function splitList(s: string): string[] {
  return s
    .split(",")
    .map((x) => x.trim())
    .filter(Boolean);
}

/** Human description of a weekly window, e.g. "Sat, Sun 22:00–02:00 (UTC)". */
export function describeWeekly(w: WeeklyWindow): string {
  const days = [...w.days].sort((a, b) => a - b);
  let dayText = days.map((d) => DAY_NAMES[d] ?? "?").join(", ");
  if (days.length === 7) dayText = "Every day";
  else if (days.join() === "1,2,3,4,5") dayText = "Weekdays";
  else if (days.join() === "0,6") dayText = "Weekends";
  const time = w.start === w.end ? `from ${w.start}, 24h` : `${w.start}–${w.end}`;
  return `${dayText} ${time} (${w.timezone || "UTC"})`;
}

/** What a silence matches, e.g. "rule alerts · service checkout*". */
export function describeMatchers(s: SilenceSpec): string {
  const parts: string[] = [];
  if (s.kind) parts.push(`${s.kind} alerts`);
  if (s.service) parts.push(`service ${s.service}`);
  if (s.name) parts.push(`name ${s.name}`);
  if (s.incident_id) parts.push(`incident #${s.incident_id}`);
  return parts.length ? parts.join(" · ") : "everything";
}

/** Whether a silence is muting now, will later, or is over. */
export function silenceStatus(
  s: Pick<Silence, "active" | "starts_at" | "ends_at" | "weekly">,
  now = Date.now(),
) {
  if (s.active) return "active";
  if (s.ends_at && Date.parse(s.ends_at) <= now) return "expired";
  if (Date.parse(s.starts_at) > now) return "scheduled";
  return s.weekly ? "waiting" : "expired";
}

/** ISO time -> value for <input type="datetime-local"> in local time. */
export function toLocalInput(iso: string | undefined): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (isNaN(d.getTime())) return "";
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

/** <input type="datetime-local"> value -> ISO (undefined when empty). */
export function fromLocalInput(v: string): string | undefined {
  if (!v) return undefined;
  const d = new Date(v);
  return isNaN(d.getTime()) ? undefined : d.toISOString();
}

/** Uptime as a percentage with the digits that matter (99.95%, 100%). */
export function fmtUptime(ratio: number | null | undefined): string {
  if (ratio == null || !Number.isFinite(ratio)) return "–";
  if (ratio >= 1) return "100%";
  const p = ratio * 100;
  return `${p >= 99 ? (Math.floor(p * 100) / 100).toFixed(2) : p.toFixed(1)}%`;
}

export function uptimeClass(ratio: number | null | undefined): string {
  if (ratio == null) return "faint";
  if (ratio >= 0.999) return "ok";
  if (ratio >= 0.99) return "warn";
  return "err";
}

/** Where a channel delivers, without secrets. */
export function channelTarget(c: AlertChannel): string {
  switch (c.type) {
    case "email":
      return `${(c.to ?? []).join(", ")} via ${c.smtp_host ?? "?"}`;
    case "pagerduty":
      return "PagerDuty Events API";
    default:
      return c.url ? "webhook URL set" : "no URL";
  }
}

export const CHANNEL_LABEL: Record<AlertChannel["type"], string> = {
  slack: "Slack",
  discord: "Discord",
  teams: "Microsoft Teams",
  pagerduty: "PagerDuty",
  email: "Email (SMTP)",
  webhook: "Webhook",
};
