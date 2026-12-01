import { useMemo } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { api } from "../api/client";
import type { MetricResult } from "../api/types";
import { Page } from "../components/Layout";
import { alignSeries, Chart } from "../components/Chart";
import { Empty, Loading, Panel } from "../components/common";
import { apiRange, resolveRange } from "../lib/time";
import { fmtBytes, fmtDuration, fmtPct } from "../lib/format";
import { useRange } from "../lib/hooks";

function last(points: [number, number][]): number | undefined {
  return points.length ? points[points.length - 1]?.[1] : undefined;
}

function useMetric(name: string, params: Record<string, string>, key: string) {
  const { range, refetchInterval } = useRange();
  const r = apiRange(range);
  return useQuery({
    queryKey: ["metric", key, name, params, r],
    queryFn: () => api.get<MetricResult>("/metrics/query", { ...r, name, ...params }),
    refetchInterval,
  });
}

/** Series that stopped reporting this long before the range end are ignored. */
const STALE_SECS = 180;

/**
 * Map of group label -> latest value, skipping series with no recent point
 * (stopped containers, metrics an agent no longer sends).
 */
function latestBy(m: MetricResult | undefined, label: string, endSec: number): Map<string, number> {
  const out = new Map<string, number>();
  for (const s of m?.series ?? []) {
    const lastPoint = s.points[s.points.length - 1];
    if (!lastPoint || lastPoint[0] < endSec - STALE_SECS - (m?.step_seconds ?? 0)) continue;
    const v = last(s.points);
    if (v !== undefined) out.set(s.labels[label] ?? "?", v);
  }
  return out;
}

function Bar({ ratio }: { ratio: number | undefined }) {
  if (ratio === undefined) return <span className="faint">–</span>;
  const cls = ratio > 0.9 ? "var(--err)" : ratio > 0.75 ? "var(--warn)" : "var(--ok)";
  return (
    <span
      style={{
        display: "inline-flex",
        alignItems: "center",
        gap: 8,
        justifyContent: "flex-end",
        width: "100%",
      }}
    >
      <span
        style={{ width: 70, height: 6, background: "var(--bg-hover)", borderRadius: 3, overflow: "hidden" }}
      >
        <span
          style={{
            display: "block",
            width: `${Math.min(100, ratio * 100)}%`,
            height: "100%",
            background: cls,
          }}
        />
      </span>
      <span style={{ width: 48 }}>{fmtPct(ratio, 0)}</span>
    </span>
  );
}

