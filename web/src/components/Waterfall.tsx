import { useMemo, useState } from "react";
import type { Span, TraceAnalysis } from "../api/types";
import { buildRows, rulerTicks } from "../lib/waterfall";
import { fmtMs } from "../lib/format";
import { paletteColor } from "./Chart";

interface Props {
  spans: Span[];
  analysis: TraceAnalysis;
  selected: string | null;
  onSelect: (id: string) => void;
}

/**
 * Trace waterfall: a collapsible span tree beside timing bars on a shared
 * ruler. Critical-path stretches are drawn solid on top of each bar;
 * failing spans are red; the span where an error started and the span with
 * the most self time are badged.
 */
export function Waterfall({ spans, analysis, selected, onSelect }: Props) {
  const [collapsed, setCollapsed] = useState<Set<string>>(new Set());
  const [onlyCritical, setOnlyCritical] = useState(false);
  const [onlyErrors, setOnlyErrors] = useState(false);

  const services = useMemo(() => Array.from(new Set(spans.map((s) => s.service))), [spans]);
  const colorOf = (svc: string) => paletteColor(services.indexOf(svc));
  const origins = useMemo(() => new Set(analysis.error_origins), [analysis]);
  const segsBySpan = useMemo(() => {
    const m = new Map<string, { start_ms: number; end_ms: number }[]>();
    for (const s of analysis.critical_path) m.set(s.span_id, [...(m.get(s.span_id) ?? []), s]);
    return m;
  }, [analysis]);

  const rows = useMemo(() => {
    let r = buildRows(spans, collapsed);
    if (onlyCritical) r = r.filter((x) => (analysis.critical_ms[x.span.span_id] ?? 0) > 0);
    if (onlyErrors) r = r.filter((x) => x.span.status === "error" || (x.span.http_status ?? 0) >= 500);
    return r;
  }, [spans, collapsed, onlyCritical, onlyErrors, analysis]);

  const total = Math.max(analysis.duration_ms, 0.001);
  const ticks = rulerTicks(total);
  const pct = (ms: number) => `${Math.min(100, Math.max(0, (ms / total) * 100))}%`;
  const toggle = (id: string) =>
    setCollapsed((c) => {
      const n = new Set(c);
      if (n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });

  return (
    <div className="wf">
      <div className="wf-toolbar">
        <div className="wf-legend">
          {services.map((s) => (
            <span key={s} className="nowrap">
              <span className="dot" style={{ background: colorOf(s) }} /> <span className="mono">{s}</span>
            </span>
          ))}
        </div>
        <span className="spacer" />
        <label className="muted wf-check">
          <input type="checkbox" checked={onlyCritical} onChange={(e) => setOnlyCritical(e.target.checked)} />{" "}
          critical path only
        </label>
        <label className="muted wf-check">
          <input type="checkbox" checked={onlyErrors} onChange={(e) => setOnlyErrors(e.target.checked)} />{" "}
          errors only
        </label>
        <button className="btn" onClick={() => setCollapsed(new Set())} disabled={!collapsed.size}>
          Expand all
        </button>
      </div>

      <div className="wf-grid wf-head">
        <div className="wf-name muted">Span</div>
        <div className="wf-track">
          {ticks.map((t) => (
            <span key={t} className="wf-tick" style={{ left: pct(t) }}>
              {fmtMs(t)}
            </span>
          ))}
        </div>
        <div className="wf-dur muted">Duration</div>
      </div>

      {rows.map((r) => {
        const s = r.span;
        const failed = s.status === "error" || (s.http_status ?? 0) >= 500;
        const color = colorOf(s.service);
        const segs = segsBySpan.get(s.span_id) ?? [];
        return (
          <div
            key={s.span_id}
            className={`wf-grid wf-row ${selected === s.span_id ? "selected" : ""}`}
            onClick={() => onSelect(s.span_id)}
          >
            <div className="wf-name" style={{ paddingLeft: 8 + r.depth * 14 }}>
              {r.hasChildren ? (
                <button
                  className="wf-toggle"
                  onClick={(e) => {
                    e.stopPropagation();
                    toggle(s.span_id);
                  }}
                  title={collapsed.has(s.span_id) ? `Expand (${r.descendants} spans)` : "Collapse"}
                >
                  {collapsed.has(s.span_id) ? "▸" : "▾"}
                </button>
              ) : (
                <span className="wf-toggle" />
              )}
              <span className="dot" style={{ background: color, flex: "none" }} />
              <span className="truncate">
                <span className="mono">{s.service}</span> <span className="muted">{s.name}</span>
              </span>
              {origins.has(s.span_id) && (
                <span
                  className="badge sev-ERROR"
                  title="The error started here: this span failed and none of its children did"
                >
                  origin
                </span>
              )}
              {analysis.slowest === s.span_id && (
                <span className="badge sev-WARN" title="Most self time in this trace">
                  hot
                </span>
              )}
              {collapsed.has(s.span_id) && <span className="faint">+{r.descendants}</span>}
            </div>
            <div className="wf-track">
              {ticks.map((t) => (
                <span key={t} className="wf-gridline" style={{ left: pct(t) }} />
              ))}
              <div
                className={`wf-bar ${failed ? "failed" : ""}`}
                style={{
                  left: pct(r.offset),
                  width: `max(2px, ${pct(s.duration_ms)})`,
                  background: failed ? "var(--err)" : color,
                }}
              />
              {segs.map((g, i) => (
                <div
                  key={i}
                  className="wf-crit"
                  style={{ left: pct(g.start_ms), width: `max(1px, ${pct(g.end_ms - g.start_ms)})` }}
                />
              ))}
            </div>
            <div className="wf-dur num">{fmtMs(s.duration_ms)}</div>
          </div>
        );
      })}
      <div className="help" style={{ padding: "8px 12px" }}>
        Bars show each span; the solid band drawn over a bar is the <b>critical path</b>, the chain of work
        that determined how long the request took. Speeding up anything off that path would not make this
        request faster.
      </div>
    </div>
  );
}
