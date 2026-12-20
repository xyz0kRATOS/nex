import { useMemo, useState, type FormEvent } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate, useParams } from "@tanstack/react-router";
import { api } from "../api/client";
import type { ServiceSummary, SLO, SLOStatus } from "../api/types";
import { Page } from "../components/Layout";
import { Chart } from "../components/Chart";
import { Empty, ErrorBox, Loading, Panel, Stat } from "../components/common";
import { useMe } from "../lib/auth";
import { fmtNum, fmtPctAuto } from "../lib/format";
import { useEventMarkers } from "../lib/hooks";

const fmtTarget = (t: number) => `${+(t * 100).toFixed(4)}%`;
const fmtBurn = (b: number) => (b >= 10 ? b.toFixed(0) : b.toFixed(2)) + "×";

function stateClass(s: SLOStatus["state"]): string {
  return s === "exhausted" ? "err" : s === "warning" ? "warn" : s === "ok" ? "ok" : "faint";
}

function burnClass(b: number, window: "1h" | "6h" | "24h"): string {
  // Classic multi-window thresholds: 14.4× over 1h, 6× over 6h, 3× over 24h.
  const fast = { "1h": 14.4, "6h": 6, "24h": 3 }[window];
  return b >= fast ? "err" : b > 1 ? "warn" : "";
}

function BudgetBar({ remaining }: { remaining: number }) {
  const pct = Math.max(0, Math.min(1, remaining));
  const color = remaining <= 0 ? "var(--err)" : remaining < 0.25 ? "var(--warn)" : "var(--ok)";
  return (
    <span className="budget-bar" title={`${fmtPctAuto(remaining)} of the error budget left`}>
      <span style={{ width: `${pct * 100}%`, background: color }} />
    </span>
  );
}

function describe(s: SLO): string {
  const subject = s.operation ? `${s.service} ${s.operation}` : s.service;
  return s.kind === "latency"
    ? `${subject}: ${fmtTarget(s.target)} of requests ≤ ${s.threshold_ms}ms over ${s.window_days}d`
    : `${subject}: ${fmtTarget(s.target)} of requests succeed over ${s.window_days}d`;
}

