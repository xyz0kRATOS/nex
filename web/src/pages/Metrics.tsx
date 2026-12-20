import { useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { api } from "../api/client";
import type { MetricName, MetricResult } from "../api/types";
import { Page } from "../components/Layout";
import { alignSeries, Chart } from "../components/Chart";
import { Empty, ErrorBox, Loading, Panel } from "../components/common";
import { apiRange, resolveRange } from "../lib/time";
import { fmtPctAuto, fmtUnit } from "../lib/format";
import { useEventMarkers, useRange, useSearchParams, useSetSearch } from "../lib/hooks";
import { ExportLinks } from "../components/Share";

const AGGS = ["avg", "max", "min", "sum", "last", "rate"];
const GROUPS = ["", "service", "host", "container"];

// One stable formatter per unit, so the chart isn't rebuilt on every render.
const formatters = new Map<string, (v: number) => string>();
function unitFormatter(unit: string | undefined): (v: number) => string {
  const key = unit ?? "";
  let f = formatters.get(key);
  if (!f) {
    // Ratios get as many decimals as their size needs, so tiny values don't
    // collapse into repeated "0.1%" / "<0.1%" axis labels.
    f =
      key === "By/s"
        ? (v: number) => fmtUnit(v, "By") + "/s"
        : key === "1"
          ? fmtPctAuto
          : (v: number) => fmtUnit(v, unit);
    formatters.set(key, f);
  }
  return f;
}

function seriesLabel(labels: Record<string, string>): string {
  const parts = Object.entries(labels)
    .filter(([, v]) => v)
    .map(([k, v]) => (["service", "host", "container"].includes(k) ? v : `${k}=${v}`));
  return parts.join(" · ") || "all";
}

export function MetricsPage() {
  const { range, setRange, refetchInterval } = useRange();
  const search = useSearchParams();
  const setSearch = useSetSearch();
  const str = (k: string) => (typeof search[k] === "string" ? (search[k] as string) : "");
  const name = str("name");
  const agg = str("agg") || "avg";
  const groupBy = search.group_by === undefined ? "service" : str("group_by");
  const service = str("service");
  const [filter, setFilter] = useState("");
  const r = apiRange(range);
  const [fromMs, toMs] = resolveRange(range);
  const xRange = useMemo<[number, number]>(() => [fromMs / 1000, toMs / 1000], [fromMs, toMs]);

  const names = useQuery({
    queryKey: ["metric-names"],
    queryFn: () => api.get<{ metrics: MetricName[] }>("/metrics"),
  });
  const result = useQuery({
    queryKey: ["metric", name, agg, groupBy, service, r],
    queryFn: () =>
      api.get<MetricResult>("/metrics/query", {
        ...r,
        name,
        agg,
        group_by: groupBy,
        service,
        // Agents sample every 10s: a finer step only produces empty buckets.
        step: `${Math.max(10, Math.round((toMs - fromMs) / 1000 / 200))}s`,
      }),
    enabled: !!name,
    refetchInterval,
  });
  const markers = useEventMarkers(r, { service: service || undefined, refetchInterval });
  const meta = names.data?.metrics.find((m) => m.name === name);
  const unit = agg === "rate" ? (meta?.unit === "By" ? "By/s" : "/s") : meta?.unit;
  const chart = useMemo(() => {
    const s = result.data?.series ?? [];
    return {
      data: alignSeries(s.map((x) => x.points)),
      series: s.map((x) => ({ label: seriesLabel(x.labels) })),
    };
  }, [result.data]);
  const yFormat = unitFormatter(unit);
  const onSelect = useMemo(
    () => (a: number, b: number) => setRange({ from: Math.round(a * 1000), to: Math.round(b * 1000) }),
    [setRange],
  );
  const filtered = (names.data?.metrics ?? []).filter((m) => m.name.includes(filter));

  return (
    <Page title="Metrics">
      <div
        className="stack-narrow"
        style={{ display: "grid", gridTemplateColumns: "280px 1fr", gap: 12, alignItems: "start" }}
      >
        <Panel title="Metrics" bodyClass="">
          <div style={{ padding: 8 }}>
            <input
              className="input"
              style={{ width: "100%" }}
              placeholder="filter…"
              value={filter}
              onChange={(e) => setFilter(e.target.value)}
            />
          </div>
          {names.isPending ? (
            <Loading />
          ) : (
            <div style={{ maxHeight: "calc(100vh - 210px)", overflow: "auto" }}>
              {filtered.map((m) => (
                <div
                  key={m.name}
                  className={`nav-link ${m.name === name ? "active" : ""}`}
                  style={{ cursor: "pointer", margin: "0 6px" }}
                  onClick={() =>
                    setSearch({
                      name: m.name,
                      // Log-based metrics are counts per bucket.
                      agg: m.name.startsWith("log.")
                        ? "sum"
                        : m.type === "sum" && m.name.endsWith(".io")
                          ? "rate"
                          : undefined,
                    })
                  }
                  title={`${m.type}${m.unit ? `, ${m.unit}` : ""} · ${m.services.filter(Boolean).join(", ") || "host"}`}
                >
                  <span className="mono truncate" style={{ fontSize: 12 }}>
                    {m.name}
                  </span>
                </div>
              ))}
              {!filtered.length && <Empty>No metrics.</Empty>}
            </div>
          )}
          <div style={{ padding: 8 }} className="help">
            <Link to="/log-metrics" search={(p: Record<string, unknown>) => p}>
              Log-based metrics →
            </Link>
          </div>
        </Panel>
        <div className="grid" style={{ gap: 12 }}>
          <div className="toolbar" style={{ margin: 0 }}>
            <label className="muted">Aggregate</label>
            <select className="select" value={agg} onChange={(e) => setSearch({ agg: e.target.value })}>
              {AGGS.map((a) => (
                <option key={a}>{a}</option>
              ))}
            </select>
            <label className="muted">Group by</label>
            <select
              className="select"
              value={groupBy}
              onChange={(e) => setSearch({ group_by: e.target.value })}
            >
              {GROUPS.map((g) => (
                <option key={g} value={g}>
                  {g || "each series"}
                </option>
              ))}
            </select>
            <label className="muted">Service</label>
            <select
              className="select"
              value={service}
              onChange={(e) => setSearch({ service: e.target.value || undefined })}
            >
              <option value="">any</option>
              {meta?.services.filter(Boolean).map((s) => (
                <option key={s}>{s}</option>
              ))}
            </select>
            {result.data && (
              <span className="help">
                resolution {result.data.resolution} · step {result.data.step_seconds}s
                {result.data.truncated ? " · truncated to 200 series" : ""}
              </span>
            )}
          </div>
          <Panel
            title={name ? <span className="mono">{name}</span> : "Pick a metric"}
            sub={meta ? `${meta.type}${meta.unit ? ` · ${meta.unit}` : ""}` : ""}
            actions={
              name ? (
                <ExportLinks
                  path="/metrics/query"
                  params={{
                    ...r,
                    name,
                    agg,
                    group_by: groupBy,
                    service,
                    step: result.data ? `${result.data.step_seconds}s` : undefined,
                  }}
                />
              ) : undefined
            }
          >
            {!name ? (
              <Empty>Choose a metric on the left. Drag across a chart to zoom in.</Empty>
            ) : result.isPending ? (
              <Loading />
            ) : result.error ? (
              <ErrorBox error={result.error} />
            ) : !chart.series.length ? (
              <Empty>No data in this range.</Empty>
            ) : (
              <Chart
                data={chart.data}
                series={chart.series}
                height={340}
                yFormat={yFormat}
                xRange={xRange}
                onSelect={onSelect}
                markers={markers}
                spanGaps
              />
            )}
          </Panel>
        </div>
      </div>
    </Page>
  );
}