export function InfraPage() {
  const { range } = useRange();
  const [fromMs, toMs] = resolveRange(range);
  const xRange = useMemo<[number, number]>(() => [fromMs / 1000, toMs / 1000], [fromMs, toMs]);

  const idle = useMetric(
    "system.cpu.utilization",
    { agg: "avg", group_by: "host", "label.cpu.mode": "idle" },
    "host-idle",
  );
  const memUtil = useMetric("system.memory.utilization", { agg: "avg", group_by: "host" }, "host-mem");
  const memLimit = useMetric("system.memory.limit", { agg: "last", group_by: "host" }, "host-memlimit");
  const uptime = useMetric("system.uptime", { agg: "last", group_by: "host" }, "host-uptime");
  const disk = useMetric("system.filesystem.utilization", { agg: "max", group_by: "host" }, "host-disk");
  const cCpu = useMetric("container.cpu.utilization", { agg: "avg", group_by: "container" }, "c-cpu");
  const cMem = useMetric("container.memory.usage", { agg: "last", group_by: "container,service" }, "c-mem");
  const cMemUtil = useMetric(
    "container.memory.utilization",
    { agg: "last", group_by: "container" },
    "c-memutil",
  );
  const cRestarts = useMetric("container.restarts", { agg: "last", group_by: "container" }, "c-restarts");

  const hostCpuChart = useMemo(() => {
    const s = idle.data?.series ?? [];
    return {
      data: alignSeries(s.map((x) => x.points.map(([t, v]) => [t, Math.max(0, 1 - v)] as [number, number]))),
      series: s.map((x) => ({ label: x.labels.host ?? "?" })),
    };
  }, [idle.data]);
  const hostMemChart = useMemo(() => {
    const s = memUtil.data?.series ?? [];
    return {
      data: alignSeries(s.map((x) => x.points)),
      series: s.map((x) => ({ label: x.labels.host ?? "?" })),
    };
  }, [memUtil.data]);

  const hosts = useMemo(() => {
    const end = toMs / 1000;
    const cpu = latestBy(idle.data, "host", end);
    const mem = latestBy(memUtil.data, "host", end);
    const lim = latestBy(memLimit.data, "host", end);
    const up = latestBy(uptime.data, "host", end);
    const dk = latestBy(disk.data, "host", end);
    const names = new Set([...cpu.keys(), ...mem.keys()]);
    return [...names].sort().map((h) => ({
      host: h,
      cpu: cpu.has(h) ? Math.max(0, 1 - (cpu.get(h) ?? 1)) : undefined,
      mem: mem.get(h),
      memTotal: lim.get(h),
      disk: dk.get(h),
      uptime: up.get(h),
    }));
  }, [idle.data, memUtil.data, memLimit.data, uptime.data, disk.data, toMs]);

  const containers = useMemo(() => {
    const end = toMs / 1000;
    const cpu = latestBy(cCpu.data, "container", end);
    const mem = latestBy(cMem.data, "container", end);
    const mu = latestBy(cMemUtil.data, "container", end);
    const rs = latestBy(cRestarts.data, "container", end);
    const svc = new Map<string, string>();
    for (const s of cMem.data?.series ?? []) svc.set(s.labels.container ?? "?", s.labels.service ?? "");
    const names = new Set([...cpu.keys(), ...mem.keys()]);
    return [...names].sort().map((c) => ({
      name: c,
      cpu: cpu.get(c),
      mem: mem.get(c),
      memUtil: mu.get(c),
      restarts: rs.get(c),
      service: svc.get(c),
    }));
  }, [cCpu.data, cMem.data, cMemUtil.data, cRestarts.data, toMs]);

  return (
    <Page title="Infrastructure">
      <div className="grid cols-2" style={{ marginBottom: 12 }}>
        <Panel title="Host CPU" sub="busy share of all cores">
          {idle.isPending ? (
            <Loading />
          ) : hostCpuChart.series.length ? (
            <Chart
              data={hostCpuChart.data}
              series={hostCpuChart.series}
              yMin={0}
              yFormat={(v) => fmtPct(v, 0)}
              xRange={xRange}
              spanGaps
            />
          ) : (
            <Empty>No host metrics yet. Run nex-agent with the host collector.</Empty>
          )}
        </Panel>
        <Panel title="Host memory" sub="used share">
          {memUtil.isPending ? (
            <Loading />
          ) : hostMemChart.series.length ? (
            <Chart
              data={hostMemChart.data}
              series={hostMemChart.series}
              yMin={0}
              yFormat={(v) => fmtPct(v, 0)}
              xRange={xRange}
              spanGaps
            />
          ) : (
            <Empty>No host metrics yet.</Empty>
          )}
        </Panel>
      </div>

      <div style={{ marginBottom: 12 }}>
        <Panel title="Hosts" sub="latest values" bodyClass="">
          {!hosts.length ? (
            <Empty>No hosts reporting.</Empty>
          ) : (
            <table className="data">
              <thead>
                <tr>
                  <th>Host</th>
                  <th className="num">CPU</th>
                  <th className="num">Memory</th>
                  <th className="num">Memory total</th>
                  <th className="num">Fullest disk</th>
                  <th className="num">Uptime</th>
                </tr>
              </thead>
              <tbody>
                {hosts.map((h) => (
                  <tr key={h.host}>
                    <td className="mono">{h.host}</td>
                    <td className="num">
                      <Bar ratio={h.cpu} />
                    </td>
                    <td className="num">
                      <Bar ratio={h.mem} />
                    </td>
                    <td className="num">{fmtBytes(h.memTotal)}</td>
                    <td className="num">
                      <Bar ratio={h.disk} />
                    </td>
                    <td className="num faint">
                      {h.uptime !== undefined ? fmtDuration(h.uptime * 1000) : "–"}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </Panel>
      </div>

      <Panel
        title="Containers"
        sub="latest values; CPU is the share of the container's limit (or of the host)"
        bodyClass=""
      >
        {cMem.isPending ? (
          <Loading />
        ) : !containers.length ? (
          <Empty>
            No containers reporting. The agent's Docker collector needs access to the Docker socket.
          </Empty>
        ) : (
          <table className="data">
            <thead>
              <tr>
                <th>Container</th>
                <th>Service</th>
                <th className="num">CPU</th>
                <th className="num">Memory</th>
                <th className="num">of limit</th>
                <th className="num">Restarts</th>
              </tr>
            </thead>
            <tbody>
              {containers.map((c) => (
                <tr key={c.name}>
                  <td className="mono">{c.name}</td>
                  <td>
                    {c.service ? (
                      <Link
                        to="/services/$name"
                        params={{ name: c.service }}
                        search={(p: Record<string, unknown>) => ({ range: p.range, from: p.from, to: p.to })}
                        className="mono"
                      >
                        {c.service}
                      </Link>
                    ) : (
                      "–"
                    )}
                  </td>
                  <td className="num">
                    <Bar ratio={c.cpu} />
                  </td>
                  <td className="num">{fmtBytes(c.mem)}</td>
                  <td className="num">
                    {c.memUtil !== undefined ? fmtPct(c.memUtil, 0) : <span className="faint">no limit</span>}
                  </td>
                  <td className={`num ${c.restarts ? "warn" : "faint"}`}>{c.restarts ?? "–"}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Panel>
    </Page>
  );
}
