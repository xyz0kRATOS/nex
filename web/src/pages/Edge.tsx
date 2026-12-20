import { useMemo } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { api } from "../api/client";
import type { Edge, REDPoint } from "../api/types";
import { Page } from "../components/Layout";
import { Chart } from "../components/Chart";
import { Empty, ErrorBox, Loading, Panel, Stat } from "../components/common";
import { apiRange, resolveRange, stepFor } from "../lib/time";
import { errClass, fmtMs, fmtNum, fmtPct, fmtRate, fmtPctAuto } from "../lib/format";
import { useRange, useSearchParams } from "../lib/hooks";

const rangeOnly = (p: Record<string, unknown>) => ({ range: p.range, from: p.from, to: p.to });

/** One caller -> callee edge: call rate, errors and latency over time. */
export function EdgePage() {
  const search = useSearchParams();
  const parent = typeof search.parent === "string" ? search.parent : "";
  const child = typeof search.child === "string" ? search.child : "";
  const { range, setRange, refetchInterval } = useRange();
  const r = apiRange(range);
  const step = stepFor(range);
  const [fromMs, toMs] = resolveRange(range);
  const xRange = useMemo<[number, number]>(() => [fromMs / 1000, toMs / 1000], [fromMs, toMs]);

  const red = useQuery({
    queryKey: ["edge-red", parent, child, r, step],
    queryFn: () => api.get<{ points: REDPoint[] }>("/edges/red", { ...r, parent, child, step }),
    enabled: !!parent && !!child,
    refetchInterval,
  });
  const edges = useQuery({
    queryKey: ["edges", r],
    queryFn: () => api.get<{ edges: Edge[] }>("/edges", r),
    refetchInterval,
  });
  const e = edges.data?.edges.find((x) => x.parent === parent && x.child === child);
  const pts = useMemo(() => red.data?.points ?? [], [red.data]);
  const charts = useMemo(() => {
    const t = pts.map((p) => Date.parse(p.time) / 1000);
    return {
      rate: [t, pts.map((p) => p.rate_per_sec)] as [number[], ...(number | null)[][]],
      err: [t, pts.map((p) => (p.calls ? p.error_rate : null))] as [number[], ...(number | null)[][]],
      lat: [t, pts.map((p) => p.p50_ms), pts.map((p) => p.p95_ms), pts.map((p) => p.p99_ms)] as [
        number[],
        ...(number | null)[][],
      ],
    };
  }, [pts]);
  const onSelect = useMemo(
    () => (a: number, b: number) => setRange({ from: Math.round(a * 1000), to: Math.round(b * 1000) }),
    [setRange],
  );
  const calleeIsService = !child.includes(":") && !child.includes(".");

  if (!parent || !child)
    return (
      <Page title="Dependency">
        <Empty>
          No dependency selected. Open one from a service's dependency table or the{" "}
          <Link to="/map" search={rangeOnly}>
            service map
          </Link>
          .
        </Empty>
      </Page>
    );

  return (
    <Page
      title={
        <>
          <Link to="/services" search={rangeOnly} className="muted">
            Services
          </Link>
          <span className="faint">/</span>
          <Link to="/services/$name" params={{ name: parent }} search={rangeOnly} className="mono">
            {parent}
          </Link>
          <span className="faint">→</span>
          {calleeIsService ? (
            <Link to="/services/$name" params={{ name: child }} search={rangeOnly} className="mono">
              {child}
            </Link>
          ) : (
            <span className="mono">{child}</span>
          )}
        </>
      }
    >
      <div className="grid cols-4" style={{ marginBottom: 12 }}>
        <Stat
          label="Calls"
          value={e ? fmtRate(e.rate_per_sec) : "–"}
          hint={e ? `${fmtNum(e.calls)} in range` : ""}
        />
        <Stat
          label="Error rate"
          value={e ? fmtPct(e.error_rate) : "–"}
          cls={e ? errClass(e.error_rate) : ""}
          hint={e ? `${fmtNum(e.errors)} failed calls` : ""}
        />
        <Stat
          label="Latency p95"
          value={e ? fmtMs(e.p95_ms) : "–"}
          hint={e ? `p50 ${fmtMs(e.p50_ms)}` : ""}
        />
        <Stat label="Latency p99" value={e ? fmtMs(e.p99_ms) : "–"} hint="measured by the caller" />
      </div>
      <div className="grid cols-3" style={{ marginBottom: 12 }}>
        <Panel title="Calls" sub="per second">
          {red.isPending ? (
            <Loading />
          ) : red.error ? (
            <ErrorBox error={red.error} />
          ) : !pts.length ? (
            <Empty>No calls in this range.</Empty>
          ) : (
            <Chart
              data={charts.rate}
              series={[{ label: "calls/s", fill: true }]}
              yMin={0}
              yFormat={fmtRate}
              xRange={xRange}
              onSelect={onSelect}
            />
          )}
        </Panel>
        <Panel title="Error rate">
          {pts.length ? (
            <Chart
              data={charts.err}
              series={[{ label: "errors", color: "var(--err)", fill: true }]}
              yMin={0}
              yFormat={fmtPctAuto}
              xRange={xRange}
              onSelect={onSelect}
            />
          ) : (
            <Empty>–</Empty>
          )}
        </Panel>
        <Panel title="Latency">
          {pts.length ? (
            <Chart
              data={charts.lat}
              series={[{ label: "p50" }, { label: "p95", color: 2 }, { label: "p99", color: 4 }]}
              yMin={0}
              yFormat={fmtMs}
              xRange={xRange}
              onSelect={onSelect}
            />
          ) : (
            <Empty>–</Empty>
          )}
        </Panel>
      </div>
      <div className="help">
        Latency here is measured on the caller's side (its CLIENT span), so it includes network time and
        queueing, which the callee's own latency does not.{" "}
        {calleeIsService && (
          <Link
            to="/traces"
            search={(p: Record<string, unknown>) => ({ ...rangeOnly(p), service: child, errors: 1 })}
          >
            Failing traces through {child} →
          </Link>
        )}
      </div>
    </Page>
  );
}
