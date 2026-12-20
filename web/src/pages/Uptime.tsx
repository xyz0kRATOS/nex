import { useMemo, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "../api/client";
import type { AlertChannel, UptimeCheck, UptimePoint, UptimeResult } from "../api/types";
import { Page } from "../components/Layout";
import { Empty, ErrorBox, Loading, Panel, Stat } from "../components/common";
import { Chart, type ChartSeries } from "../components/Chart";
import { CheckEditor, useAction, useIsAdmin } from "../components/AlertForms";
import { StateBadge } from "./Alerts";
import { fmtUptime, uptimeClass } from "../lib/alerts";
import { fmtAgo, fmtMs, fmtPctAuto, fmtTime } from "../lib/format";
import { useRange, useSearchParams, useSetSearch } from "../lib/hooks";
import { apiRange, resolveRange } from "../lib/time";

const LATENCY_SERIES: ChartSeries[] = [{ label: "latency", color: 0 }];
const UP_SERIES: ChartSeries[] = [{ label: "up", color: "var(--ok)", fill: true }];

function statusBadge(c: UptimeCheck) {
  if (!c.enabled) return <span className="badge">PAUSED</span>;
  return <StateBadge state={c.status} severity={c.severity} />;
}

export function UptimePage() {
  const admin = useIsAdmin();
  const search = useSearchParams();
  const setSearch = useSetSearch();
  const selected = Number(search.check) || 0;
  const [editing, setEditing] = useState<UptimeCheck | "new" | null>(null);
  const checks = useQuery({
    queryKey: ["uptime", "checks"],
    queryFn: () => api.get<{ checks: UptimeCheck[] }>("/uptime/checks"),
    refetchInterval: 30_000,
  });
  const channels = useQuery({
    queryKey: ["alerts", "channels"],
    queryFn: () => api.get<{ channels: AlertChannel[] }>("/alerts/channels"),
    enabled: admin,
  });
  const list = checks.data?.checks ?? [];
  const current = list.find((c) => c.id === selected);
  const down = list.filter((c) => c.enabled && c.status === "down").length;

  return (
    <Page title="Uptime">
      {editing ? (
        <CheckEditor
          key={editing === "new" ? "new" : editing.id}
          check={editing === "new" ? undefined : editing}
          channels={channels.data?.channels ?? []}
          onDone={() => setEditing(null)}
        />
      ) : (
        <div className="toolbar">
          {admin && (
            <button className="btn primary" onClick={() => setEditing("new")}>
              New check
            </button>
          )}
          <span className="help">
            HTTP(S) and TCP checks run from the nex server. A check alerts after its consecutive-failure
            threshold and again when it recovers; HTTPS checks can warn before the certificate expires.
          </span>
        </div>
      )}
      {list.length > 0 && (
        <div className="grid cols-3" style={{ marginBottom: 12 }}>
          <Stat label="Checks" value={list.length} />
          <Stat label="Down" value={down} cls={down ? "err" : "ok"} />
          <Stat
            label="Certificates expiring"
            value={list.filter((c) => c.cert_alert).length}
            cls={list.some((c) => c.cert_alert) ? "warn" : "ok"}
          />
        </div>
      )}
      <Panel title="Checks" bodyClass="">
        {checks.isPending ? (
          <Loading />
        ) : checks.error ? (
          <ErrorBox error={checks.error} />
        ) : !list.length ? (
          <Empty>No uptime checks yet.</Empty>
        ) : (
          <table className="data">
            <thead>
              <tr>
                <th>Status</th>
                <th>Check</th>
                <th className="num">Uptime 24h</th>
                <th className="num">Uptime 7d</th>
                <th className="num">Avg latency</th>
                <th className="num">Certificate</th>
                <th className="num">Checked</th>
              </tr>
            </thead>
            <tbody>
              {list.map((c) => (
                <tr
                  key={c.id}
                  className={`clickable ${c.id === selected ? "selected" : ""}`}
                  onClick={() => setSearch({ check: c.id === selected ? undefined : c.id })}
                >
                  <td>{statusBadge(c)}</td>
                  <td>
                    {c.name}
                    <div className="help mono truncate">{c.target}</div>
                  </td>
                  <td className={`num ${uptimeClass(c.uptime_24h)}`}>{fmtUptime(c.uptime_24h)}</td>
                  <td className={`num ${uptimeClass(c.uptime_7d)}`}>{fmtUptime(c.uptime_7d)}</td>
                  <td className="num">{c.avg_latency_ms_24h ? fmtMs(c.avg_latency_ms_24h) : "–"}</td>
                  <td className={`num ${c.cert_alert ? "warn" : "faint"}`}>
                    {c.cert_days_left != null ? `${c.cert_days_left}d` : "–"}
                  </td>
                  <td className="num faint nowrap">{c.last_check ? fmtAgo(c.last_check) : "never"}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Panel>
      {current && (
        <CheckDetail
          check={current}
          admin={admin}
          onEdit={() => setEditing(current)}
          onDeleted={() => setSearch({ check: undefined })}
        />
      )}
    </Page>
  );
}

function CheckDetail({
  check,
  admin,
  onEdit,
  onDeleted,
}: {
  check: UptimeCheck;
  admin: boolean;
  onEdit: () => void;
  onDeleted: () => void;
}) {
  const { range, refetchInterval } = useRange();
  const qc = useQueryClient();
  const del = useAction();
  const r = apiRange(range);
  const hist = useQuery({
    queryKey: ["uptime", "results", check.id, r],
    queryFn: () =>
      api.get<{ points: UptimePoint[]; failures: UptimeResult[] }>(`/uptime/checks/${check.id}/results`, r),
    refetchInterval: refetchInterval || 30_000,
  });
  const xRange = useMemo(() => {
    const [f, t] = resolveRange(range);
    return [f / 1000, t / 1000] as [number, number];
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [range, hist.dataUpdatedAt]);
  const data = useMemo(() => {
    const pts = hist.data?.points ?? [];
    const xs = pts.map((p) => Date.parse(p.time) / 1000);
    return {
      latency: [xs, pts.map((p) => p.latency_ms)] as [number[], (number | null)[]],
      up: [xs, pts.map((p) => p.up)] as [number[], (number | null)[]],
    };
  }, [hist.data]);

  const remove = () => {
    if (!window.confirm(`Delete check “${check.name}” and its history?`)) return;
    void del.run(async () => {
      await api.del(`/uptime/checks/${check.id}`);
      await qc.invalidateQueries({ queryKey: ["uptime"] });
      onDeleted();
    });
  };

  return (
    <>
      <div style={{ height: 12 }} />
      <Panel
        title={check.name}
        sub={`${check.type.toUpperCase()} ${check.target} · every ${check.interval}`}
        actions={
          admin && (
            <>
              <button className="btn" onClick={onEdit}>
                Edit
              </button>
              <button className="btn" onClick={remove} disabled={del.busy}>
                Delete
              </button>
            </>
          )
        }
      >
        {del.error && <div className="error-box">{del.error}</div>}
        {check.last_error && (
          <p className="err">
            Last error: {check.last_error}
            {check.consecutive_failures > 0 && ` (${check.consecutive_failures} in a row)`}
          </p>
        )}
        {hist.isPending ? (
          <Loading />
        ) : hist.error ? (
          <ErrorBox error={hist.error} />
        ) : !hist.data.points.length ? (
          <Empty>No results in this range yet.</Empty>
        ) : (
          <div className="grid cols-2">
            <div>
              <div className="help">Latency (successful checks)</div>
              <Chart data={data.latency} series={LATENCY_SERIES} yFormat={fmtMs} yMin={0} xRange={xRange} />
            </div>
            <div>
              <div className="help">Availability</div>
              <Chart data={data.up} series={UP_SERIES} yFormat={fmtPctAuto} yMin={0} xRange={xRange} />
            </div>
          </div>
        )}
      </Panel>
      {!!hist.data?.failures.length && (
        <>
          <div style={{ height: 12 }} />
          <Panel title="Recent failures" bodyClass="">
            <table className="data">
              <thead>
                <tr>
                  <th className="num">Time</th>
                  <th className="num">Status</th>
                  <th>Error</th>
                  <th className="num">Took</th>
                </tr>
              </thead>
              <tbody>
                {hist.data.failures.map((f) => (
                  <tr key={f.time}>
                    <td className="num faint nowrap">{fmtTime(f.time).slice(0, 19)}</td>
                    <td className="num">{f.status || "–"}</td>
                    <td className="muted">{f.error}</td>
                    <td className="num">{fmtMs(f.latency_ms)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </Panel>
        </>
      )}
    </>
  );
}
