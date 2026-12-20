import { useMemo } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link, useParams } from "@tanstack/react-router";
import { api } from "../api/client";
import type {
  DeployCheck,
  ErrorGroup,
  LogResult,
  MetricResult,
  NexEvent,
  REDPoint,
  ServiceSummary,
} from "../api/types";
import { eventMarkers } from "../lib/markers";
import { ExportLinks } from "../components/Share";
import { Page } from "../components/Layout";
import { ErrorOrigins, ServiceDeps } from "../components/ServiceDeps";
import { HealthBreakdown, useHealth } from "../components/Health";
import { alignSeries, Chart } from "../components/Chart";
import { Empty, ErrorBox, Loading, Panel, Severity, Stat } from "../components/common";
import { apiRange, resolveRange, stepFor } from "../lib/time";
import {
  errClass,
  fmtAgo,
  fmtBytes,
  fmtMs,
  fmtNum,
  fmtPct,
  fmtRate,
  fmtTime,
  fmtPctAuto,
} from "../lib/format";
import { useRange } from "../lib/hooks";

export function ServiceDetailPage() {
  const { name } = useParams({ strict: false }) as { name: string };
  const { range, setRange, refetchInterval } = useRange();
  const r = apiRange(range);
  const step = stepFor(range);
  const [fromMs, toMs] = resolveRange(range);
  const xRange = useMemo<[number, number]>(() => [fromMs / 1000, toMs / 1000], [fromMs, toMs]);
  const q = { refetchInterval };

  const summary = useQuery({
    queryKey: ["services", r],
    queryFn: () => api.get<{ services: ServiceSummary[] }>("/services", r),
    ...q,
  });
  const red = useQuery({
    queryKey: ["red", name, r, step],
    queryFn: () =>
      api.get<{ points: REDPoint[] }>(`/services/${encodeURIComponent(name)}/red`, { ...r, step }),
    ...q,
  });
  const events = useQuery({
    queryKey: ["events", name, r],
    queryFn: () => api.get<{ events: NexEvent[] }>("/events", { ...r, service: name }),
    ...q,
  });
  const deploys = useQuery({
    queryKey: ["deploys", name, r],
    queryFn: () => api.get<{ deploys: DeployCheck[] }>(`/services/${encodeURIComponent(name)}/deploys`, r),
    ...q,
  });
  const errors = useQuery({
    queryKey: ["errors", name, r],
    queryFn: () => api.get<{ errors: ErrorGroup[] }>("/errors", { ...r, service: name, limit: 10 }),
    ...q,
  });
  const logs = useQuery({
    queryKey: ["logs", "svc-errors", name, r],
    queryFn: () => api.get<LogResult>("/logs", { ...r, q: `service:${name} level:>=warn`, limit: 15 }),
    ...q,
  });
  const cpu = useQuery({
    queryKey: ["metric", "cpu", name, r],
    queryFn: () =>
      api.get<MetricResult>("/metrics/query", {
        ...r,
        name: "container.cpu.utilization",
        service: name,
        agg: "avg",
        group_by: "container",
      }),
    ...q,
  });
  const mem = useQuery({
    queryKey: ["metric", "mem", name, r],
    queryFn: () =>
      api.get<MetricResult>("/metrics/query", {
        ...r,
        name: "container.memory.usage",
        service: name,
        agg: "max",
        group_by: "container",
      }),
    ...q,
  });

  const s = summary.data?.services.find((x) => x.name === name);
  const healthQ = useHealth(range, refetchInterval);
  const health = healthQ.data?.services.find((x) => x.service === name);
  const pts = useMemo(() => red.data?.points ?? [], [red.data]);
  const markers = useMemo(
    () =>
      eventMarkers(
        events.data?.events ?? [],
        ["deploy", "start", "die", "oom", "restart"],
        deploys.data?.deploys,
      ),
    [events.data, deploys.data],
  );
  const verdicts = useMemo(
    () => new Map((deploys.data?.deploys ?? []).map((d) => [`${d.event.time}|${d.event.title}`, d])),
    [deploys.data],
  );
  const regressions = (deploys.data?.deploys ?? []).filter((d) => d.verdict === "regression");
  const redData = useMemo(() => {
    const t = pts.map((p) => Date.parse(p.time) / 1000);
    return {
      rate: [t, pts.map((p) => p.rate_per_sec)] as [number[], ...(number | null)[][]],
      errRate: [t, pts.map((p) => (p.calls ? p.error_rate : null))] as [number[], ...(number | null)[][]],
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
  const metricChart = (m: MetricResult | undefined) =>
    m && m.series.length
      ? {
          data: alignSeries(m.series.map((x) => x.points)),
          series: m.series.map((x) => ({ label: x.labels.container ?? "?" })),
        }
      : null;
  const cpuChart = metricChart(cpu.data);
  const memChart = metricChart(mem.data);

  return (
    <Page
      title={
        <>
          <Link to="/services" search={(p: Record<string, unknown>) => p} className="muted">
            Services
          </Link>
          <span className="faint">/</span>
          <span className="mono">{name}</span>
        </>
      }
    >
      <div className="grid cols-4" style={{ marginBottom: 12 }}>
        <Stat
          label="Throughput"
          value={s?.calls ? fmtRate(s.rate_per_sec) : "–"}
          hint={s ? `${fmtNum(s.calls)} requests` : ""}
        />
        <Stat
          label="Error rate"
          value={s?.calls ? fmtPct(s.error_rate) : "–"}
          cls={s ? errClass(s.error_rate) : ""}
          hint={s ? `${fmtNum(s.errors)} failed` : ""}
        />
        <Stat
          label="Latency p95"
          value={s?.calls ? fmtMs(s.p95_ms) : "–"}
          hint={s?.calls ? `p50 ${fmtMs(s.p50_ms)} · p99 ${fmtMs(s.p99_ms)}` : ""}
        />
        <Stat
          label="Last seen"
          value={s ? fmtAgo(s.last_seen) : "–"}
          hint={s?.operations?.length ? `${s.operations.length} operations` : ""}
        />
      </div>

      {regressions.length > 0 && (
        <div className="banner err">
          <strong className="err">Possible regression after deploy</strong>
          {regressions.slice(0, 3).map((d) => (
            <div key={d.event.time} className="help">
              <span className="mono">{d.event.title}</span> at {fmtTime(d.event.time)}:{" "}
              {(d.reasons ?? []).join(", ")} (first {Math.round(d.window_seconds / 60)} min vs the{" "}
              {Math.round(d.window_seconds / 60)} min before)
            </div>
          ))}
        </div>
      )}
      {red.error && <ErrorBox error={red.error} />}
      <div className="grid cols-3" style={{ marginBottom: 12 }}>
        <Panel
          title="Throughput"
          sub="requests/s"
          actions={<ExportLinks path={`/services/${encodeURIComponent(name)}/red`} params={{ ...r, step }} />}
        >
          {red.isPending ? (
            <Loading />
          ) : (
            <Chart
              data={redData.rate}
              series={[{ label: "req/s", fill: true }]}
              yMin={0}
              yFormat={(v) => fmtRate(v)}
              xRange={xRange}
              markers={markers}
              onSelect={onSelect}
            />
          )}
        </Panel>
        <Panel title="Error rate">
          {red.isPending ? (
            <Loading />
          ) : (
            <Chart
              data={redData.errRate}
              series={[{ label: "errors", color: "var(--err)", fill: true }]}
              yMin={0}
              yFormat={fmtPctAuto}
              xRange={xRange}
              markers={markers}
              onSelect={onSelect}
            />
          )}
        </Panel>
        <Panel title="Latency">
          {red.isPending ? (
            <Loading />
          ) : (
            <Chart
              data={redData.lat}
              series={[{ label: "p50" }, { label: "p95", color: 2 }, { label: "p99", color: 4 }]}
              yMin={0}
              yFormat={fmtMs}
              xRange={xRange}
              markers={markers}
              onSelect={onSelect}
            />
          )}
        </Panel>
      </div>

      <div className="grid cols-2" style={{ marginBottom: 12 }}>
        <Panel title="Container CPU" sub="share of the CPU limit (or host CPUs)">
          {cpu.isPending ? (
            <Loading />
          ) : cpuChart ? (
            <Chart
              data={cpuChart.data}
              series={cpuChart.series}
              yMin={0}
              yFormat={fmtPctAuto}
              xRange={xRange}
              markers={markers}
              spanGaps
            />
          ) : (
            <Empty>No container metrics for this service.</Empty>
          )}
        </Panel>
        <Panel title="Container memory">
          {mem.isPending ? (
            <Loading />
          ) : memChart ? (
            <Chart
              data={memChart.data}
              series={memChart.series}
              yMin={0}
              yFormat={fmtBytes}
              xRange={xRange}
              spanGaps
              markers={markers}
            />
          ) : (
            <Empty>No container metrics for this service.</Empty>
          )}
        </Panel>
      </div>

      <div
        className="grid stack-narrow"
        style={{ gridTemplateColumns: "minmax(0, 2fr) minmax(280px, 1fr)", marginBottom: 12 }}
      >
        <ErrorOrigins name={name} r={r} refetchInterval={refetchInterval} />
        <Panel title="Health" sub="how the score is computed">
          {health ? <HealthBreakdown h={health} /> : <Loading />}
        </Panel>
      </div>
      <div style={{ marginBottom: 12 }}>
        <ServiceDeps name={name} r={r} refetchInterval={refetchInterval} />
      </div>

      <div className="grid cols-2">
        <Panel
          title="Top errors"
          sub="warning+ log signatures"
          bodyClass=""
          actions={
            <Link
              to="/errors"
              search={(p: Record<string, unknown>) => ({ ...p, service: name })}
              className="help"
            >
              all →
            </Link>
          }
        >
          {errors.isPending ? (
            <Loading />
          ) : !errors.data?.errors.length ? (
            <Empty>No warnings or errors in this range.</Empty>
          ) : (
            <table className="data">
              <tbody>
                {errors.data.errors.map((e) => (
                  <tr key={e.fingerprint}>
                    <td className="num" style={{ width: 60 }}>
                      {fmtNum(e.count)}
                    </td>
                    <td>
                      <Link
                        to="/logs"
                        search={(p: Record<string, unknown>) => ({
                          range: p.range,
                          from: p.from,
                          to: p.to,
                          q: `service:${name} fp:${e.fingerprint}`,
                        })}
                        className="mono"
                      >
                        {e.template || "(template pending)"}
                      </Link>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </Panel>
        <Panel
          title="Recent warnings and errors"
          bodyClass=""
          actions={
            <Link
              to="/logs"
              search={(p: Record<string, unknown>) => ({
                range: p.range,
                from: p.from,
                to: p.to,
                q: `service:${name} level:>=warn`,
              })}
              className="help"
            >
              open in Logs →
            </Link>
          }
        >
          {logs.isPending ? (
            <Loading />
          ) : !logs.data?.logs.length ? (
            <Empty>Nothing at warning or above.</Empty>
          ) : (
            <table className="data log-table">
              <tbody>
                {logs.data.logs.map((l, i) => (
                  <tr key={i}>
                    <td className="time">{fmtTime(l.time, false)}</td>
                    <td>
                      <Severity text={l.severity} />
                    </td>
                    <td className="body">{l.body.split("\n")[0]}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </Panel>
      </div>

      {events.data && events.data.events.length > 0 && (
        <div style={{ marginTop: 12 }}>
          <Panel title="Events" sub="deploys and container lifecycle (dashed lines on charts)" bodyClass="">
            <table className="data">
              <tbody>
                {events.data.events.slice(0, 20).map((e, i) => (
                  <tr key={i}>
                    <td className="time mono faint nowrap">{fmtTime(e.time)}</td>
                    <td>
                      <span className="badge">{e.kind}</span>
                    </td>
                    <td>{e.title}</td>
                    <td className="nowrap">
                      <DeployVerdict check={verdicts.get(`${e.time}|${e.title}`)} />
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </Panel>
        </div>
      )}
    </Page>
  );
}

function DeployVerdict({ check }: { check?: DeployCheck }) {
  if (!check) return null;
  const title = `${Math.round(check.window_seconds / 60)} min before → after: error rate ${fmtPct(check.before.error_rate)} → ${fmtPct(check.after.error_rate)}, p95 ${fmtMs(check.before.p95_ms)} → ${fmtMs(check.after.p95_ms)}`;
  switch (check.verdict) {
    case "regression":
      return (
        <span className="badge err" title={title}>
          regression: {(check.reasons ?? []).join(", ")}
        </span>
      );
    case "ok":
      return (
        <span className="badge ok" title={title}>
          no regression
        </span>
      );
    case "pending":
      return (
        <span className="badge" title="the comparison window after the deploy hasn't finished yet">
          checking…
        </span>
      );
    default:
      return (
        <span className="badge faint" title="too few requests before or after to compare">
          not enough traffic
        </span>
      );
  }
}
