import { useQuery } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { api } from "../api/client";
import type { Edge, ErrorOriginsResult } from "../api/types";
import { Empty, ErrorBox, Loading, Panel } from "./common";
import { errClass, fmtMs, fmtNum, fmtPct, fmtRate } from "../lib/format";

type Range = { from: string; to: string };

function EdgeTable({ edges, side }: { edges: Edge[]; side: "child" | "parent" }) {
  const navigate = useNavigate();
  if (!edges.length)
    return <Empty>{side === "child" ? "Calls no other service." : "No instrumented callers."}</Empty>;
  return (
    <table className="data">
      <thead>
        <tr>
          <th>{side === "child" ? "Calls to" : "Called by"}</th>
          <th className="num">Rate</th>
          <th className="num">Error rate</th>
          <th className="num">p95</th>
          <th className="num">p99</th>
        </tr>
      </thead>
      <tbody>
        {edges.map((e) => (
          <tr
            key={e.parent + e.child}
            className="clickable"
            onClick={() =>
              void navigate({
                to: "/dependencies",
                search: (p: Record<string, unknown>) => ({
                  range: p.range,
                  from: p.from,
                  to: p.to,
                  parent: e.parent,
                  child: e.child,
                }),
              })
            }
          >
            <td className="mono">{side === "child" ? e.child : e.parent}</td>
            <td className="num">{fmtRate(e.rate_per_sec)}</td>
            <td className={`num ${errClass(e.error_rate)}`}>{fmtPct(e.error_rate)}</td>
            <td className="num">{fmtMs(e.p95_ms)}</td>
            <td className="num">{fmtMs(e.p99_ms)}</td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

/** Upstream callers and downstream dependencies of a service. */
export function ServiceDeps({
  name,
  r,
  refetchInterval,
}: {
  name: string;
  r: Range;
  refetchInterval: number | false;
}) {
  const edges = useQuery({
    queryKey: ["edges", r],
    queryFn: () => api.get<{ edges: Edge[] }>("/edges", r),
    refetchInterval,
  });
  const all = edges.data?.edges ?? [];
  return (
    <div className="grid cols-2">
      <Panel title="Dependencies" sub="what this service calls, measured by its client spans" bodyClass="">
        {edges.isPending ? (
          <Loading />
        ) : (
          <EdgeTable edges={all.filter((e) => e.parent === name)} side="child" />
        )}
      </Panel>
      <Panel title="Callers" sub="services that call this one" bodyClass="">
        {edges.isPending ? (
          <Loading />
        ) : (
          <EdgeTable edges={all.filter((e) => e.child === name)} side="parent" />
        )}
      </Panel>
    </div>
  );
}

/**
 * Where this service's errors start: the deepest failing span of recent
 * failing traces, so failures caused by a dependency are attributed to it.
 */
export function ErrorOrigins({
  name,
  r,
  refetchInterval,
}: {
  name: string;
  r: Range;
  refetchInterval: number | false;
}) {
  const q = useQuery({
    queryKey: ["error-origins", name, r],
    queryFn: () => api.get<ErrorOriginsResult>(`/services/${encodeURIComponent(name)}/error-origins`, r),
    refetchInterval,
  });
  const res = q.data;
  const downstream = res?.origins.filter((o) => o.downstream).reduce((n, o) => n + o.traces, 0) ?? 0;
  const total = res?.origins.reduce((n, o) => n + o.traces, 0) ?? 0;
  return (
    <Panel
      title="Where its errors start"
      sub={
        res?.sampled_traces
          ? `from the ${res.sampled_traces} most recent failing traces through ${name}`
          : "from recent failing traces"
      }
      bodyClass=""
    >
      {q.isPending ? (
        <Loading />
      ) : q.error ? (
        <ErrorBox error={q.error} />
      ) : !res?.origins.length ? (
        <Empty>No failing traces through {name} in this range.</Empty>
      ) : (
        <>
          {downstream > 0 && (
            <div className="help" style={{ padding: "10px 12px 0" }}>
              <b className={downstream / total > 0.5 ? "err" : "warn"}>{fmtPct(downstream / total, 0)}</b> of
              these failures started in a dependency, not in {name} itself.
            </div>
          )}
          <table className="data">
            <thead>
              <tr>
                <th className="num">Traces</th>
                <th>Started in</th>
                <th>Error</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {res.origins.map((o, i) => (
                <tr key={i}>
                  <td className="num">{fmtNum(o.traces)}</td>
                  <td>
                    <span className="mono">{o.service}</span> <span className="muted">{o.operation}</span>
                    {o.peer && <span className="mono"> → {o.peer}</span>}{" "}
                    <span className={`badge ${o.downstream ? "sev-WARN" : "sev-INFO"}`}>
                      {o.downstream ? "dependency" : "this service"}
                    </span>
                  </td>
                  <td className="mono truncate" style={{ maxWidth: 360 }} title={o.message}>
                    {o.message || <span className="faint">(no status message)</span>}
                  </td>
                  <td className="nowrap">
                    <Link to="/traces/$id" params={{ id: o.example_trace }} search={{}}>
                      example →
                    </Link>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </>
      )}
    </Panel>
  );
}
