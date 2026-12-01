import { useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { api } from "../api/client";
import type { Edge, Health, ServiceSummary } from "../api/types";
import { Page } from "../components/Layout";
import { Empty, ErrorBox, Loading, Panel } from "../components/common";
import { HealthBreakdown, STATUS_COLOR, useHealth } from "../components/Health";
import { DEFAULT_LAYOUT as L, edgeKey, edgePath, layoutGraph } from "../lib/graphLayout";
import { apiRange } from "../lib/time";
import { fmtMs, fmtPct, fmtRate } from "../lib/format";
import { useRange, useSearchParams, useSetSearch } from "../lib/hooks";

const rangeOnly = (p: Record<string, unknown>) => ({ range: p.range, from: p.from, to: p.to });

function edgeColor(errRate: number): string {
  if (errRate >= 0.05) return "var(--err)";
  if (errRate >= 0.01) return "var(--warn)";
  return "var(--text-faint)";
}

function truncate(s: string, n: number) {
  return s.length > n ? s.slice(0, n - 1) + "…" : s;
}

/** Service dependency map built from traces, coloured by health. */
export function ServiceMapPage() {
  const { range, refetchInterval } = useRange();
  const search = useSearchParams();
  const setSearch = useSetSearch();
  const navigate = useNavigate();
  const selected = typeof search.node === "string" ? search.node : null;
  const [hover, setHover] = useState<string | null>(null);
  const r = apiRange(range);

  const edgesQ = useQuery({
    queryKey: ["edges", r],
    queryFn: () => api.get<{ edges: Edge[] }>("/edges", r),
    refetchInterval,
  });
  const servicesQ = useQuery({
    queryKey: ["services", r],
    queryFn: () => api.get<{ services: ServiceSummary[] }>("/services", r),
    refetchInterval,
  });
  const healthQ = useHealth(range, refetchInterval);

  const health = useMemo(
    () => new Map((healthQ.data?.services ?? []).map((h) => [h.service, h])),
    [healthQ.data],
  );
  const services = useMemo(
    () => new Map((servicesQ.data?.services ?? []).map((s) => [s.name, s])),
    [servicesQ.data],
  );
  const edges = useMemo(() => edgesQ.data?.edges ?? [], [edgesQ.data]);

  // Show services that take part in calls, plus any that serve requests.
  const nodeIds = useMemo(() => {
    const ids = new Set<string>();
    for (const e of edges) {
      ids.add(e.parent);
      ids.add(e.child);
    }
    for (const s of services.values()) if (s.calls > 0) ids.add(s.name);
    return [...ids];
  }, [edges, services]);
  const layout = useMemo(
    () =>
      layoutGraph(
        nodeIds,
        edges.map((e) => ({ from: e.parent, to: e.child })),
      ),
    [nodeIds, edges],
  );
  const maxRate = Math.max(0.0001, ...edges.map((e) => e.rate_per_sec));
  const related = useMemo(() => {
    const focus = hover ?? selected;
    if (!focus) return null;
    const s = new Set([focus]);
    for (const e of edges) {
      if (e.parent === focus) s.add(e.child);
      if (e.child === focus) s.add(e.parent);
    }
    return s;
  }, [hover, selected, edges]);

  const sel = selected ? health.get(selected) : undefined;
  const selSvc = selected ? services.get(selected) : undefined;
  const loading = edgesQ.isPending || servicesQ.isPending;
  const error = edgesQ.error ?? servicesQ.error;

  return (
    <Page title="Service map">
      <div className="map-legend" style={{ marginBottom: 10 }}>
        {(["healthy", "degraded", "critical", "unknown"] as Health["status"][]).map((s) => (
          <span key={s}>
            <span className="dot" style={{ background: STATUS_COLOR[s] }} /> {s}
          </span>
        ))}
        <span>┆ dashed: not instrumented (database, external API)</span>
        <span>
          edges: thicker = more calls, <span style={{ color: "var(--warn)" }}>≥1%</span> /{" "}
          <span style={{ color: "var(--err)" }}>≥5%</span> errors
        </span>
      </div>
      {loading ? (
        <Loading />
      ) : error ? (
        <ErrorBox error={error} />
      ) : nodeIds.length === 0 ? (
        <Empty>
          No service calls in this range. The map is built from traces: instrument services with
          OpenTelemetry.
        </Empty>
      ) : (
        <div className="map-wrap">
          <Panel bodyClass="map-canvas">
            <svg
              viewBox={`0 0 ${layout.width} ${layout.height + 20}`}
              // Scale down to the panel width, never up past natural size.
              style={{ width: "100%", maxWidth: layout.width, height: "auto", display: "block" }}
              role="img"
              aria-label="Service dependency map"
            >
              <defs>
                {["var(--text-faint)", "var(--warn)", "var(--err)"].map((c, i) => (
                  <marker
                    key={i}
                    id={`arrow${i}`}
                    viewBox="0 0 10 10"
                    refX="9"
                    refY="5"
                    markerWidth="7"
                    markerHeight="7"
                    orient="auto-start-reverse"
                  >
                    <path d="M 0 0 L 10 5 L 0 10 z" fill={c} />
                  </marker>
                ))}
              </defs>
              {edges.map((e) => {
                const a = layout.nodes.get(e.parent);
                const b = layout.nodes.get(e.child);
                if (!a || !b) return null;
                const back = layout.backEdges.has(edgeKey({ from: e.parent, to: e.child }));
                const d = edgePath(a, b, back);
                const color = edgeColor(e.error_rate);
                const marker = color === "var(--err)" ? 2 : color === "var(--warn)" ? 1 : 0;
                const width = 1.2 + 4 * Math.sqrt(e.rate_per_sec / maxRate);
                const dim = related && !(related.has(e.parent) && related.has(e.child)) ? "dim" : "";
                const mx = (a.x + L.nodeWidth + b.x) / 2;
                const my = (a.y + b.y) / 2 + L.nodeHeight / 2 - 6;
                const open = () =>
                  void navigate({
                    to: "/dependencies",
                    search: (p: Record<string, unknown>) => ({
                      ...rangeOnly(p),
                      parent: e.parent,
                      child: e.child,
                    }),
                  });
                return (
                  <g key={e.parent + "→" + e.child} className={dim} onClick={open}>
                    <title>
                      {`${e.parent} → ${e.child}\n${fmtRate(e.rate_per_sec)}, ${fmtPct(e.error_rate)} errors\np50 ${fmtMs(e.p50_ms)} · p95 ${fmtMs(e.p95_ms)} · p99 ${fmtMs(e.p99_ms)}`}
                    </title>
                    <path className="map-edge-hit" d={d} />
                    <path
                      className="map-edge"
                      d={d}
                      stroke={color}
                      strokeWidth={width}
                      markerEnd={`url(#arrow${marker})`}
                    />
                    {!back && b.layer > a.layer && (
                      <text className="map-edge-label" x={mx} y={my} textAnchor="middle">
                        {fmtMs(e.p95_ms)}
                        {e.error_rate >= 0.01 ? ` · ${fmtPct(e.error_rate, 0)}` : ""}
                      </text>
                    )}
                  </g>
                );
              })}
              {[...layout.nodes.values()].map((n) => {
                const h = health.get(n.id);
                const s = services.get(n.id);
                const external = !h && !s;
                const color = h ? STATUS_COLOR[h.status] : "var(--border-strong)";
                const dim = related && !related.has(n.id) ? "dim" : "";
                const sub = external
                  ? "not instrumented"
                  : s?.calls
                    ? `${fmtRate(s.rate_per_sec)} · ${fmtPct(s.error_rate)} err · p95 ${fmtMs(s.p95_ms)}`
                    : "no requests in range";
                return (
                  <g
                    key={n.id}
                    className={`map-node ${external ? "external" : ""} ${selected === n.id ? "selected" : ""} ${dim}`}
                    transform={`translate(${n.x}, ${n.y})`}
                    onMouseEnter={() => setHover(n.id)}
                    onMouseLeave={() => setHover(null)}
                    onClick={() => !external && setSearch({ node: n.id }, true)}
                  >
                    <title>{h?.reasons.length ? `${n.id}\n${h.reasons.join("\n")}` : n.id}</title>
                    <rect className="box" width={L.nodeWidth} height={L.nodeHeight} rx="8" />
                    {!external && <rect width="5" height={L.nodeHeight} rx="2" fill={color} />}
                    <text className="name" x="14" y="22">
                      {truncate(n.id, 19)}
                    </text>
                    {h && h.status !== "unknown" && (
                      <text
                        x={L.nodeWidth - 10}
                        y="22"
                        textAnchor="end"
                        style={{ fill: color, fontWeight: 700 }}
                      >
                        {h.score}
                      </text>
                    )}
                    <text className="sub" x="14" y="41">
                      {truncate(sub, 32)}
                    </text>
                  </g>
                );
              })}
            </svg>
          </Panel>
          <Panel
            title={selected ? <span className="mono">{selected}</span> : "Service health"}
            actions={
              selected && (
                <Link to="/services/$name" params={{ name: selected }} search={rangeOnly} className="help">
                  open service →
                </Link>
              )
            }
          >
            {!selected ? (
              <div className="help">
                Click a service to see how its health score is computed. Click an edge for that dependency's
                latency and errors over time. Hover to highlight a service's neighbours.
              </div>
            ) : sel ? (
              <>
                <HealthBreakdown h={sel} />
                {selSvc?.operations?.length ? (
                  <div className="help" style={{ marginTop: 10 }}>
                    Operations: {selSvc.operations.join(", ")}
                  </div>
                ) : null}
              </>
            ) : (
              <Loading />
            )}
          </Panel>
        </div>
      )}
    </Page>
  );
}
