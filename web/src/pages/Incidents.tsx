import { useMemo, useState } from "react";
import { useMutation, useQueries, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useParams } from "@tanstack/react-router";
import { api } from "../api/client";
import type {
  AIInfo,
  EvidenceLink,
  Incident,
  IncidentAction,
  IncidentDetail,
  IncidentListItem,
  IncidentSignal,
  REDPoint,
  TimelineEntry,
  User,
} from "../api/types";
import { Page } from "../components/Layout";
import { Empty, ErrorBox, Loading, Panel, Stat } from "../components/common";
import { Chart } from "../components/Chart";
import { alignSeries } from "../components/chartData";
import { fmtAgo, fmtDuration, fmtMs, fmtPctAuto } from "../lib/format";
import { useRange, useSearchParams, useSetSearch } from "../lib/hooks";
import { apiRange } from "../lib/time";
import {
  actionTitle,
  evidenceTarget,
  incidentWindow,
  kindLabel,
  mergeFeed,
  signalValue,
} from "../lib/incidents";
import { safeHref } from "../lib/markdown";
import { useMe } from "../lib/auth";
import { Markdown } from "../components/Markdown";

const STATUS_FILTERS = ["", "open", "resolved"] as const;

function StatusBadge({ inc }: { inc: Pick<Incident, "status" | "severity"> }) {
  if (inc.status === "resolved") return <span className="badge inc-resolved">RESOLVED</span>;
  return (
    <span className={`badge inc-${inc.severity}`}>{inc.severity === "critical" ? "CRITICAL" : "OPEN"}</span>
  );
}

function duration(inc: Pick<Incident, "started_at" | "resolved_at">, now = Date.now()): string {
  const end = inc.resolved_at ? Date.parse(inc.resolved_at) : now;
  return fmtDuration(Math.max(0, end - Date.parse(inc.started_at)));
}

