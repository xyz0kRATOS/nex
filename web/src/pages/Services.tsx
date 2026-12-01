import { useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { api } from "../api/client";
import type { Edge, ServiceSummary } from "../api/types";
import { Page } from "../components/Layout";
import { Empty, ErrorBox, Loading, Panel, Stat } from "../components/common";
import { apiRange } from "../lib/time";
import { errClass, fmtAgo, fmtMs, fmtNum, fmtPct, fmtRate } from "../lib/format";
import { useRange } from "../lib/hooks";
import { HealthBadge, useHealth } from "../components/Health";

type SortKey = "name" | "rate_per_sec" | "error_rate" | "p95_ms" | "last_seen";

export function ServicesPage() {
  const { range, refetchInterval } = useRange();
  const navigate = useNavigate();
  const [sort, setSort] = useState<{ key: SortKey; desc: boolean }>({ key: "error_rate", desc: true });
  const r = apiRange(range);
  const services = useQuery({
    queryKey: ["services", r],
    queryFn: () => api.get<{ services: ServiceSummary[] }>("/services", r),
    refetchInterval,
  });
  const healthQ = useHealth(range, refetchInterval);
  const health = useMemo(
    () => new Map((healthQ.data?.services ?? []).map((h) => [h.service, h])),
    [healthQ.data],
  );
  const edges = useQuery({
    queryKey: ["edges", r],
    queryFn: () => api.get<{ edges: Edge[] }>("/edges", r),
    refetchInterval,
  });

  const rows = useMemo(() => {
    const list = [...(services.data?.services ?? [])];
    list.sort((a, b) => {
      const av = a[sort.key];
      const bv = b[sort.key];
      const c = typeof av === "string" ? av.localeCompare(bv as string) : (av as number) - (bv as number);
      return sort.desc ? -c : c;
    });
    return list;
  }, [services.data, sort]);

  const totals = useMemo(() => {
    const s = services.data?.services ?? [];
    const calls = s.reduce((a, x) => a + x.calls, 0);
    const errs = s.reduce((a, x) => a + x.errors, 0);
    return {
      calls,
      errs,
      rate: s.reduce((a, x) => a + x.rate_per_sec, 0),
      active: s.filter((x) => x.calls > 0).length,
    };
  }, [services.data]);

  const th = (key: SortKey, label: string, num = true) => (
    <th
      className={`sortable ${num ? "num" : ""}`}
      onClick={() => setSort((s) => ({ key, desc: s.key === key ? !s.desc : key !== "name" }))}
    >
      {label} {sort.key === key ? (sort.desc ? "↓" : "↑") : ""}
    </th>
  );

  return (
    <Page title="Services">
      <div className="grid cols-4" style={{ marginBottom: 12 }}>
        <Stat
          label="Services"
          value={services.data?.services.length ?? "–"}
          hint={`${totals.active} serving requests`}
        />
        <Stat label="Requests" value={fmtNum(totals.calls)} hint={fmtRate(totals.rate)} />
        <Stat
          label="Error rate"
          value={totals.calls ? fmtPct(totals.errs / totals.calls) : "–"}
          cls={totals.calls ? errClass(totals.errs / totals.calls) : ""}
          hint={`${fmtNum(totals.errs)} failed requests`}
        />
        <Stat label="Dependencies" value={edges.data?.edges.length ?? "–"} hint="service-to-service edges" />
      </div>

      <Panel title="All services" sub="request stats from SERVER spans in the selected range" bodyClass="">
        {services.isPending ? (
          <Loading />
        ) : services.error ? (
          <ErrorBox error={services.error} />
        ) : rows.length === 0 ? (
          <Empty>
            No services yet. Point an OpenTelemetry SDK or the nex agent at this server (see
            docs/instrumentation.md).
          </Empty>
        ) : (
          <table className="data">
            <thead>
              <tr>
                {th("name", "Service", false)}
                <th title="Current health (last 15 minutes); hover a score for the reasons">Health</th>
                {th("rate_per_sec", "Throughput")}
                {th("error_rate", "Error rate")}
                <th className="num">p50</th>
                {th("p95_ms", "p95")}
                <th className="num">p99</th>
                {th("last_seen", "Last seen")}
              </tr>
            </thead>
            <tbody>
              {rows.map((s) => (
                <tr
                  key={s.name}
                  className="clickable"
                  onClick={() =>
                    void navigate({
                      to: "/services/$name",
                      params: { name: s.name },
                      search: (p: Record<string, unknown>) => ({ range: p.range, from: p.from, to: p.to }),
                    })
                  }
                >
                  <td>
                    <span className="mono">{s.name}</span>
                    {s.namespace && <span className="faint"> · {s.namespace}</span>}
                  </td>
                  <td>
                    <HealthBadge h={health.get(s.name)} />
                  </td>
                  <td className="num">
                    {s.calls ? fmtRate(s.rate_per_sec) : <span className="faint">–</span>}
                  </td>
                  <td className={`num ${errClass(s.error_rate)}`}>{s.calls ? fmtPct(s.error_rate) : "–"}</td>
                  <td className="num">{s.calls ? fmtMs(s.p50_ms) : "–"}</td>
                  <td className="num">{s.calls ? fmtMs(s.p95_ms) : "–"}</td>
                  <td className="num">{s.calls ? fmtMs(s.p99_ms) : "–"}</td>
                  <td className="num faint">{fmtAgo(s.last_seen)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Panel>

      {edges.data && edges.data.edges.length > 0 && (
        <div style={{ marginTop: 12 }}>
          <Panel
            title="Dependencies"
            sub="calls between services, measured by the caller; click one for its history (or see the service map)"
            bodyClass=""
          >
            <table className="data">
              <thead>
                <tr>
                  <th>Caller</th>
                  <th>Callee</th>
                  <th className="num">Calls</th>
                  <th className="num">Error rate</th>
                  <th className="num">p50</th>
                  <th className="num">p95</th>
                  <th className="num">p99</th>
                </tr>
              </thead>
              <tbody>
                {edges.data.edges.map((e) => (
                  <tr
                    key={e.parent + "→" + e.child}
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
                    <td className="mono">{e.parent}</td>
                    <td className="mono">→ {e.child}</td>
                    <td className="num">{fmtNum(e.calls)}</td>
                    <td className={`num ${errClass(e.error_rate)}`}>{fmtPct(e.error_rate)}</td>
                    <td className="num">{fmtMs(e.p50_ms)}</td>
                    <td className="num">{fmtMs(e.p95_ms)}</td>
                    <td className="num">{fmtMs(e.p99_ms)}</td>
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
