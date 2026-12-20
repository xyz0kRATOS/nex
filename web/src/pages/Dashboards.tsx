import { useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate, useParams } from "@tanstack/react-router";
import { api, buildUrl } from "../api/client";
import type {
  Dashboard,
  DashboardPanel,
  DashboardSpec,
  LogCountResult,
  MetricName,
  MetricResult,
  PanelType,
  REDPoint,
  Reducer,
  REDShow,
  ServiceSummary,
} from "../api/types";
import { Page } from "../components/Layout";
import { alignSeries, Chart } from "../components/Chart";
import { Empty, ErrorBox, Loading, Panel } from "../components/common";
import { ExportLinks } from "../components/Share";
import { useMe } from "../lib/auth";
import { fmtAgo, fmtMs, fmtNum, fmtPctAuto, fmtRate, fmtUnit } from "../lib/format";
import { useEventMarkers, useRange, useSearchParams, useSetSearch } from "../lib/hooks";
import { apiRange, resolveRange, stepFor, type TimeRange } from "../lib/time";
import {
  addPanel,
  defaultPanel,
  movePanel,
  movePanelTo,
  panelGridStyle,
  parseDashboardImport,
  reduceValues,
  removePanel,
  replacePanel,
  resizePanel,
  ROW_PX,
} from "../lib/dashboard";

// ------------------------------------------------------------------ list ---

