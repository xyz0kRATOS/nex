import { Fragment, useEffect, useRef, useState, type FormEvent } from "react";
import { useInfiniteQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { api, buildUrl } from "../api/client";
import type { LogEntry, LogResult, TailEvent } from "../api/types";
import { Page } from "../components/Layout";
import { Empty, ErrorBox, Loading, Panel, Severity } from "../components/common";
import { apiRange } from "../lib/time";
import { fmtNum, fmtTime } from "../lib/format";
import { useRange, useSearchParams, useSetSearch } from "../lib/hooks";
import { SavedSearches } from "../components/SavedSearches";
import { ExportLinks } from "../components/Share";

const MAX_TAIL = 2000;

export function LogsPage() {
  const search = useSearchParams();
  const setSearch = useSetSearch();
  const q = typeof search.q === "string" ? search.q : "";
  const live = search.live === true || search.live === "1" || search.live === 1;
  const [draft, setDraft] = useState(q);
  const [shownQ, setShownQ] = useState(q);
  const [help, setHelp] = useState(false);
  if (q !== shownQ) {
    // The URL query changed (link, back button): show it in the input.
    setShownQ(q);
    setDraft(q);
  }

  const submit = (e: FormEvent) => {
    e.preventDefault();
    setSearch({ q: draft || undefined });
  };

  return (
    <Page
      title="Logs"
      noTime={live}
      actions={
        <div className="btn-group">
          <button className={`btn ${!live ? "active" : ""}`} onClick={() => setSearch({ live: undefined })}>
            Search
          </button>
          <button className={`btn ${live ? "active" : ""}`} onClick={() => setSearch({ live: 1 })}>
            Live tail
          </button>
        </div>
      }
    >
      {/* The saved-search popovers hold their own form: keep them outside this one
          (nested forms are invalid, and saving submitted the page instead). */}
      <div className="toolbar">
        <form className="contents" onSubmit={submit}>
          <input
            className="input mono"
            style={{ flex: 1, minWidth: 280 }}
            placeholder='service:checkout level:>=warn "timeout" -retry'
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            aria-label="Log query"
          />
          <button className="btn primary" type="submit">
            {live ? "Apply filter" : "Search"}
          </button>
          <button className="btn" type="button" onClick={() => setHelp(!help)}>
            Syntax
          </button>
        </form>
        <SavedSearches q={q} />
      </div>
      {help && <SyntaxHelp />}
      {live ? (
        <LiveTail key={q} q={q} onFilter={(nq) => setSearch({ q: nq })} />
      ) : (
        <SearchResults q={q} onFilter={(nq) => setSearch({ q: nq })} />
      )}
    </Page>
  );
}

function SyntaxHelp() {
  return (
    <Panel title="Search syntax">
      <div
        className="help"
        style={{ display: "grid", gridTemplateColumns: "max-content 1fr", gap: "4px 16px" }}
      >
        <code>timeout</code> <span>full-text match (all words must match)</span>
        <code>"gateway timeout"</code> <span>exact phrase</span>
        <code>-retry</code>{" "}
        <span>
          exclude a word, or a field: <code>-service:noisy</code>
        </span>
        <code>service:pay*</code> <span>service name, * wildcards</span>
        <code>level:error</code>{" "}
        <span>
          severity class; also <code>level:&gt;=warn</code>, <code>level:&lt;=info</code>
        </span>
        <code>trace_id:4bf9…</code>{" "}
        <span>
          logs linked to a trace (32 hex), <code>span_id:</code> (16 hex)
        </span>
        <code>fp:123</code> <span>one error signature (from the Errors page)</span>
        <code>host:web-*</code>{" "}
        <span>
          source host; <code>container:</code> for container names
        </span>
        <code>attr.http.route:/pay</code> <span>log attribute equality</span>
      </div>
    </Panel>
  );
}

function SearchResults({ q, onFilter }: { q: string; onFilter: (q: string) => void }) {
  const { range, refetchInterval } = useRange();
  const r = apiRange(range);
  const res = useInfiniteQuery({
    queryKey: ["logs", q, r],
    queryFn: ({ pageParam }) => api.get<LogResult>("/logs", { ...r, q, limit: 200, cursor: pageParam }),
    initialPageParam: "",
    getNextPageParam: (last) => last.next || undefined,
    refetchInterval,
  });
  const logs = res.data?.pages.flatMap((p) => p.logs) ?? [];

  if (res.isPending) return <Loading />;
  if (res.error) return <ErrorBox error={res.error} />;
  return (
    <Panel
      title="Results"
      sub={`${fmtNum(logs.length)}${res.hasNextPage ? "+" : ""} records, newest first`}
      bodyClass=""
      actions={<ExportLinks path="/logs" params={{ ...r, q, limit: 10000 }} />}
    >
      {logs.length === 0 ? (
        <Empty>No logs match in this time range.</Empty>
      ) : (
        <>
          <LogTable logs={logs} onFilter={onFilter} />
          {res.hasNextPage && (
            <div style={{ padding: 12, textAlign: "center" }}>
              <button
                className="btn"
                onClick={() => void res.fetchNextPage()}
                disabled={res.isFetchingNextPage}
              >
                {res.isFetchingNextPage ? "Loading…" : "Load older"}
              </button>
            </div>
          )}
        </>
      )}
    </Panel>
  );
}

type Row = Pick<LogEntry, "time" | "service" | "severity" | "body" | "trace_id" | "span_id"> &
  Partial<LogEntry>;

function LogTable({ logs, onFilter }: { logs: Row[]; onFilter: (q: string) => void }) {
  const [open, setOpen] = useState<number | null>(null);
  return (
    <table className="data log-table">
      <thead>
        <tr>
          <th style={{ width: 175 }}>Time</th>
          <th style={{ width: 60 }}>Level</th>
          <th style={{ width: 140 }}>Service</th>
          <th>Message</th>
        </tr>
      </thead>
      <tbody>
        {logs.map((l, i) => (
          <Fragment key={i}>
            <tr
              className={`clickable ${open === i ? "expanded" : ""}`}
              onClick={() => setOpen(open === i ? null : i)}
            >
              <td className="time">{fmtTime(l.time)}</td>
              <td>
                <Severity text={l.severity} />
              </td>
              <td className="mono truncate" style={{ maxWidth: 140 }} title={l.service}>
                {l.service}
              </td>
              <td className="body">{open === i ? l.body : l.body.split("\n")[0]}</td>
            </tr>
            {open === i && (
              <tr className="expanded">
                <td />
                <td colSpan={3}>
                  <LogDetail log={l} onFilter={onFilter} />
                </td>
              </tr>
            )}
          </Fragment>
        ))}
      </tbody>
    </table>
  );
}

function LogDetail({ log, onFilter }: { log: Row; onFilter: (q: string) => void }) {
  const rows: [string, React.ReactNode][] = [["time", new Date(log.time).toISOString()]];
  rows.push([
    "service",
    <button type="button" className="link" onClick={() => onFilter(`service:${log.service}`)}>
      {log.service}
    </button>,
  ]);
  if (log.resource?.host) rows.push(["host", log.resource.host]);
  if (log.resource?.container_name) rows.push(["container", log.resource.container_name]);
  if (log.trace_id)
    rows.push([
      "trace_id",
      <span>
        <Link to="/traces/$id" params={{ id: log.trace_id }} search={{}}>
          {log.trace_id}
        </Link>{" "}
        ·{" "}
        <button type="button" className="link" onClick={() => onFilter(`trace_id:${log.trace_id}`)}>
          all logs of this trace
        </button>
      </span>,
    ]);
  if (log.span_id) rows.push(["span_id", log.span_id]);
  if (log.fingerprint)
    rows.push([
      "signature",
      <button
        type="button"
        className="link"
        onClick={() => onFilter(`service:${log.service} fp:${log.fingerprint}`)}
      >
        same error ({log.fingerprint})
      </button>,
    ]);
  for (const [k, v] of Object.entries(log.attributes ?? {})) rows.push([`attr.${k}`, v]);
  return (
    <div className="log-detail">
      {rows.map(([k, v]) => (
        <Fragment key={k}>
          <span className="k">{k}</span>
          <span style={{ wordBreak: "break-all" }}>{v}</span>
        </Fragment>
      ))}
    </div>
  );
}

function LiveTail({ q, onFilter }: { q: string; onFilter: (q: string) => void }) {
  const [lines, setLines] = useState<TailEvent[]>([]);
  const [paused, setPaused] = useState(false);
  const [status, setStatus] = useState<"connecting" | "live" | "error">("connecting");
  const [dropped, setDropped] = useState(0);
  const pausedRef = useRef(paused);
  useEffect(() => {
    pausedRef.current = paused;
  }, [paused]);
  const buffer = useRef<TailEvent[]>([]);

  // One connection per filter: the component is keyed by q, so state starts fresh.
  useEffect(() => {
    const es = new EventSource(buildUrl("/logs/tail", { q }));
    es.onopen = () => setStatus("live");
    es.onerror = () => setStatus("error");
    es.addEventListener("log", (e) => {
      buffer.current.push(JSON.parse((e as MessageEvent).data) as TailEvent);
    });
    es.addEventListener("dropped", (e) => setDropped((d) => d + Number((e as MessageEvent).data)));
    // Batch DOM updates: flush buffered lines a few times per second.
    const timer = setInterval(() => {
      if (pausedRef.current || buffer.current.length === 0) return;
      const add = buffer.current.reverse();
      buffer.current = [];
      setLines((prev) => [...add, ...prev].slice(0, MAX_TAIL));
    }, 250);
    return () => {
      clearInterval(timer);
      es.close();
    };
  }, [q]);

  return (
    <Panel
      title={
        <span className="tail-status">
          {status === "live" && !paused && <span className="live-dot" />}
          {status === "connecting"
            ? "Connecting…"
            : status === "error"
              ? "Disconnected, retrying…"
              : paused
                ? "Paused"
                : "Live"}
        </span>
      }
      sub={`${fmtNum(lines.length)} lines (newest first, last ${MAX_TAIL} kept)${dropped ? ` · ${fmtNum(dropped)} skipped while the browser was behind` : ""}`}
      actions={
        <>
          <button className="btn" onClick={() => setPaused(!paused)}>
            {paused ? "▶ Resume" : "❚❚ Pause"}
          </button>
          <button className="btn" onClick={() => setLines([])}>
            Clear
          </button>
        </>
      }
      bodyClass=""
    >
      {lines.length === 0 ? (
        <Empty>Waiting for matching log lines…</Empty>
      ) : (
        <LogTable logs={lines} onFilter={onFilter} />
      )}
    </Panel>
  );
}
