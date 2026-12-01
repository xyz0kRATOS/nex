import { useQuery } from "@tanstack/react-query";
import { api } from "../api/client";
import type { Health, HealthResult } from "../api/types";
import { apiRange, type TimeRange } from "../lib/time";

export const STATUS_COLOR: Record<Health["status"], string> = {
  healthy: "var(--ok)",
  degraded: "var(--warn)",
  critical: "var(--err)",
  unknown: "var(--text-faint)",
};

/** Current health (15 minutes ending at the range end) for all services. */
export function useHealth(range: TimeRange, refetchInterval: number | false) {
  const { to } = apiRange(range);
  return useQuery({
    queryKey: ["health", to],
    queryFn: () => api.get<HealthResult>("/health", { to }),
    refetchInterval,
  });
}

export function HealthBadge({ h }: { h?: Health }) {
  if (!h) return <span className="faint">–</span>;
  const title = h.reasons.length ? h.reasons.join("\n") : h.status;
  return (
    <span
      className="health-badge"
      style={{ borderColor: STATUS_COLOR[h.status], color: STATUS_COLOR[h.status] }}
      title={title}
    >
      {h.status === "unknown" ? "?" : h.score}
    </span>
  );
}

const LABELS: Record<string, string> = {
  errors: "Errors",
  latency: "Latency vs baseline",
  saturation: "Saturation",
  dependencies: "Dependencies",
};

/** Score with each component's contribution and the reason behind it. */
export function HealthBreakdown({ h }: { h: Health }) {
  const totalWeight = h.components.reduce((s, c) => s + c.weight, 0);
  return (
    <div className="health">
      <div className="health-head">
        <span className="health-score" style={{ color: STATUS_COLOR[h.status] }}>
          {h.status === "unknown" ? "–" : h.score}
        </span>
        <span>
          <span
            className="badge"
            style={{ color: STATUS_COLOR[h.status], borderColor: STATUS_COLOR[h.status] }}
          >
            {h.status}
          </span>
          <div className="help">score out of 100, last 15 minutes</div>
        </span>
      </div>
      {h.components.length === 0 && <div className="help">{h.reasons[0]}</div>}
      {h.components.map((c) => (
        <div key={c.name} className="health-row">
          <div className="health-row-head">
            <span>{LABELS[c.name] ?? c.name}</span>
            <span className="faint">weight {Math.round((c.weight / totalWeight) * 100)}%</span>
            <span className="mono" style={{ marginLeft: "auto" }}>
              {c.value}
            </span>
            <span className="mono health-cscore">{Math.round(c.score)}</span>
          </div>
          <div className="health-bar">
            <span
              style={{
                width: `${Math.max(2, c.score)}%`,
                background: c.score >= 80 ? "var(--ok)" : c.score >= 50 ? "var(--warn)" : "var(--err)",
              }}
            />
          </div>
          <div className="help">{c.detail}</div>
        </div>
      ))}
      {h.components.length > 0 && (
        <div className="help" style={{ marginTop: 6 }}>
          Score = weighted average of the parts above. Healthy ≥ 80, degraded ≥ 50.
        </div>
      )}
    </div>
  );
}