export function DashboardsPage() {
  const me = useMe();
  const qc = useQueryClient();
  const navigate = useNavigate();
  const [name, setName] = useState("");
  const [importErr, setImportErr] = useState("");
  const fileInput = useRef<HTMLInputElement>(null);
  const list = useQuery({
    queryKey: ["dashboards"],
    queryFn: () => api.get<{ dashboards: Dashboard[] }>("/dashboards"),
  });
  const create = useMutation({
    mutationFn: (body: { name: string; spec: DashboardSpec }) => api.post<Dashboard>("/dashboards", body),
    onSuccess: (d) => {
      void qc.invalidateQueries({ queryKey: ["dashboards"] });
      void navigate({ to: "/dashboards/$id", params: { id: String(d.id) }, search: {} });
    },
  });
  const onImport = async (file: File | undefined) => {
    setImportErr("");
    if (!file) return;
    try {
      create.mutate(parseDashboardImport(await file.text()));
    } catch (e) {
      setImportErr(`Import failed: ${(e as Error).message}`);
    }
  };

  return (
    <Page title="Dashboards" noTime>
      {me.data?.email && (
        <form
          className="toolbar"
          onSubmit={(e: FormEvent) => {
            e.preventDefault();
            if (name.trim()) create.mutate({ name: name.trim(), spec: { panels: [] } });
          }}
        >
          <input
            className="input"
            placeholder="New dashboard name"
            value={name}
            onChange={(e) => setName(e.target.value)}
          />
          <button className="btn primary" type="submit" disabled={!name.trim() || create.isPending}>
            Create
          </button>
          <button className="btn" type="button" onClick={() => fileInput.current?.click()}>
            Import JSON…
          </button>
          <input
            ref={fileInput}
            type="file"
            accept="application/json,.json"
            style={{ display: "none" }}
            onChange={(e) => {
              void onImport(e.target.files?.[0]);
              e.target.value = "";
            }}
          />
        </form>
      )}
      {importErr && <ErrorBox error={importErr} />}
      {create.error && <ErrorBox error={create.error} />}
      <Panel title="Dashboards" sub="yours and shared ones" bodyClass="">
        {list.isPending ? (
          <Loading />
        ) : list.error ? (
          <ErrorBox error={list.error} />
        ) : !list.data.dashboards.length ? (
          <Empty>No dashboards yet. Create one, or import an exported JSON file.</Empty>
        ) : (
          <table className="data">
            <thead>
              <tr>
                <th>Name</th>
                <th className="num">Panels</th>
                <th>Visibility</th>
                <th>Updated</th>
              </tr>
            </thead>
            <tbody>
              {list.data.dashboards.map((d) => (
                <tr key={d.id}>
                  <td>
                    <Link to="/dashboards/$id" params={{ id: String(d.id) }} search={{}}>
                      {d.name}
                    </Link>
                  </td>
                  <td className="num">{d.spec.panels.length}</td>
                  <td>
                    {d.shared ? (
                      <span className="badge">shared</span>
                    ) : (
                      <span className="faint">private</span>
                    )}
                  </td>
                  <td className="faint">{fmtAgo(d.updated_at)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Panel>
    </Page>
  );
}

// ------------------------------------------------------------------ view ---

export function DashboardPage() {
  const { id } = useParams({ strict: false }) as { id: string };
  const me = useMe();
  const qc = useQueryClient();
  const navigate = useNavigate();
  const search = useSearchParams();
  const setSearch = useSetSearch();
  const dash = useQuery({
    queryKey: ["dashboard", id],
    queryFn: () => api.get<Dashboard>(`/dashboards/${id}`),
  });
  const [draft, setDraft] = useState<{ name: string; shared: boolean; spec: DashboardSpec } | null>(null);
  const [editing, setEditing] = useState<DashboardPanel | "new" | null>(null);
  const [dragId, setDragId] = useState<string | null>(null);
  const isAdmin = me.data?.role === "admin";
  const d = dash.data;
  const canEdit = !!d && (d.shared ? isAdmin : d.mine);

  // A dashboard's default range applies when the URL has none.
  const defaultRange = d?.spec.range;
  const hasRange = search.range !== undefined || search.from !== undefined;
  useEffect(() => {
    if (defaultRange && !hasRange) setSearch({ range: defaultRange }, true);
  }, [defaultRange, hasRange, setSearch]);

  const save = useMutation({
    mutationFn: (body: { name: string; shared: boolean; spec: DashboardSpec }) =>
      api.put<Dashboard>(`/dashboards/${id}`, body),
    onSuccess: (nd) => {
      qc.setQueryData(["dashboard", id], nd);
      void qc.invalidateQueries({ queryKey: ["dashboards"] });
      setDraft(null);
      setEditing(null);
    },
  });
  const del = useMutation({
    mutationFn: () => api.del(`/dashboards/${id}`),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ["dashboards"] });
      void navigate({ to: "/dashboards", search: {} });
    },
  });

  if (dash.isPending) return <Loading />;
  if (dash.error || !d)
    return (
      <Page title="Dashboard" noTime>
        <ErrorBox error={dash.error ?? "not found"} />
      </Page>
    );

  const spec = draft?.spec ?? d.spec;
  const setPanels = (fn: (ps: DashboardPanel[]) => DashboardPanel[]) =>
    setDraft((x) => (x ? { ...x, spec: { ...x.spec, panels: fn(x.spec.panels) } } : x));

  return (
    <Page
      title={
        <>
          <Link to="/dashboards" search={{}} className="muted">
            Dashboards
          </Link>
          <span className="faint">/</span>
          {draft ? (
            <input
              className="input"
              value={draft.name}
              onChange={(e) => setDraft({ ...draft, name: e.target.value })}
              aria-label="Dashboard name"
            />
          ) : (
            <span>{d.name}</span>
          )}
        </>
      }
      actions={
        draft ? (
          <>
            {isAdmin && (
              <label className="muted" style={{ display: "flex", gap: 6, alignItems: "center" }}>
                <input
                  type="checkbox"
                  checked={draft.shared}
                  onChange={(e) => setDraft({ ...draft, shared: e.target.checked })}
                />
                shared
              </label>
            )}
            <select
              className="select"
              title="Default time range"
              value={draft.spec.range ?? ""}
              onChange={(e) =>
                setDraft({ ...draft, spec: { ...draft.spec, range: e.target.value || undefined } })
              }
            >
              <option value="">no default range</option>
              {["15m", "1h", "6h", "24h", "7d"].map((r) => (
                <option key={r} value={r}>
                  default {r}
                </option>
              ))}
            </select>
            <button className="btn" onClick={() => setEditing("new")}>
              + Panel
            </button>
            <button className="btn primary" disabled={save.isPending} onClick={() => save.mutate(draft)}>
              Save
            </button>
            <button
              className="btn"
              onClick={() => {
                setDraft(null);
                setEditing(null);
              }}
            >
              Cancel
            </button>
          </>
        ) : (
          <>
            <a className="btn" href={buildUrl(`/dashboards/${id}`, { format: "json" })} download>
              ⤓ Export
            </a>
            {canEdit && (
              <button
                className="btn"
                onClick={() => setDraft({ name: d.name, shared: d.shared, spec: d.spec })}
              >
                ✎ Edit
              </button>
            )}
            {(d.mine || isAdmin) && (
              <button
                className="btn"
                onClick={() => {
                  if (window.confirm(`Delete dashboard "${d.name}"?`)) del.mutate();
                }}
              >
                Delete
              </button>
            )}
          </>
        )
      }
    >
      {save.error && <ErrorBox error={save.error} />}
      {del.error && <ErrorBox error={del.error} />}
      {draft && editing && (
        <PanelEditor
          key={editing === "new" ? "new" : editing.id}
          initial={editing === "new" ? { ...defaultPanel("metric"), id: "" } : editing}
          onCancel={() => setEditing(null)}
          onSave={(p) => {
            setPanels((ps) => (editing === "new" ? addPanel(ps, p) : replacePanel(ps, p)));
            setEditing(null);
          }}
        />
      )}
      {!spec.panels.length ? (
        <Empty>{draft ? "Add a panel to get started." : "This dashboard has no panels yet."}</Empty>
      ) : (
        <div className="dash-grid">
          {spec.panels.map((p) => (
            <section
              key={p.id}
              className={`panel ${dragId === p.id ? "dragging" : ""}`}
              style={panelGridStyle(p)}
              draggable={!!draft}
              onDragStart={() => setDragId(p.id)}
              onDragEnd={() => setDragId(null)}
              onDragOver={(e) => draft && e.preventDefault()}
              onDrop={() => {
                if (dragId) setPanels((ps) => movePanelTo(ps, dragId, p.id));
                setDragId(null);
              }}
            >
              <div className="panel-head">
                <span className="truncate">{p.title || autoTitle(p)}</span>
                <span style={{ marginLeft: "auto", display: "flex", gap: 4 }}>
                  {draft ? (
                    <>
                      <button
                        className="btn"
                        title="Earlier"
                        onClick={() => setPanels((ps) => movePanel(ps, p.id, -1))}
                      >
                        ◀
                      </button>
                      <button
                        className="btn"
                        title="Later"
                        onClick={() => setPanels((ps) => movePanel(ps, p.id, 1))}
                      >
                        ▶
                      </button>
                      <button
                        className="btn"
                        title="Narrower"
                        onClick={() => setPanels((ps) => resizePanel(ps, p.id, -1, 0))}
                      >
                        −
                      </button>
                      <button
                        className="btn"
                        title="Wider"
                        onClick={() => setPanels((ps) => resizePanel(ps, p.id, 1, 0))}
                      >
                        +
                      </button>
                      <button
                        className="btn"
                        title="Shorter"
                        onClick={() => setPanels((ps) => resizePanel(ps, p.id, 0, -1))}
                      >
                        ▴
                      </button>
                      <button
                        className="btn"
                        title="Taller"
                        onClick={() => setPanels((ps) => resizePanel(ps, p.id, 0, 1))}
                      >
                        ▾
                      </button>
                      <button className="btn" title="Edit panel" onClick={() => setEditing(p)}>
                        ✎
                      </button>
                      <button
                        className="btn"
                        title="Remove"
                        onClick={() => setPanels((ps) => removePanel(ps, p.id))}
                      >
                        ×
                      </button>
                    </>
                  ) : (
                    <PanelExport panel={p} />
                  )}
                </span>
              </div>
              <div className="panel-body">
                <PanelBody panel={p} />
              </div>
            </section>
          ))}
        </div>
      )}
    </Page>
  );
}

function autoTitle(p: DashboardPanel): string {
  const src = p.type === "stat" ? p.stat?.source : p.type;
  const what =
    src === "metric"
      ? `${p.metric?.name ?? "?"}${p.metric?.service ? ` · ${p.metric.service}` : ""}`
      : src === "red"
        ? `${p.red?.service ?? "?"} ${p.red?.show === "errors" ? "error rate" : (p.red?.show ?? "")}`
        : `logs: ${p.logs?.q || "all"}`;
  return p.type === "stat" ? `${what} (${p.stat?.reduce})` : what;
}

// ---------------------------------------------------------------- panels ---

interface Source {
  path: string;
  params: Record<string, string | undefined>;
}

/** The API request behind a panel (also used for its CSV/JSON export). */
function panelSource(p: DashboardPanel, range: TimeRange): Source | null {
  const r = apiRange(range);
  const src = p.type === "stat" ? p.stat?.source : p.type;
  if (src === "metric" && p.metric?.name) {
    const [f, t] = resolveRange(range);
    const labels = Object.fromEntries(
      Object.entries(p.metric.labels ?? {}).map(([k, v]) => [`label.${k}`, v]),
    );
    return {
      path: "/metrics/query",
      params: {
        ...r,
        ...labels,
        name: p.metric.name,
        service: p.metric.service || undefined,
        agg: p.metric.agg || undefined,
        group_by: p.metric.group_by || undefined,
        step: `${Math.max(10, Math.round((t - f) / 1000 / 200))}s`,
      },
    };
  }
  if (src === "red" && p.red?.service)
    return {
      path: `/services/${encodeURIComponent(p.red.service)}/red`,
      params: { ...r, step: stepFor(range), operation: p.red.operation || undefined },
    };
  if (src === "logs")
    return { path: "/logs/count", params: { ...r, step: stepFor(range), q: p.logs?.q ?? "" } };
  return null;
}

function PanelExport({ panel }: { panel: DashboardPanel }) {
  const { range } = useRange();
  const s = panelSource(panel, range);
  return s ? <ExportLinks path={s.path} params={s.params} /> : null;
}

interface PanelData {
  series: { label: string; points: [number, number][]; color?: string | number }[];
  format: (v: number) => string;
}

const fmtCount = (v: number) => fmtNum(v);
const unitFormats = new Map<string, (v: number) => string>();
function unitFormat(unit: string | undefined): (v: number) => string {
  const k = unit ?? "";
  let f = unitFormats.get(k);
  if (!f) {
    f = k === "1" ? fmtPctAuto : (v: number) => fmtUnit(v, unit);
    unitFormats.set(k, f);
  }
  return f;
}

function seriesLabel(labels: Record<string, string>): string {
  return (
    Object.entries(labels)
      .filter(([, v]) => v)
      .map(([k, v]) => (["service", "host", "container"].includes(k) ? v : `${k}=${v}`))
      .join(" · ") || "all"
  );
}

function toPanelData(p: DashboardPanel, raw: unknown): PanelData | null {
  if (!raw) return null;
  const src = p.type === "stat" ? p.stat?.source : p.type;
  if (src === "metric") {
    const m = raw as MetricResult;
    const unit = p.metric?.agg === "rate" ? "/s" : m.unit;
    return {
      series: m.series.map((s) => ({ label: seriesLabel(s.labels), points: s.points })),
      format: unitFormat(unit),
    };
  }
  if (src === "logs") {
    const c = raw as LogCountResult;
    return { series: [{ label: "records", points: c.points }], format: fmtCount };
  }
  const pts = (raw as { points: REDPoint[] }).points;
  const t = (x: REDPoint) => Date.parse(x.time) / 1000;
  switch (p.red?.show as REDShow) {
    case "errors":
      return {
        series: [
          {
            label: "error rate",
            color: "var(--err)",
            points: pts.filter((x) => x.calls).map((x) => [t(x), x.error_rate] as [number, number]),
          },
        ],
        format: fmtPctAuto,
      };
    case "latency":
      return {
        series: [
          {
            label: "p95",
            color: 2,
            points: pts.filter((x) => x.calls).map((x) => [t(x), x.p95_ms] as [number, number]),
          },
          {
            label: "p50",
            color: 0,
            points: pts.filter((x) => x.calls).map((x) => [t(x), x.p50_ms] as [number, number]),
          },
          {
            label: "p99",
            color: 4,
            points: pts.filter((x) => x.calls).map((x) => [t(x), x.p99_ms] as [number, number]),
          },
        ],
        format: fmtMs,
      };
    default:
      return {
        series: [{ label: "req/s", points: pts.map((x) => [t(x), x.rate_per_sec] as [number, number]) }],
        format: fmtRate,
      };
  }
}

function PanelBody({ panel }: { panel: DashboardPanel }) {
  const { range, setRange, refetchInterval } = useRange();
  const source = panelSource(panel, range);
  const res = useQuery({
    queryKey: ["panel", source],
    queryFn: () => api.get<unknown>(source!.path, source!.params),
    enabled: !!source,
    refetchInterval,
  });
  const data = useMemo(() => toPanelData(panel, res.data), [panel, res.data]);
  const service = panel.red?.service || panel.metric?.service || undefined;
  const markers = useEventMarkers(apiRange(range), { service, refetchInterval });
  const [fromMs, toMs] = resolveRange(range);
  const xRange = useMemo<[number, number]>(() => [fromMs / 1000, toMs / 1000], [fromMs, toMs]);
  const chart = useMemo(
    () =>
      data
        ? {
            data: alignSeries(data.series.map((s) => s.points)),
            series: data.series.map((s) => ({
              label: s.label,
              color: s.color,
              fill: data.series.length === 1,
            })),
          }
        : null,
    [data],
  );
  const onSelect = useMemo(
    () => (a: number, b: number) => setRange({ from: Math.round(a * 1000), to: Math.round(b * 1000) }),
    [setRange],
  );

  if (!source) return <Empty>Incomplete panel: edit it to pick a source.</Empty>;
  if (res.isPending) return <Loading />;
  if (res.error) return <ErrorBox error={res.error} />;
  if (!data || !chart || !data.series.length || !data.series.some((s) => s.points.length))
    return <Empty>No data in this range.</Empty>;

  if (panel.type === "stat") {
    const values =
      panel.stat?.source === "red"
        ? (data.series[0]?.points ?? []).map((x) => x[1])
        : data.series.flatMap((s) => s.points.map((x) => x[1]));
    const v = reduceValues(values, (panel.stat?.reduce ?? "avg") as Reducer);
    return (
      <div className="dash-stat" title={`${panel.stat?.reduce} over the range`}>
        {v == null ? "–" : data.format(v)}
      </div>
    );
  }
  return (
    <Chart
      data={chart.data}
      series={chart.series}
      height={Math.max(60, panel.h * ROW_PX + (panel.h - 1) * 12 - 110)}
      yMin={0}
      yFormat={data.format}
      xRange={xRange}
      markers={markers}
      onSelect={onSelect}
      spanGaps={panel.type === "metric"}
    />
  );
}

// ---------------------------------------------------------------- editor ---

function PanelEditor({
  initial,
  onSave,
  onCancel,
}: {
  initial: DashboardPanel;
  onSave: (p: DashboardPanel) => void;
  onCancel: () => void;
}) {
  const [p, setP] = useState<DashboardPanel>(initial);
  const names = useQuery({
    queryKey: ["metric-names"],
    queryFn: () => api.get<{ metrics: MetricName[] }>("/metrics"),
  });
  const { range } = useRange();
  const services = useQuery({
    queryKey: ["services", apiRange(range)],
    queryFn: () => api.get<{ services: ServiceSummary[] }>("/services", apiRange(range)),
  });
  const source = p.type === "stat" ? (p.stat?.source ?? "red") : p.type;
  const setType = (type: PanelType) => setP({ ...defaultPanel(type), id: p.id, title: p.title });
  const setSource = (s: Exclude<PanelType, "stat">) => {
    const base = defaultPanel(s);
    setP({
      ...p,
      stat: { source: s, reduce: p.stat?.reduce ?? "avg" },
      metric: base.metric,
      red: base.red,
      logs: base.logs,
    });
  };

  return (
    <Panel title={initial.id ? "Edit panel" : "Add panel"}>
      <form
        style={{ display: "grid", gridTemplateColumns: "repeat(auto-fill, minmax(200px, 1fr))", gap: 10 }}
        onSubmit={(e: FormEvent) => {
          e.preventDefault();
          onSave(p);
        }}
      >
        <div className="field">
          <label htmlFor="panel-type">Type</label>
          <select
            id="panel-type"
            className="select"
            value={p.type}
            onChange={(e) => setType(e.target.value as PanelType)}
          >
            <option value="metric">Metric chart</option>
            <option value="red">Service RED chart</option>
            <option value="logs">Log count chart</option>
            <option value="stat">Stat tile</option>
          </select>
        </div>
        <div className="field">
          <label htmlFor="panel-title">Title</label>
          <input
            id="panel-title"
            className="input"
            value={p.title}
            placeholder="(automatic)"
            onChange={(e) => setP({ ...p, title: e.target.value })}
          />
        </div>
        {p.type === "stat" && (
          <>
            <div className="field">
              <label htmlFor="panel-source">Source</label>
              <select
                id="panel-source"
                className="select"
                value={source}
                onChange={(e) => setSource(e.target.value as Exclude<PanelType, "stat">)}
              >
                <option value="metric">metric</option>
                <option value="red">service RED</option>
                <option value="logs">log count</option>
              </select>
            </div>
            <div className="field">
              <label htmlFor="panel-reduce">Reduce</label>
              <select
                id="panel-reduce"
                className="select"
                value={p.stat?.reduce ?? "avg"}
                onChange={(e) =>
                  setP({ ...p, stat: { source: p.stat?.source ?? "red", reduce: e.target.value as Reducer } })
                }
              >
                {["avg", "last", "sum", "min", "max"].map((r) => (
                  <option key={r}>{r}</option>
                ))}
              </select>
            </div>
          </>
        )}
        {source === "metric" && (
          <>
            <div className="field">
              <label htmlFor="panel-metric">Metric</label>
              <input
                id="panel-metric"
                className="input mono"
                list="dash-metric-names"
                value={p.metric?.name ?? ""}
                onChange={(e) => setP({ ...p, metric: { ...p.metric, name: e.target.value } })}
              />
              <datalist id="dash-metric-names">
                {names.data?.metrics.map((m) => (
                  <option key={m.name} value={m.name} />
                ))}
              </datalist>
            </div>
            <div className="field">
              <label htmlFor="panel-service-optional">Service (optional)</label>
              <input
                id="panel-service-optional"
                className="input"
                value={p.metric?.service ?? ""}
                onChange={(e) =>
                  setP({ ...p, metric: { name: p.metric?.name ?? "", ...p.metric, service: e.target.value } })
                }
              />
            </div>
            <div className="field">
              <label htmlFor="panel-aggregate">Aggregate</label>
              <select
                id="panel-aggregate"
                className="select"
                value={p.metric?.agg ?? "avg"}
                onChange={(e) =>
                  setP({ ...p, metric: { name: p.metric?.name ?? "", ...p.metric, agg: e.target.value } })
                }
              >
                {["avg", "max", "min", "sum", "last", "rate"].map((a) => (
                  <option key={a}>{a}</option>
                ))}
              </select>
            </div>
            <div className="field">
              <label htmlFor="panel-group-by">Group by</label>
              <select
                id="panel-group-by"
                className="select"
                value={p.metric?.group_by ?? ""}
                onChange={(e) =>
                  setP({
                    ...p,
                    metric: { name: p.metric?.name ?? "", ...p.metric, group_by: e.target.value },
                  })
                }
              >
                {["", "service", "host", "container"].map((g) => (
                  <option key={g} value={g}>
                    {g || "each series"}
                  </option>
                ))}
              </select>
            </div>
          </>
        )}
        {source === "red" && (
          <>
            <div className="field">
              <label htmlFor="panel-service">Service</label>
              <select
                id="panel-service"
                className="select"
                value={p.red?.service ?? ""}
                onChange={(e) => setP({ ...p, red: { show: "rate", ...p.red, service: e.target.value } })}
              >
                <option value="">pick a service</option>
                {services.data?.services.map((s) => (
                  <option key={s.name}>{s.name}</option>
                ))}
              </select>
            </div>
            <div className="field">
              <label htmlFor="panel-operation-optional">Operation (optional)</label>
              <input
                id="panel-operation-optional"
                className="input"
                value={p.red?.operation ?? ""}
                onChange={(e) =>
                  setP({ ...p, red: { service: "", show: "rate", ...p.red, operation: e.target.value } })
                }
              />
            </div>
            <div className="field">
              <label htmlFor="panel-show">Show</label>
              <select
                id="panel-show"
                className="select"
                value={p.red?.show ?? "rate"}
                onChange={(e) =>
                  setP({ ...p, red: { service: "", ...p.red, show: e.target.value as REDShow } })
                }
              >
                <option value="rate">request rate</option>
                <option value="errors">error rate</option>
                <option value="latency">latency</option>
              </select>
            </div>
          </>
        )}
        {source === "logs" && (
          <div className="field" style={{ gridColumn: "span 2" }}>
            <label htmlFor="panel-log-search">Log search</label>
            <input
              id="panel-log-search"
              className="input mono"
              value={p.logs?.q ?? ""}
              placeholder='service:checkout "payment declined"'
              onChange={(e) => setP({ ...p, logs: { q: e.target.value } })}
            />
          </div>
        )}
        <div className="field">
          <label htmlFor="panel-width">Width (1-12) × height (1-6)</label>
          <span style={{ display: "flex", gap: 6 }}>
            <input
              id="panel-width"
              className="input"
              type="number"
              min={1}
              max={12}
              value={p.w}
              onChange={(e) => setP({ ...p, w: Number(e.target.value) })}
            />
            <input
              className="input"
              aria-label="Height (1-6)"
              type="number"
              min={1}
              max={6}
              value={p.h}
              onChange={(e) => setP({ ...p, h: Number(e.target.value) })}
            />
          </span>
        </div>
        <div style={{ display: "flex", gap: 6, alignItems: "end" }}>
          <button className="btn primary" type="submit">
            {initial.id ? "Apply" : "Add"}
          </button>
          <button className="btn" type="button" onClick={onCancel}>
            Cancel
          </button>
        </div>
      </form>
    </Panel>
  );
}