export function SLOsPage() {
  const me = useMe();
  const isAdmin = me.data?.role === "admin";
  const [adding, setAdding] = useState(false);
  const slos = useQuery({
    queryKey: ["slos"],
    queryFn: () => api.get<{ slos: SLO[] }>("/slos"),
    refetchInterval: 60_000,
  });

  return (
    <Page
      title="SLOs"
      noTime
      actions={
        isAdmin && (
          <button className="btn" onClick={() => setAdding(!adding)}>
            + New SLO
          </button>
        )
      }
    >
      {adding && <SLOForm onDone={() => setAdding(false)} />}
      <Panel
        title="Service level objectives"
        sub="rolling windows, evaluated from per-minute RED rollups"
        bodyClass=""
      >
        {slos.isPending ? (
          <Loading />
        ) : slos.error ? (
          <ErrorBox error={slos.error} />
        ) : !slos.data.slos.length ? (
          <Empty>
            No SLOs yet.
            {isAdmin ? " Add one for a service: availability (non-error requests) or latency." : ""}
          </Empty>
        ) : (
          <table className="data">
            <thead>
              <tr>
                <th>SLO</th>
                <th className="num">Target</th>
                <th className="num">SLI</th>
                <th>Error budget left</th>
                <th className="num">Burn 1h</th>
                <th className="num">6h</th>
                <th className="num">24h</th>
                <th>State</th>
              </tr>
            </thead>
            <tbody>
              {slos.data.slos.map((s) => (
                <tr key={s.id}>
                  <td>
                    <Link to="/slos/$id" params={{ id: String(s.id) }} search={{}}>
                      {s.name}
                    </Link>
                    <div className="help">{describe(s)}</div>
                  </td>
                  <td className="num">{fmtTarget(s.target)}</td>
                  <td className="num">{s.status.sli == null ? "–" : fmtTarget(s.status.sli)}</td>
                  <td>
                    <span style={{ display: "flex", gap: 8, alignItems: "center" }}>
                      <BudgetBar remaining={s.status.budget_remaining} />
                      <span className={stateClass(s.status.state)}>
                        {fmtPctAuto(s.status.budget_remaining)}
                      </span>
                    </span>
                  </td>
                  {(["1h", "6h", "24h"] as const).map((w) => (
                    <td key={w} className={`num ${burnClass(s.status.burn_rates[w], w)}`}>
                      {fmtBurn(s.status.burn_rates[w])}
                    </td>
                  ))}
                  <td>
                    <span className={`badge ${stateClass(s.status.state)}`}>
                      {s.status.state.replace("_", " ")}
                    </span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Panel>
      <p className="help" style={{ marginTop: 12 }}>
        A burn rate of 1× spends the error budget exactly over the SLO window; 14.4× over the last hour means
        2% of a 30-day budget went in that hour. See docs/slo.md.
      </p>
    </Page>
  );
}

function SLOForm({ initial, onDone }: { initial?: SLO; onDone: () => void }) {
  const qc = useQueryClient();
  const services = useQuery({
    queryKey: ["services", { from: "now-24h", to: "now" }],
    queryFn: () => api.get<{ services: ServiceSummary[] }>("/services", { from: "now-24h", to: "now" }),
  });
  const [f, setF] = useState({
    name: initial?.name ?? "",
    service: initial?.service ?? "",
    operation: initial?.operation ?? "",
    kind: initial?.kind ?? "availability",
    target: initial ? String(+(initial.target * 100).toFixed(4)) : "99.9",
    threshold_ms: initial?.threshold_ms ? String(initial.threshold_ms) : "500",
    window_days: initial?.window_days ?? 30,
  });
  const save = useMutation({
    mutationFn: () => {
      const body = {
        name: f.name,
        service: f.service,
        operation: f.operation,
        kind: f.kind,
        target: Number(f.target) / 100,
        threshold_ms: f.kind === "latency" ? Number(f.threshold_ms) : 0,
        window_days: f.window_days,
      };
      return initial ? api.put<SLO>(`/slos/${initial.id}`, body) : api.post<SLO>("/slos", body);
    },
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ["slos"] });
      void qc.invalidateQueries({ queryKey: ["slo"] });
      onDone();
    },
  });
  const ops = services.data?.services.find((s) => s.name === f.service)?.operations ?? [];

  return (
    <Panel title={initial ? "Edit SLO" : "New SLO"}>
      <form
        style={{ display: "grid", gridTemplateColumns: "repeat(auto-fill, minmax(180px, 1fr))", gap: 10 }}
        onSubmit={(e: FormEvent) => {
          e.preventDefault();
          save.mutate();
        }}
      >
        <div className="field">
          <label htmlFor="slo-service">Service</label>
          <select
            id="slo-service"
            className="select"
            value={f.service}
            onChange={(e) => setF({ ...f, service: e.target.value })}
          >
            <option value="">pick a service</option>
            {services.data?.services.map((s) => (
              <option key={s.name}>{s.name}</option>
            ))}
          </select>
        </div>
        <div className="field">
          <label htmlFor="slo-operation-optional">Operation (optional)</label>
          <input
            id="slo-operation-optional"
            className="input"
            list="slo-ops"
            value={f.operation}
            onChange={(e) => setF({ ...f, operation: e.target.value })}
          />
          <datalist id="slo-ops">
            {ops.map((o) => (
              <option key={o} value={o} />
            ))}
          </datalist>
        </div>
        <div className="field">
          <label htmlFor="slo-kind">Kind</label>
          <select
            id="slo-kind"
            className="select"
            value={f.kind}
            onChange={(e) => setF({ ...f, kind: e.target.value as SLO["kind"] })}
          >
            <option value="availability">availability (non-error requests)</option>
            <option value="latency">latency (requests under a threshold)</option>
          </select>
        </div>
        <div className="field">
          <label htmlFor="slo-target">Target %</label>
          <input
            id="slo-target"
            className="input"
            inputMode="decimal"
            value={f.target}
            onChange={(e) => setF({ ...f, target: e.target.value })}
          />
        </div>
        {f.kind === "latency" && (
          <div className="field">
            <label htmlFor="slo-threshold-ms">Threshold (ms)</label>
            <input
              id="slo-threshold-ms"
              className="input"
              inputMode="decimal"
              value={f.threshold_ms}
              onChange={(e) => setF({ ...f, threshold_ms: e.target.value })}
            />
          </div>
        )}
        <div className="field">
          <label htmlFor="slo-window">Window</label>
          <select
            id="slo-window"
            className="select"
            value={f.window_days}
            onChange={(e) => setF({ ...f, window_days: Number(e.target.value) })}
          >
            {[7, 28, 30].map((d) => (
              <option key={d} value={d}>
                rolling {d} days
              </option>
            ))}
          </select>
        </div>
        <div className="field">
          <label htmlFor="slo-name-optional">Name (optional)</label>
          <input
            id="slo-name-optional"
            className="input"
            value={f.name}
            onChange={(e) => setF({ ...f, name: e.target.value })}
          />
        </div>
        <div style={{ display: "flex", gap: 6, alignItems: "end" }}>
          <button className="btn primary" type="submit" disabled={!f.service || save.isPending}>
            Save
          </button>
          <button className="btn" type="button" onClick={onDone}>
            Cancel
          </button>
        </div>
      </form>
      {save.error && <ErrorBox error={save.error} />}
    </Panel>
  );
}

export function SLOPage() {
  const { id } = useParams({ strict: false }) as { id: string };
  const me = useMe();
  const qc = useQueryClient();
  const navigate = useNavigate();
  const [editing, setEditing] = useState(false);
  const isAdmin = me.data?.role === "admin";
  const slo = useQuery({
    queryKey: ["slo", id],
    queryFn: () => api.get<SLO>(`/slos/${id}`),
    refetchInterval: 60_000,
  });
  const del = useMutation({
    mutationFn: () => api.del(`/slos/${id}`),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ["slos"] });
      void navigate({ to: "/slos", search: {} });
    },
  });
  const s = slo.data;
  const r = useMemo(
    () => ({
      from: s ? String(Date.parse(s.status.from)) : "now-30d",
      to: s ? String(Date.parse(s.status.to)) : "now",
    }),
    [s],
  );
  const markers = useEventMarkers(r, { service: s?.service });
  const chart = useMemo(() => {
    const bd = s?.burndown ?? [];
    return {
      data: [bd.map((p) => p[0]), bd.map((p) => p[1])] as [number[], ...(number | null)[][]],
      xRange: s
        ? ([Date.parse(s.status.from) / 1000, Date.parse(s.status.to) / 1000] as [number, number])
        : undefined,
    };
  }, [s]);

  if (slo.isPending) return <Loading />;
  if (slo.error || !s)
    return (
      <Page title="SLO" noTime>
        <ErrorBox error={slo.error ?? "not found"} />
      </Page>
    );
  const st = s.status;
  return (
    <Page
      noTime
      title={
        <>
          <Link to="/slos" search={{}} className="muted">
            SLOs
          </Link>
          <span className="faint">/</span>
          <span>{s.name}</span>
        </>
      }
      actions={
        isAdmin && (
          <>
            <button className="btn" onClick={() => setEditing(!editing)}>
              ✎ Edit
            </button>
            <button
              className="btn"
              onClick={() => {
                if (window.confirm(`Delete SLO "${s.name}"?`)) del.mutate();
              }}
            >
              Delete
            </button>
          </>
        )
      }
    >
      {editing && <SLOForm initial={s} onDone={() => setEditing(false)} />}
      {del.error && <ErrorBox error={del.error} />}
      <p className="help" style={{ marginTop: 0 }}>
        {describe(s)} ·{" "}
        <Link to="/services/$name" params={{ name: s.service }} search={{ range: `${s.window_days}d` }}>
          service →
        </Link>
      </p>
      <div className="grid cols-4" style={{ marginBottom: 12 }}>
        <Stat
          label="SLI"
          value={st.sli == null ? "–" : fmtTarget(st.sli)}
          hint={`target ${fmtTarget(s.target)} · ${fmtNum(st.total)} requests`}
          cls={stateClass(st.state)}
        />
        <Stat
          label="Error budget left"
          value={fmtPctAuto(st.budget_remaining)}
          hint={`budget: ${fmtPctAuto(st.error_budget)} of requests (${fmtNum(st.error_budget * st.total)} so far)`}
          cls={stateClass(st.state)}
        />
        <Stat
          label="Burn rate 1h / 6h"
          value={`${fmtBurn(st.burn_rates["1h"])} / ${fmtBurn(st.burn_rates["6h"])}`}
          hint="1× spends the budget exactly over the window"
          cls={burnClass(st.burn_rates["1h"], "1h")}
        />
        <Stat
          label="Burn rate 24h"
          value={fmtBurn(st.burn_rates["24h"])}
          hint={`state: ${st.state.replace("_", " ")}`}
        />
      </div>
      <Panel title="Error budget burn-down" sub={`rolling ${s.window_days} days; dashed lines are deploys`}>
        {!s.burndown?.length ? (
          <Empty>No requests in the window yet.</Empty>
        ) : (
          <Chart
            data={chart.data}
            series={[
              {
                label: "budget left",
                fill: true,
                color: st.budget_remaining > 0 ? "var(--ok)" : "var(--err)",
              },
            ]}
            height={260}
            yFormat={fmtPctAuto}
            xRange={chart.xRange}
            markers={markers}
          />
        )}
      </Panel>
    </Page>
  );
}
