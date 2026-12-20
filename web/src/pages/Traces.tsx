import { Fragment, useMemo, useState, type FormEvent } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link, useNavigate, useParams } from "@tanstack/react-router";
import { api } from "../api/client";
import type { ServiceSummary, Span, TraceDetail, TraceSummary } from "../api/types";
import { Page } from "../components/Layout";
import { Empty, ErrorBox, Loading, Panel, Severity, Stat } from "../components/common";
import { Waterfall } from "../components/Waterfall";
import { apiRange } from "../lib/time";
import { fmtMs, fmtTime } from "../lib/format";
import { exceptionOf } from "../lib/waterfall";
import { useRange, useSearchParams, useSetSearch } from "../lib/hooks";
import { ExportLinks } from "../components/Share";

export function TracesPage() {
  const { range, refetchInterval } = useRange();
  const search = useSearchParams();
  const setSearch = useSetSearch();
  const navigate = useNavigate();
  const str = (k: string) => (typeof search[k] === "string" ? (search[k] as string) : "");
  const [minDur, setMinDur] = useState(str("min_duration"));
  const [name, setName] = useState(str("name"));
  const r = apiRange(range);
  const params = {
    service: str("service"),
    min_duration: str("min_duration"),
    name: str("name"),
    errors: search.errors ? "true" : "",
    sort: search.sort === "duration" ? "duration" : "",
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
  const maxDur = Math.max(1, ...(traces.data?.traces ?? []).map((t) => t.duration_ms));

  return (
    <Page title="Traces">
      <form
        className="toolbar"
        onSubmit={(e: FormEvent) => {
          e.preventDefault();
          setSearch({ min_duration: minDur || undefined, name: name || undefined });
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
          style={{ width: 190 }}
          placeholder="root operation, e.g. GET /api/*"
          value={name}
          onChange={(e) => setName(e.target.value)}
        />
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
        <span className="spacer" style={{ flex: 1 }} />
        <div className="btn-group">
          <button
            type="button"
            className={`btn ${params.sort ? "" : "active"}`}
            onClick={() => setSearch({ sort: undefined })}
          >
            Newest
          </button>
          <button
            type="button"
            className={`btn ${params.sort ? "active" : ""}`}
            onClick={() => setSearch({ sort: "duration" })}
          >
            Slowest
          </button>
        </div>
      </form>
      <Panel
        title="Traces"
        sub={params.sort ? "slowest first" : "newest first"}
        bodyClass=""
        actions={<ExportLinks path="/traces" params={{ ...r, ...params, limit: 500 }} />}
      >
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
                <th className="num" style={{ width: "28%" }}>
                  Duration
                </th>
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
                    <span className="muted">{t.root_name || "(root span not received)"}</span>
                  </td>
                  <td className="num">
                    <span style={{ display: "inline-flex", gap: 8, alignItems: "center", width: "100%" }}>
                      <span style={{ flex: 1, height: 6, background: "var(--bg-hover)", borderRadius: 3 }}>
                        <span
                          style={{
                            display: "block",
                            height: "100%",
                            width: `${(t.duration_ms / maxDur) * 100}%`,
                            background: t.errors ? "var(--err)" : "var(--accent)",
                            borderRadius: 3,
                          }}
                        />
                      </span>
                      <span style={{ width: 64 }}>{fmtMs(t.duration_ms)}</span>
                    </span>
                  </td>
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

export function TracePage() {
  const { id } = useParams({ strict: false }) as { id: string };
  const trace = useQuery({ queryKey: ["trace", id], queryFn: () => api.get<TraceDetail>(`/traces/${id}`) });
  const [sel, setSel] = useState<string | null>(null);
  const data = trace.data;
  const a = data?.analysis;
  const byId = useMemo(() => new Map((data?.spans ?? []).map((s) => [s.span_id, s])), [data]);
  const selected =
    (sel && byId.get(sel)) || (a?.error_origins[0] && byId.get(a.error_origins[0])) || data?.spans[0];
  const errorSpans = (data?.spans ?? []).filter(
    (s) => s.status === "error" || (s.http_status ?? 0) >= 500,
  ).length;
  const services = new Set((data?.spans ?? []).map((s) => s.service));
  const root = a?.roots[0] ? byId.get(a.roots[0]) : undefined;

  return (
    <Page
      noTime
      title={
        <>
          <Link to="/traces" search={{}} className="muted">
            Traces
          </Link>
          <span className="faint">/</span>
          <span className="mono truncate">{id}</span>
        </>
      }
    >
      {trace.isPending ? (
        <Loading />
      ) : trace.error ? (
        <ErrorBox error={trace.error} />
      ) : data && a ? (
        <div className="grid" style={{ gap: 12 }}>
          <div className="grid cols-4">
            <Stat
              label="Duration"
              value={fmtMs(a.duration_ms)}
              hint={root ? `${root.service} ${root.name}` : "root span not received"}
            />
            <Stat label="Spans" value={data.spans.length} hint={`${services.size} services`} />
            <Stat
              label="Errors"
              value={errorSpans}
              cls={errorSpans ? "err" : ""}
              hint={
                a.error_origins.length
                  ? `started in ${a.error_origins.map((o) => byId.get(o)?.service).join(", ")}`
                  : "no failing spans"
              }
            />
            <Stat
              label="Hot spot"
              value={a.slowest ? fmtMs(a.self_ms[a.slowest]) : "–"}
              hint={
                a.slowest ? `${byId.get(a.slowest)?.service} ${byId.get(a.slowest)?.name} (self time)` : ""
              }
            />
          </div>
          {a.roots.length > 1 && (
            <div className="help warn">
              {a.roots.length} spans have no parent in this trace: some spans were not received (sampling, an
              uninstrumented hop, or still in flight).
            </div>
          )}

          <Panel title="Waterfall" bodyClass="">
            <Waterfall
              spans={data.spans}
              analysis={a}
              selected={selected?.span_id ?? null}
              onSelect={setSel}
            />
          </Panel>

          {selected && <SpanDetail span={selected} trace={data} />}

          <Panel title="Logs in this trace" sub="records carrying this trace id" bodyClass="">
            {!data.logs.length ? (
              <Empty>No logs carry this trace id.</Empty>
            ) : (
              <table className="data log-table">
                <tbody>
                  {data.logs.map((l, i) => (
                    <tr
                      key={i}
                      className={`clickable ${l.span_id && l.span_id === selected?.span_id ? "expanded" : ""}`}
                      onClick={() => l.span_id && byId.has(l.span_id) && setSel(l.span_id)}
                    >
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
      ) : null}
    </Page>
  );
}

function SpanDetail({ span, trace }: { span: Span; trace: TraceDetail }) {
  const a = trace.analysis;
  const ex = exceptionOf(span);
  const logs = trace.logs.filter((l) => l.span_id === span.span_id);
  const isOrigin = a.error_origins.includes(span.span_id);
  const rows: [string, string][] = [
    ["service", span.service],
    ["kind", span.kind],
    ["status", span.status + (span.status_message ? `: ${span.status_message}` : "")],
    ["start", new Date(span.start).toISOString()],
    ["duration", fmtMs(span.duration_ms)],
    ["self time", fmtMs(a.self_ms[span.span_id])],
    ["on critical path", fmtMs(a.critical_ms[span.span_id] ?? 0)],
    ...(span.http_status ? ([["http status", String(span.http_status)]] as [string, string][]) : []),
    ...(span.peer ? ([["peer", span.peer]] as [string, string][]) : []),
    ...(span.resource.host ? ([["host", span.resource.host]] as [string, string][]) : []),
    ...(span.resource.container_name
      ? ([["container", span.resource.container_name]] as [string, string][])
      : []),
    ["span id", span.span_id],
    ...Object.entries(span.attributes ?? {}).map(([k, v]) => [`attr.${k}`, v] as [string, string]),
  ];
  return (
    <Panel
      title={
        <>
          <span className="mono">{span.name}</span>
          {isOrigin && <span className="badge sev-ERROR">error origin</span>}
        </>
      }
      sub={span.service}
      actions={
        <Link
          to="/logs"
          search={{
            q: `service:${span.service}`,
            from: Date.parse(span.start) - 60_000,
            to: Date.parse(span.start) + 60_000,
          }}
          className="help"
        >
          {span.service} logs around this time →
        </Link>
      }
    >
      {isOrigin && (
        <div className="help" style={{ marginBottom: 8 }}>
          This span failed and none of its children did, so this is where the error started; failing spans
          above it only passed it on.
        </div>
      )}
      {ex && (
        <div style={{ marginBottom: 10 }}>
          <span className="err mono">
            {ex.type ?? "exception"}
            {ex.message ? `: ${ex.message}` : ""}
          </span>
          {ex.stacktrace && <pre className="stack">{ex.stacktrace}</pre>}
        </div>
      )}
      <div className="log-detail">
        {rows.map(([k, v]) => (
          <Fragment key={k}>
            <span className="k">{k}</span>
            <span style={{ wordBreak: "break-all" }}>{v}</span>
          </Fragment>
        ))}
      </div>
      {(span.events?.length ?? 0) > 0 && (
        <>
          <div className="help" style={{ margin: "10px 0 4px" }}>
            Events
          </div>
          <div className="log-detail">
            {span.events!.map((e, i) => (
              <Fragment key={i}>
                <span className="k">+{fmtMs((e.time - Date.parse(span.start) * 1e6) / 1e6)}</span>
                <span>
                  {e.name}
                  {e.attrs && Object.keys(e.attrs).length > 0 && (
                    <span className="faint">
                      {" "}
                      {Object.entries(e.attrs)
                        .filter(([k]) => k !== "exception.stacktrace")
                        .map(([k, v]) => `${k}=${v}`)
                        .join(" ")}
                    </span>
                  )}
                </span>
              </Fragment>
            ))}
          </div>
        </>
      )}
      {logs.length > 0 && (
        <>
          <div className="help" style={{ margin: "10px 0 4px" }}>
            Logs from this span
          </div>
          <table className="data log-table">
            <tbody>
              {logs.map((l, i) => (
                <tr key={i}>
                  <td className="time">{fmtTime(l.time, false)}</td>
                  <td>
                    <Severity text={l.severity} />
                  </td>
                  <td className="body">{l.body}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </>
      )}
    </Panel>
  );
}
