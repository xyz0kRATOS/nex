import type { EvidenceLink, Incident, IncidentAction, TimelineEntry } from "../api/types";
import { fmtMs, fmtNum, fmtPctAuto } from "./format";

export interface RouteTarget {
  to: string;
  params: Record<string, string>;
  search: Record<string, unknown>;
}

/** Where an evidence link goes in the dashboard. */
export function evidenceTarget(l: EvidenceLink): RouteTarget {
  const p = l.params;
  const range = { from: num(p.from), to: num(p.to) };
  switch (l.type) {
    case "logs":
      return { to: "/logs", params: {}, search: { ...range, q: p.q } };
    case "traces":
      return {
        to: "/traces",
        params: {},
        search: { ...range, service: p.service, errors: p.errors ? true : undefined, sort: p.sort },
      };
    case "trace":
      return { to: "/traces/$id", params: { id: p.id ?? "" }, search: {} };
    case "metric":
      return { to: "/metrics", params: {}, search: { ...range, name: p.name, service: p.service } };
    case "service":
      return { to: "/services/$name", params: { name: p.name ?? "" }, search: range };
    case "edge":
      return { to: "/dependencies", params: {}, search: { ...range, parent: p.parent, child: p.child } };
    case "incident":
      return { to: "/incidents/$id", params: { id: p.id ?? "" }, search: {} };
  }
}

function num(s: string | undefined): number | undefined {
  const n = Number(s);
  return s && isFinite(n) ? n : undefined;
}

/** Chart window for an incident: 15 minutes before it to 5 after (or now). */
export function incidentWindow(
  inc: Pick<Incident, "started_at" | "resolved_at">,
  now = Math.ceil(Date.now() / 60_000) * 60_000, // whole minutes keep query keys stable
): [number, number] {
  const start = Date.parse(inc.started_at);
  const end = inc.resolved_at ? Math.min(Date.parse(inc.resolved_at) + 5 * 60_000, now) : now;
  const from = Math.floor((start - 15 * 60_000) / 60_000) * 60_000;
  return [from, Math.max(end, from + 20 * 60_000)];
}

const KIND_LABEL: Record<string, string> = {
  error_rate: "Error rate",
  latency: "Latency p95",
  throughput_drop: "Traffic drop",
  log_errors: "Error log burst",
  new_error: "New error signature",
  cpu_saturation: "CPU saturation",
  memory_saturation: "Memory saturation",
  restart: "Crash restart",
  oom_kill: "Out of memory",
};

export function kindLabel(kind: string): string {
  return KIND_LABEL[kind] ?? kind;
}

/** Formats a signal's value in its natural unit. */
export function signalValue(kind: string, v: number): string {
  switch (kind) {
    case "error_rate":
    case "cpu_saturation":
    case "memory_saturation":
      return fmtPctAuto(v);
    case "latency":
      return fmtMs(v);
    case "throughput_drop":
      return `${fmtNum(v)}/min`;
    case "log_errors":
      return `${fmtNum(v)}/min`;
    default:
      return fmtNum(v);
  }
}

/** One row of the incident timeline: a detected event or a person's action. */
export type FeedItem =
  | { ts: number; kind: "entry"; entry: TimelineEntry }
  | { ts: number; kind: "action"; action: IncidentAction };

/** Merges the analysis timeline with the action log, in time order (detected events first on ties). */
export function mergeFeed(timeline: TimelineEntry[], actions: IncidentAction[]): FeedItem[] {
  const items: FeedItem[] = [
    ...timeline.map((entry) => ({ ts: entry.ts, kind: "entry" as const, entry })),
    ...actions.map((action) => ({ ts: Date.parse(action.ts) / 1000, kind: "action" as const, action })),
  ];
  return items
    .map((it, i) => ({ it, i }))
    .sort((a, b) => a.it.ts - b.it.ts || a.i - b.i)
    .map((x) => x.it);
}

/** Headline for an action in the timeline. */
export function actionTitle(a: IncidentAction): string {
  switch (a.kind) {
    case "ack":
      return `Acknowledged by ${a.actor}`;
    case "assign":
      return `Assigned to ${a.body ?? "?"} by ${a.actor}`;
    case "unassign":
      return `Unassigned ${a.body ?? ""} by ${a.actor}`.replace("  ", " ");
    case "note":
      return `Note from ${a.actor}`;
    case "resolve":
      return `Resolved by ${a.actor}`;
    case "reopen":
      return `Reopened by ${a.actor}`;
    case "postmortem":
      return a.body ? `Postmortem linked by ${a.actor}` : `Postmortem unlinked by ${a.actor}`;
  }
}