export function IncidentsPage() {
  const { range, refetchInterval } = useRange();
  const search = useSearchParams();
  const setSearch = useSetSearch();
  const status = typeof search.status === "string" ? search.status : "";
  const r = apiRange(range);
  const list = useQuery({
    queryKey: ["incidents", status, r],
    queryFn: () => api.get<{ incidents: IncidentListItem[] }>("/incidents", { ...r, status, limit: 200 }),
    refetchInterval: refetchInterval || 30_000,
  });

  return (
    <Page title="Incidents">
      <div className="toolbar">
        <div className="seg">
          {STATUS_FILTERS.map((s) => (
            <button
              key={s || "all"}
              className={`btn ${status === s ? "active" : ""}`}
              onClick={() => setSearch({ status: s || undefined })}
            >
              {s ? s[0]!.toUpperCase() + s.slice(1) : "All"}
            </button>
          ))}
        </div>
        <span className="help">
          nex compares every service with its own last hour and opens an incident when errors, latency,
          traffic, error logs, saturation or crashes stay unusual; anomalies on connected services join one
          incident.
        </span>
      </div>
      <Panel title="Incidents overlapping this range" bodyClass="">
        {list.isPending ? (
          <Loading />
        ) : list.error ? (
          <ErrorBox error={list.error} />
        ) : !list.data.incidents.length ? (
          <Empty>No incidents in this range. Detection needs about 10 minutes of history per service.</Empty>
        ) : (
          <table className="data">
            <thead>
              <tr>
                <th>Status</th>
                <th>Incident</th>
                <th>Likely cause</th>
                <th>Services</th>
                <th>Owner</th>
                <th className="num">Started</th>
                <th className="num">Duration</th>
              </tr>
            </thead>
            <tbody>
              {list.data.incidents.map((inc) => (
                <tr key={inc.id}>
                  <td>
                    <StatusBadge inc={inc} />
                  </td>
                  <td>
                    <Link to="/incidents/$id" params={{ id: String(inc.id) }} search={{}}>
                      {inc.title}
                    </Link>
                  </td>
                  <td className="muted">
                    {inc.root_cause ? (
                      <>
                        <span className="mono">{inc.root_cause.name}</span>{" "}
                        <span className={`conf conf-${inc.root_cause.confidence}`}>
                          {inc.root_cause.confidence}
                        </span>
                      </>
                    ) : (
                      "–"
                    )}
                  </td>
                  <td className="mono">{inc.services.join(", ")}</td>
                  <td className="muted truncate">
                    {inc.assignee?.email ?? (inc.acknowledged_by ? `ack: ${inc.acknowledged_by}` : "–")}
                  </td>
                  <td className="num faint nowrap" title={inc.started_at}>
                    {fmtAgo(inc.started_at)}
                  </td>
                  <td className="num nowrap">{duration(inc)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Panel>
    </Page>
  );
}

/** A link to dashboard evidence (logs, traces, a metric, a service, an edge). */
export function Evidence({ link }: { link: EvidenceLink }) {
  const t = evidenceTarget(link);
  return (
    <Link className="evidence" to={t.to as never} params={t.params as never} search={t.search as never}>
      <span className="ev-type">{link.type}</span> {link.label}
    </Link>
  );
}

const TL_ICON: Record<TimelineEntry["kind"], string> = {
  deploy: "⇪",
  restart: "↻",
  oom: "✕",
  health: "♥",
  saturation: "▲",
  anomaly: "!",
  new_error: "✦",
  dependency: "→",
  recovery: "✓",
};

const ACTION_ICON: Record<IncidentAction["kind"], string> = {
  ack: "◉",
  assign: "@",
  unassign: "@",
  note: "✎",
  resolve: "✓",
  reopen: "↺",
  postmortem: "▤",
};

function ActionBody({ a }: { a: IncidentAction }) {
  if (!a.body) return null;
  if (a.kind === "postmortem") {
    const href = safeHref(a.body);
    return href ? (
      <a className="tl-detail" href={href} target="_blank" rel="noopener noreferrer nofollow">
        {a.body}
      </a>
    ) : null;
  }
  if (a.kind === "note" || a.kind === "resolve") return <Markdown className="tl-note" text={a.body} />;
  return null;
}

function Timeline({ entries, actions }: { entries: TimelineEntry[]; actions: IncidentAction[] }) {
  const feed = mergeFeed(entries, actions);
  if (!feed.length) return <Empty>No timeline entries yet.</Empty>;
  const t0 = feed[0]!.ts;
  const head = (ts: number, i: number, title: string) => (
    <div className="tl-head">
      <span className="tl-time mono" title={new Date(ts * 1000).toLocaleString()}>
        {new Date(ts * 1000).toLocaleTimeString()}
      </span>
      {i > 0 && <span className="faint">+{fmtDuration(Math.max(0, ts - t0) * 1000)}</span>}
      <strong>{title}</strong>
    </div>
  );
  return (
    <ol className="timeline">
      {feed.map((f, i) =>
        f.kind === "action" ? (
          <li key={`a${f.action.id}`} className={`tl tl-action tl-act-${f.action.kind}`}>
            <span className="tl-icon">{ACTION_ICON[f.action.kind] ?? "•"}</span>
            <div className="tl-body">
              {head(f.ts, i, actionTitle(f.action))}
              <ActionBody a={f.action} />
            </div>
          </li>
        ) : (
          <li key={`e${i}`} className={`tl tl-${f.entry.kind}`}>
            <span className="tl-icon">{TL_ICON[f.entry.kind] ?? "•"}</span>
            <div className="tl-body">
              {head(f.ts, i, f.entry.title)}
              {f.entry.detail && <div className="muted tl-detail">{f.entry.detail}</div>}
              {!!f.entry.evidence?.length && (
                <div className="ev-row">
                  {f.entry.evidence.map((l, j) => (
                    <Evidence key={j} link={l} />
                  ))}
                </div>
              )}
            </div>
          </li>
        ),
      )}
    </ol>
  );
}

type Act = (path: string, body: unknown) => void;

/** Acknowledge, assign, resolve/reopen and postmortem controls. */
function IncidentActions({ inc, act, busy }: { inc: IncidentDetail; act: Act; busy: boolean }) {
  const me = useMe();
  const users = useQuery({
    queryKey: ["users"],
    queryFn: () => api.get<{ users: User[] }>("/users"),
    staleTime: 5 * 60_000,
  });
  const [pm, setPm] = useState<string | null>(null);
  const isAdmin = me.data?.role === "admin";
  const open = inc.status === "open";
  const pmHref = inc.postmortem_url ? safeHref(inc.postmortem_url) : null;
  return (
    <div className="inc-actions">
      {open &&
        (inc.acknowledged_by ? (
          <span className="muted" title={inc.acknowledged_at}>
            ◉ Acknowledged by {inc.acknowledged_by}
          </span>
        ) : (
          <button className="btn primary" disabled={busy} onClick={() => act("ack", {})}>
            Acknowledge
          </button>
        ))}
      <label className="inc-assign">
        <span className="faint">Assignee</span>
        <select
          className="select"
          disabled={busy || !users.data}
          value={inc.assignee?.id ?? 0}
          onChange={(e) => act("assign", { user_id: Number(e.target.value) || null })}
        >
          <option value={0}>Unassigned</option>
          {inc.assignee && !users.data?.users.some((u) => u.id === inc.assignee!.id) && (
            <option value={inc.assignee.id}>{inc.assignee.email}</option>
          )}
          {users.data?.users.map((u) => (
            <option key={u.id} value={u.id}>
              {u.email}
            </option>
          ))}
        </select>
      </label>
      {pm === null ? (
        <>
          {pmHref && (
            <a href={pmHref} target="_blank" rel="noopener noreferrer nofollow">
              Postmortem ↗
            </a>
          )}
          <button className="btn" disabled={busy} onClick={() => setPm(inc.postmortem_url ?? "")}>
            {pmHref ? "Edit postmortem link" : "Link postmortem"}
          </button>
        </>
      ) : (
        <form
          className="inc-pm"
          onSubmit={(e) => {
            e.preventDefault();
            act("postmortem", { url: pm });
            setPm(null);
          }}
        >
          <input
            className="input"
            type="url"
            placeholder="https://…"
            value={pm}
            maxLength={2048}
            onChange={(e) => setPm(e.target.value)}
            autoFocus
          />
          <button className="btn primary" disabled={busy}>
            Save
          </button>
          <button type="button" className="btn" onClick={() => setPm(null)}>
            Cancel
          </button>
        </form>
      )}
      <span className="spacer" />
      {isAdmin &&
        (open ? (
          <button
            className="btn"
            disabled={busy}
            onClick={() => {
              const note = window.prompt("Resolve this incident. Optional note:");
              if (note !== null) act("resolve", { note });
            }}
          >
            Resolve
          </button>
        ) : (
          <button className="btn" disabled={busy} onClick={() => act("reopen", {})}>
            Reopen
          </button>
        ))}
    </div>
  );
}

function NoteForm({ act, busy }: { act: Act; busy: boolean }) {
  const [text, setText] = useState("");
  return (
    <form
      className="note-form"
      onSubmit={(e) => {
        e.preventDefault();
        if (!text.trim()) return;
        act("notes", { text });
        setText("");
      }}
    >
      <textarea
        className="input"
        rows={2}
        maxLength={4000}
        placeholder="Add a note to the timeline (plain text; **bold**, `code`, - lists and links work)"
        value={text}
        onChange={(e) => setText(e.target.value)}
      />
      <button className="btn" disabled={busy || !text.trim()}>
        Add note
      </button>
    </form>
  );
}

/** The optional model-written summary, with a regenerate button. */
function AISummaryPanel({ inc }: { inc: IncidentDetail }) {
  const qc = useQueryClient();
  const ai = useQuery({
    queryKey: ["ai-info"],
    queryFn: () => api.get<AIInfo>("/ai"),
    staleTime: 10 * 60_000,
  });
  const regen = useMutation({
    mutationFn: () => api.post<IncidentDetail>(`/incidents/${inc.id}/summary`, {}),
    onSuccess: (d) => qc.setQueryData(["incident", String(inc.id)], d),
  });
  const s = inc.ai_summary;
  if (!ai.data?.enabled && !s?.text) return null;
  return (
    <Panel
      title="AI summary"
      sub={
        s?.text ? (
          <span title={s.generated_at}>
            written by {s.model || "the summarizer"} {fmtAgo(s.generated_at)} · may be wrong; check the
            evidence
          </span>
        ) : undefined
      }
      actions={
        ai.data?.enabled && (
          <button className="btn" disabled={regen.isPending} onClick={() => regen.mutate()}>
            {regen.isPending ? "Writing…" : s?.text ? "Regenerate" : "Summarize"}
          </button>
        )
      }
    >
      {s?.text ? (
        <Markdown text={s.text} />
      ) : (
        <Empty>
          {ai.data?.auto_summaries ? "A summary is written in the background." : "No summary yet."}
        </Empty>
      )}
      {regen.error ? (
        <ErrorBox error={regen.error} />
      ) : (
        s?.error && <div className="faint">Last attempt failed: {s.error}</div>
      )}
    </Panel>
  );
}

function SignalRow({ s }: { s: IncidentSignal }) {
  return (
    <tr>
      <td className="mono">{s.service}</td>
      <td>{kindLabel(s.kind)}</td>
      <td className="num nowrap faint">{new Date(s.start * 1000).toLocaleTimeString()}</td>
      <td className="num nowrap">{signalValue(s.kind, s.peak)}</td>
      <td className="num nowrap faint">{s.kind === "new_error" ? "–" : signalValue(s.kind, s.baseline)}</td>
      <td className="muted">{s.detail}</td>
    </tr>
  );
}

export function IncidentPage() {
  const { id } = useParams({ strict: false }) as { id: string };
  const qc = useQueryClient();
  const inc = useQuery({
    queryKey: ["incident", id],
    queryFn: () => api.get<IncidentDetail>(`/incidents/${encodeURIComponent(id)}`),
    refetchInterval: (q) => (q.state.data?.status === "open" ? 30_000 : false),
  });
  const action = useMutation({
    mutationFn: ({ path, body }: { path: string; body: unknown }) =>
      api.post<IncidentDetail>(`/incidents/${encodeURIComponent(id)}/${path}`, body),
    onSuccess: (d) => {
      qc.setQueryData(["incident", id], d);
      void qc.invalidateQueries({ queryKey: ["incidents"] });
    },
  });
  const act: Act = (path, body) => action.mutate({ path, body });
  const [showAll, setShowAll] = useState(false);
  const data = inc.data;
  const [fromMs, toMs] = data ? incidentWindow(data) : [0, 0];
  const services = useMemo(() => data?.services ?? [], [data]);
  const charts = useQueries({
    queries: services.map((svc) => ({
      queryKey: ["red", svc, fromMs, toMs],
      queryFn: () =>
        api.get<{ points: REDPoint[] }>(`/services/${encodeURIComponent(svc)}/red`, {
          from: fromMs,
          to: toMs,
          step: "1m",
        }),
      enabled: !!data,
      refetchInterval: data?.status === "open" ? 60_000 : (false as const),
    })),
    combine: (results) => {
      if (!results.length || results.some((q) => !q.data)) return null;
      const pts = results.map((q) => q.data!.points);
      const toSeries = (f: (p: REDPoint) => number | null) =>
        pts.map((ps) =>
          ps.flatMap((p) => (p.calls ? [[Date.parse(p.time) / 1000, f(p)!] as [number, number]] : [])),
        );
      return { err: alignSeries(toSeries((p) => p.error_rate)), p95: alignSeries(toSeries((p) => p.p95_ms)) };
    },
  });

  if (inc.isPending) return <Page title="Incident" noTime children={<Loading />} />;
  if (inc.error || !data) return <Page title="Incident" noTime children={<ErrorBox error={inc.error} />} />;

  const rc = data.analysis.root_cause;
  const timeline = data.analysis.timeline ?? [];
  const candidates = (data.analysis.candidates ?? []).filter((c) => c.score > 0 && c.name !== rc?.name);
  const markers = timeline
    .filter((e) => ["deploy", "restart", "oom", "recovery"].includes(e.kind))
    .map((e) => ({ t: e.ts, label: e.title }))
    .concat([{ t: Date.parse(data.started_at) / 1000, label: "incident start" }]);
  const xRange: [number, number] = [fromMs / 1000, toMs / 1000];
  const signals = [...data.signals].sort((a, b) => a.start - b.start);

  return (
    <Page
      noTime
      title={
        <>
          <Link to="/incidents" search={{}} className="muted">
            Incidents
          </Link>
          <span className="faint">/</span>
          <span>#{data.id}</span>
        </>
      }
    >
      <div className="inc-head">
        <StatusBadge inc={data} />
        <h2>{data.title}</h2>
        {data.held_open && <span className="faint">held open (reopened by hand)</span>}
        {data.resolved_by && <span className="faint">resolved by {data.resolved_by}</span>}
      </div>
      <IncidentActions inc={data} act={act} busy={action.isPending} />
      {action.error && <ErrorBox error={action.error} />}
      <div className="grid cols-4">
        <Stat
          label="Started"
          value={new Date(data.started_at).toLocaleString()}
          hint={fmtAgo(data.started_at)}
        />
        <Stat
          label={data.status === "open" ? "Open for" : "Lasted"}
          value={duration(data)}
          hint={
            data.resolved_at
              ? `resolved ${fmtAgo(data.resolved_at)}`
              : `last anomaly ${fmtAgo(data.last_activity)}`
          }
        />
        <Stat label="Services" value={data.services.length} hint={data.services.join(", ")} />
        <Stat label="Signals" value={data.signals.length} hint={`detected ${fmtAgo(data.detected_at)}`} />
      </div>

      <Panel
        title="Likely root cause"
        sub={
          rc ? <span className={`conf conf-${rc.confidence}`}>{rc.confidence} confidence</span> : undefined
        }
      >
        {rc ? (
          <div className="rc">
            <p className="rc-summary">{rc.summary}</p>
            <div className="rc-why">
              <div className="faint">
                Why <span className="mono">{rc.via ? `${rc.via} → ${rc.name}` : rc.name}</span> (score{" "}
                {rc.score}):
              </div>
              <ul>
                {rc.reasons.map((r, i) => (
                  <li key={i}>{r}</li>
                ))}
              </ul>
            </div>
            <div className="ev-row">
              {rc.evidence.map((l, i) => (
                <Evidence key={i} link={l} />
              ))}
            </div>
          </div>
        ) : (
          <Empty>Not enough evidence yet to point at a cause.</Empty>
        )}
      </Panel>

      <AISummaryPanel inc={data} />

      <div className="grid cols-2">
        <Panel title="Error rate" sub="affected services">
          {charts ? (
            <Chart
              data={charts.err}
              series={services.map((s, i) => ({ label: s, color: i }))}
              yMin={0}
              yFormat={fmtPctAuto}
              xRange={xRange}
              markers={markers}
            />
          ) : (
            <Loading />
          )}
        </Panel>
        <Panel title="Latency p95" sub="affected services">
          {charts ? (
            <Chart
              data={charts.p95}
              series={services.map((s, i) => ({ label: s, color: i }))}
              yMin={0}
              yFormat={fmtMs}
              xRange={xRange}
              markers={markers}
            />
          ) : (
            <Loading />
          )}
        </Panel>
      </div>

      <Panel
        title="Timeline"
        sub="what happened, in order, with the evidence for each step and what people did"
      >
        <Timeline entries={timeline} actions={data.actions ?? []} />
        <NoteForm act={act} busy={action.isPending} />
      </Panel>

      <Panel title="Signals" sub="the anomalies that make up this incident" bodyClass="">
        <table className="data">
          <thead>
            <tr>
              <th>Service</th>
              <th>Signal</th>
              <th className="num">Began</th>
              <th className="num">Worst</th>
              <th className="num">Usual</th>
              <th>Detail</th>
            </tr>
          </thead>
          <tbody>
            {signals.map((s) => (
              <SignalRow key={`${s.service}/${s.kind}/${s.fingerprint ?? 0}`} s={s} />
            ))}
          </tbody>
        </table>
      </Panel>

      {candidates.length > 0 && (
        <Panel
          title="Other candidates"
          sub="also considered, with lower scores"
          actions={
            candidates.length > 3 && (
              <button className="btn" onClick={() => setShowAll(!showAll)}>
                {showAll ? "Fewer" : `All ${candidates.length}`}
              </button>
            )
          }
        >
          {(showAll ? candidates : candidates.slice(0, 3)).map((c) => (
            <div key={c.name} className="cand">
              <span className="mono">{c.via ? `${c.via} → ${c.name}` : c.name}</span>{" "}
              <span className="faint">score {c.score}</span>
              <ul>
                {c.reasons.map((r, i) => (
                  <li key={i} className="muted">
                    {r}
                  </li>
                ))}
              </ul>
            </div>
          ))}
        </Panel>
      )}
    </Page>
  );
}

/** Sidebar pill linking to open incidents (polled every 30s). */
export function OpenIncidentsPill() {
  const open = useQuery({
    queryKey: ["incidents", "open-count"],
    queryFn: () => api.get<{ incidents: IncidentListItem[] }>("/incidents", { status: "open", limit: 50 }),
    refetchInterval: 30_000,
  });
  const list = open.data?.incidents ?? [];
  if (!list.length) return null;
  const critical = list.some((i) => i.severity === "critical");
  const target =
    list.length === 1
      ? { to: "/incidents/$id" as const, params: { id: String(list[0]!.id) } }
      : { to: "/incidents" as const, params: {} };
  return (
    <Link
      to={target.to as never}
      params={target.params as never}
      search={(list.length === 1 ? {} : { status: "open" }) as never}
      className={`inc-pill ${critical ? "critical" : ""}`}
      title={list.map((i) => i.title).join("\n")}
    >
      <span className="inc-dot" /> {list.length} open incident{list.length > 1 ? "s" : ""}
    </Link>
  );
}
