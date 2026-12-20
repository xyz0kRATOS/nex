import type { DeployCheck, NexEvent } from "../api/types";

export interface Marker {
  t: number;
  label: string;
  color?: string;
}

/**
 * Chart markers (unix seconds) for events of the given kinds. Deploys that a
 * regression check flagged are drawn in the error colour with the reasons.
 */
export function eventMarkers(
  events: NexEvent[],
  kinds: string[] = ["deploy"],
  checks: DeployCheck[] = [],
): Marker[] {
  const verdict = new Map(checks.map((c) => [`${c.event.time}|${c.event.title}`, c]));
  return events
    .filter((e) => kinds.includes(e.kind))
    .map((e) => {
      const c = verdict.get(`${e.time}|${e.title}`);
      const who = e.service ? `${e.service} ` : "";
      const when = new Date(e.time).toLocaleString();
      let label = `${e.kind}: ${who}${e.title} (${when})`;
      if (c?.verdict === "regression") label += ` · regression: ${(c.reasons ?? []).join(", ")}`;
      return {
        t: Date.parse(e.time) / 1000,
        label,
        ...(c?.verdict === "regression" ? { color: "var(--err)" } : {}),
      };
    })
    .sort((a, b) => a.t - b.t);
}
