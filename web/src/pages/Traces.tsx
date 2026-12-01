import { useMemo, useState, type FormEvent } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link, useNavigate, useParams } from "@tanstack/react-router";
import { api } from "../api/client";
import type { ServiceSummary, Span, TraceDetail, TraceSummary } from "../api/types";
import { Page } from "../components/Layout";
import { Empty, ErrorBox, Loading, Panel, Severity } from "../components/common";
import { apiRange } from "../lib/time";
import { fmtMs, fmtTime } from "../lib/format";
import { useRange, useSearchParams, useSetSearch } from "../lib/hooks";
import { paletteColor } from "../components/Chart";

export function TracesPage() {
  const { range, refetchInterval } = useRange();
  const search = useSearchParams();
  const setSearch = useSetSearch();
  const navigate = useNavigate();
  const str = (k: string) => (typeof search[k] === "string" ? (search[k] as string) : "");
  const [minDur, setMinDur] = useState(str("min_duration"));
  const r = apiRange(range);
  const params = {
    service: str("service"),
    min_duration: str("min_duration"),
    errors: search.errors ? "true" : "",
  };
  const traces = useQuery({
    queryKey: ["traces", params, r],
    queryFn: () => api.get<{ traces: TraceSummary[] }>("/traces", { ...r, ...params, limit: 100 }),
    refetchInterval,
  });
  const services = useQuery({
    queryKey: ["services", r],
    queryFn: () => api.get<{ services: ServiceSummary[] }>("/services", r),
  });

  return (
    <Page title="Traces">
      <form
        className="toolbar"
        onSubmit={(e: FormEvent) => {
          e.preventDefault();
          setSearch({ min_duration: minDur || undefined });
        }}
      >
        <select
          className="select"
          value={params.service}
          onChange={(e) => setSearch({ service: e.target.value || undefined })}
        >
          <option value="">Any service</option>
          {services.data?.services.map((s) => (
            <option key={s.name} value={s.name}>
              {s.name}
            </option>
          ))}
        </select>
        <input
          className="input"
          style={{ width: 150 }}
          placeholder="min duration, e.g. 500ms"
          value={minDur}
          onChange={(e) => setMinDur(e.target.value)}
        />
        <label className="muted" style={{ display: "flex", gap: 6, alignItems: "center" }}>
          <input
            type="checkbox"
            checked={!!search.errors}
            onChange={(e) => setSearch({ errors: e.target.checked ? 1 : undefined })}
          />
          errors only
        </label>
        <button className="btn" type="submit">
          Apply
        </button>
      </form>
      <Panel title="Traces" sub="newest first" bodyClass="">
        {traces.isPending ? (
          <Loading />
        ) : traces.error ? (
          <ErrorBox error={traces.error} />
        ) : !traces.data.traces.length ? (
          <Empty>No traces match.</Empty>
        ) : (
          <table className="data">
            <thead>
              <tr>
                <th>Start</th>
                <th>Root</th>
                <th className="num">Duration</th>
                <th className="num">Spans</th>
                <th className="num">Errors</th>
              </tr>
            </thead>
            <tbody>
              {traces.data.traces.map((t) => (
                <tr
                  key={t.trace_id}
                  className="clickable"
                  onClick={() => void navigate({ to: "/traces/$id", params: { id: t.trace_id }, search: {} })}
                >
                  <td className="mono faint nowrap">{fmtTime(t.start)}</td>
                  <td>
                    <span className="mono">{t.root_service || "?"}</span>{" "}
                    <span className="muted">{t.root_name}</span>
                  </td>
                  <td className="num">{fmtMs(t.duration_ms)}</td>
                  <td className="num">{t.spans}</td>
                  <td className={`num ${t.errors ? "err" : "faint"}`}>{t.errors}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Panel>
    </Page>
  );
}

interface Row {
  span: Span;
  depth: number;
}

/** Order spans depth-first under their parents. */
function treeOrder(spans: Span[]): Row[] {
  const byParent = new Map<string, Span[]>();
  const ids = new Set(spans.map((s) => s.span_id));
  for (const s of spans) {
    const p = s.parent_span_id && ids.has(s.parent_span_id) ? s.parent_span_id : "";
    byParent.set(p, [...(byParent.get(p) ?? []), s]);
  }
  const out: Row[] = [];
  const walk = (parent: string, depth: number) => {
    for (const s of (byParent.get(parent) ?? []).sort((a, b) => Date.parse(a.start) - Date.parse(b.start))) {
      out.push({ span: s, depth });
      walk(s.span_id, depth + 1);
    }
  };
  walk("", 0);
  return out;
}

export function TracePage() {
  const { id } = useParams({ strict: false }) as { id: string };
  const trace = useQuery({ queryKey: ["trace", id], queryFn: () => api.get<TraceDetail>(`/traces/${id}`) });
  const [sel, setSel] = useState<string | null>(null);
  const rows = useMemo(() => treeOrder(trace.data?.spans ?? []), [trace.data]);
  const services = useMemo(() => Array.from(new Set(rows.map((r) => r.span.service))), [rows]);
  const t0 = rows.length ? Math.min(...rows.map((r) => Date.parse(r.span.start))) : 0;
  const t1 = rows.length ? Math.max(...rows.map((r) => Date.parse(r.span.start) + r.span.duration_ms)) : 1;
  const total = Math.max(1, t1 - t0);
  const selected = rows.find((r) => r.span.span_id === sel)?.span;

  return (
    <Page
      noTime
      title={
        <>
          <Link to="/traces" search={{}} className="muted">
            Traces
          </Link>
          <span className="faint">/</span>
          <span className="mono">{id}</span>
        </>
      }
    >
      {trace.isPending ? (
        <Loading />
      ) : trace.error ? (
        <ErrorBox error={trace.error} />
      ) : (
        <div className="grid" style={{ gap: 12 }}>
          <Panel
            title="Spans"
            sub={`${rows.length} spans · ${services.length} services · ${fmtMs(total)} · the full waterfall view arrives in M5`}
            bodyClass=""
          >
            <table className="data">
              <tbody>
                {rows.map(({ span: s, depth }) => {
                  const left = ((Date.parse(s.start) - t0) / total) * 100;
                  const width = Math.max(0.3, (s.duration_ms / total) * 100);
                  const color =
                    s.status === "error" ? "var(--err)" : paletteColor(services.indexOf(s.service));
                  return (
                    <tr
                      key={s.span_id}
                      className={`clickable ${sel === s.span_id ? "expanded" : ""}`}
                      onClick={() => setSel(s.span_id)}
                    >
                      <td style={{ width: "38%", paddingLeft: 12 + depth * 16 }} className="truncate">
                        <span className="dot" style={{ background: color, marginRight: 6 }} />
                        <span className="mono">{s.service}</span> <span className="muted">{s.name}</span>
                      </td>
                      <td>
                        <div style={{ position: "relative", height: 14 }}>
                          <div
                            style={{
                              position: "absolute",
                              left: `${left}%`,
                              width: `${width}%`,
                              height: 14,
                              background: color,
                              borderRadius: 3,
                              opacity: 0.85,
                            }}
                          />
                        </div>
                      </td>
                      <td className="num nowrap" style={{ width: 80 }}>
                        {fmtMs(s.duration_ms)}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </Panel>
          {selected && (
            <Panel title={<span className="mono">{selected.name}</span>} sub={selected.service}>
              <div className="log-detail">
                {(
                  [
                    ["kind", selected.kind],
                    [
                      "status",
                      selected.status + (selected.status_message ? `: ${selected.status_message}` : ""),
                    ],
                    ["start", new Date(selected.start).toISOString()],
                    ["duration", fmtMs(selected.duration_ms)],
                    ...(selected.http_status ? [["http status", String(selected.http_status)]] : []),
                    ...(selected.peer ? [["peer", selected.peer]] : []),
                    ...(selected.resource.host ? [["host", selected.resource.host]] : []),
                    ...Object.entries(selected.attributes ?? {}).map(([k, v]) => [`attr.${k}`, v]),
                  ] as [string, string][]
                ).map(([k, v]) => (
                  <span key={k} style={{ display: "contents" }}>
                    <span className="k">{k}</span>
                    <span style={{ wordBreak: "break-all" }}>{v}</span>
                  </span>
                ))}
              </div>
            </Panel>
          )}
          <Panel title="Logs in this trace" sub="records carrying this trace id" bodyClass="">
            {!trace.data.logs.length ? (
              <Empty>No logs carry this trace id.</Empty>
            ) : (
              <table className="data log-table">
                <tbody>
                  {trace.data.logs.map((l, i) => (
                    <tr key={i}>
                      <td className="time">{fmtTime(l.time, false)}</td>
                      <td>
                        <Severity text={l.severity} />
                      </td>
                      <td className="mono">{l.service}</td>
                      <td className="body">{l.body}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
          </Panel>
        </div>
      )}
    </Page>
  );
}
