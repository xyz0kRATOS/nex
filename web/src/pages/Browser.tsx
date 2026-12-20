import { useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { api } from "../api/client";
import { Chart } from "../components/Chart";
import { Page } from "../components/Layout";
import { Empty, ErrorBox, Loading, Panel, Stat } from "../components/common";
import {
  fmtVital,
  rate,
  ratingClass,
  shares,
  snippet,
  VITALS,
  type Breakdown,
  type BrowserResponse,
  type RouteVitals,
} from "../lib/browser";
import { errClass, fmtAgo, fmtMs, fmtNum, fmtPct, fmtTime } from "../lib/format";
import { useRange, useSearchParams, useSetSearch } from "../lib/hooks";
import { apiRange, resolveRange } from "../lib/time";

type Series = [number[], ...(number | null)[][]];

export function BrowserPage() {
  const { range, setRange, refetchInterval } = useRange();
  const search = useSearchParams();
  const setSearch = useSetSearch();
  const service = typeof search.service === "string" ? search.service : "";
  const r = apiRange(range);
  const q = useQuery({
    queryKey: ["browser", service, r],
    queryFn: () => api.get<BrowserResponse>("/browser", { ...r, service }),
    refetchInterval,
  });
  const [fromMs, toMs] = resolveRange(range);
  const xRange = useMemo<[number, number]>(() => [fromMs / 1000, toMs / 1000], [fromMs, toMs]);
  const onSelect = useMemo(
    () => (a: number, b: number) => setRange({ from: Math.round(a * 1000), to: Math.round(b * 1000) }),
    [setRange],
  );
  const charts = useMemo(() => {
    const pts = q.data?.overview.loads ?? [];
    const t = pts.map((p) => Date.parse(p.time) / 1000);
    return {
      loads: [t, pts.map((p) => p.rate_per_sec * 60)] as Series,
      time: [
        t,
        pts.map((p) => (p.calls ? p.p50_ms : null)),
        pts.map((p) => (p.calls ? p.p95_ms : null)),
      ] as Series,
    };
  }, [q.data]);

  if (q.isPending) {
    return (
      <Page title="Browser">
        <Loading />
      </Page>
    );
  }
  if (q.error) {
    return (
      <Page title="Browser">
        <ErrorBox error={q.error} />
      </Page>
    );
  }
  const { overview: o, errors, js_errors: jsErrors, setup } = q.data;
  const minutes = Math.max(1, (toMs - fromMs) / 60_000);
  const overall = o.vitals.find((v) => v.route === "");
  const lcp = overall?.vitals.lcp;

  return (
    <Page title="Browser">
      <div className="toolbar">
        {o.services.length > 1 && (
          <select
            className="select"
            value={o.service}
            onChange={(e) => setSearch({ service: e.target.value || undefined })}
          >
            {o.services.map((s) => (
              <option key={s} value={s}>
                {s}
              </option>
            ))}
          </select>
        )}
        {o.service && <span className="mono">{o.service}</span>}
        <span className="help">
          Real user monitoring from the nex-rum.js script: page loads, JavaScript errors and Core Web Vitals
          (75th percentile, rated with Google&apos;s thresholds).
        </span>
      </div>

      {!o.services.length ? (
        <>
          <Empty>
            No browser data yet. Add the script below to your site; page views appear here within a minute.
          </Empty>
          <Setup scriptPath={setup.script_path} enabled={setup.enabled} />
        </>
      ) : (
        <>
          <div className="grid cols-4" style={{ marginBottom: 12 }}>
            <Stat
              label="Page loads"
              value={fmtNum(o.totals.loads)}
              hint={`${(o.totals.loads / minutes).toFixed(1)} per minute`}
            />
            <Stat
              label="JavaScript errors"
              value={fmtNum(jsErrors)}
              cls={o.totals.loads ? errClass(jsErrors / o.totals.loads) : ""}
              hint={o.totals.loads ? `${(jsErrors / o.totals.loads).toFixed(2)} per page load` : ""}
            />
            <Stat
              label="Page load p75"
              value={o.totals.loads ? fmtMs(o.totals.p75_ms) : "–"}
              hint={o.totals.loads ? `p50 ${fmtMs(o.totals.p50_ms)} · p95 ${fmtMs(o.totals.p95_ms)}` : ""}
            />
            <Stat
              label="LCP p75"
              value={lcp ? fmtVital("lcp", lcp.p75) : "–"}
              cls={lcp ? ratingClass(rate("lcp", lcp.p75)) : ""}
              hint={lcp ? rate("lcp", lcp.p75).replace("-", " ") : "no samples"}
            />
          </div>

          <div className="grid cols-2" style={{ marginBottom: 12 }}>
            <Panel title="Page loads" sub="per minute">
              <Chart
                data={charts.loads}
                series={[{ label: "loads/min", fill: true }]}
                yMin={0}
                yFormat={(v) => v.toFixed(v < 10 ? 1 : 0)}
                xRange={xRange}
                onSelect={onSelect}
              />
            </Panel>
            <Panel title="Page load time">
              <Chart
                data={charts.time}
                series={[{ label: "p50" }, { label: "p95", color: 2 }]}
                yMin={0}
                yFormat={fmtMs}
                xRange={xRange}
                onSelect={onSelect}
              />
            </Panel>
          </div>

          <Panel title="Core Web Vitals" sub="p75 · good / needs improvement / poor" bodyClass="">
            {!o.vitals.length ? (
              <Empty>No vitals yet: they are sent when a visitor leaves or hides the page.</Empty>
            ) : (
              <VitalsTable rows={o.vitals} />
            )}
          </Panel>

          <div className="grid cols-2" style={{ margin: "12px 0" }}>
            <Panel title="Slowest pages" sub="by p75 load time" bodyClass="">
              {!o.pages.length ? (
                <Empty>No page loads in this range.</Empty>
              ) : (
                <table className="data">
                  <thead>
                    <tr>
                      <th>Route</th>
                      <th className="num">Loads</th>
                      <th className="num">p75</th>
                      <th className="num">p95</th>
                      <th className="num">With errors</th>
                    </tr>
                  </thead>
                  <tbody>
                    {o.pages.slice(0, 15).map((p) => (
                      <tr key={p.route}>
                        <td className="mono truncate" style={{ maxWidth: 260 }} title={p.route}>
                          {p.route}
                        </td>
                        <td className="num">{fmtNum(p.loads)}</td>
                        <td className="num">{fmtMs(p.p75_ms)}</td>
                        <td className="num">{fmtMs(p.p95_ms)}</td>
                        <td className={`num ${errClass(p.error_rate)}`}>{fmtPct(p.error_rate)}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              )}
            </Panel>
            <Panel title="Top JavaScript errors" bodyClass="">
              {!errors.length ? (
                <Empty>No JavaScript errors in this range.</Empty>
              ) : (
                <table className="data">
                  <thead>
                    <tr>
                      <th className="num">Count</th>
                      <th>Message pattern</th>
                      <th className="num">Last seen</th>
                    </tr>
                  </thead>
                  <tbody>
                    {errors.map((e) => (
                      <tr key={e.fingerprint}>
                        <td className="num">{fmtNum(e.count)}</td>
                        <td>
                          <Link
                            className="mono"
                            to="/logs"
                            search={(p: Record<string, unknown>) => ({
                              range: p.range,
                              from: p.from,
                              to: p.to,
                              q: `service:${e.service} fp:${e.fingerprint}`,
                            })}
                          >
                            {e.template || "(pattern not flushed yet)"}
                          </Link>
                        </td>
                        <td className="num faint nowrap">{fmtAgo(e.last_seen)}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              )}
            </Panel>
          </div>

          <div className="grid cols-3" style={{ marginBottom: 12 }}>
            <Panel title="Browsers">
              <Bars items={o.browsers} />
            </Panel>
            <Panel title="Operating systems">
              <Bars items={o.os} />
            </Panel>
            <Panel title="Devices">
              <Bars items={o.devices} />
            </Panel>
          </div>

          <Panel
            title="Slowest page views"
            sub="open one to see its fetch calls and backend spans"
            bodyClass=""
          >
            {!o.slowest.length ? (
              <Empty>No page loads in this range.</Empty>
            ) : (
              <table className="data">
                <thead>
                  <tr>
                    <th>Time</th>
                    <th>Route</th>
                    <th className="num">Load time</th>
                    <th>Browser</th>
                    <th>Trace</th>
                  </tr>
                </thead>
                <tbody>
                  {o.slowest.map((p) => (
                    <tr key={p.trace_id + p.start}>
                      <td className="faint nowrap">{fmtTime(p.start)}</td>
                      <td className="mono">{p.route}</td>
                      <td className="num">{fmtMs(p.duration_ms)}</td>
                      <td>{p.browser}</td>
                      <td>
                        <Link to="/traces/$id" params={{ id: p.trace_id }} search={{}}>
                          {p.linked ? "trace with backend spans" : "trace"}
                        </Link>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
          </Panel>

          <div style={{ marginTop: 12 }}>
            <Setup scriptPath={setup.script_path} enabled={setup.enabled} />
          </div>
        </>
      )}
    </Page>
  );
}

function VitalsTable({ rows }: { rows: RouteVitals[] }) {
  return (
    <table className="data">
      <thead>
        <tr>
          <th>Route</th>
          {VITALS.map((v) => (
            <th key={v.key} className="num" title={v.title}>
              {v.label}
            </th>
          ))}
          <th className="num">Samples</th>
        </tr>
      </thead>
      <tbody>
        {rows.slice(0, 20).map((row) => (
          <tr key={row.route || "(all)"}>
            <td className="mono">{row.route || <strong>All pages</strong>}</td>
            {VITALS.map(({ key }) => {
              const s = row.vitals[key];
              if (!s)
                return (
                  <td key={key} className="num faint">
                    –
                  </td>
                );
              const rt = rate(key, s.p75);
              return (
                <td key={key} className={`num ${ratingClass(rt)}`} title={rt.replace("-", " ")}>
                  {fmtVital(key, s.p75)}
                </td>
              );
            })}
            <td className="num faint">
              {fmtNum(Math.max(...Object.values(row.vitals).map((s) => s?.count ?? 0)))}
            </td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

function Bars({ items }: { items: Breakdown[] }) {
  const rows = shares(items);
  if (!rows.length) return <Empty>No page loads.</Empty>;
  return (
    <div>
      {rows.map((b) => (
        <div key={b.name} style={{ marginBottom: 6 }}>
          <div style={{ display: "flex", justifyContent: "space-between", fontSize: 12 }}>
            <span>{b.name}</span>
            <span className="faint">
              {fmtPct(b.share)} · {fmtNum(b.count)}
            </span>
          </div>
          <div style={{ height: 4, background: "var(--border)", borderRadius: 2 }}>
            <div
              style={{ width: `${b.share * 100}%`, height: 4, background: "var(--c1)", borderRadius: 2 }}
            />
          </div>
        </div>
      ))}
    </div>
  );
}

function Setup({ scriptPath, enabled }: { scriptPath: string; enabled: boolean }) {
  const tag = snippet(window.location.origin, scriptPath);
  const [copied, setCopied] = useState(false);
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(tag);
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    } catch {
      // clipboard unavailable (plain HTTP): the text can still be selected
    }
  };
  return (
    <Panel
      title="Set up"
      sub="add the script to every page of your site"
      actions={
        <button className="btn" onClick={() => void copy()}>
          {copied ? "Copied" : "Copy"}
        </button>
      }
    >
      {!enabled && (
        <div className="error-box" style={{ marginBottom: 8 }}>
          Browser monitoring is disabled on this server (server.rum.enabled).
        </div>
      )}
      <ol className="help" style={{ margin: 0, paddingLeft: 18 }}>
        <li>
          Create a browser token for your site&apos;s origin on the server:{" "}
          <code>
            nexctl token create --kind browser --name shop --service shop-web --origin
            https://shop.example.com
          </code>
        </li>
        <li>
          Put the script tag in your pages, with the token in place of the placeholder (browser tokens are
          public and can only send browser data):
        </li>
      </ol>
      <pre className="stack">{tag}</pre>
      <p className="help">
        Same-origin <code>fetch</code>/XHR calls get a <code>traceparent</code> header so backend traces join
        the page view; add <code>data-trace-origins=&quot;https://api.example.com&quot;</code> for API hosts
        on other origins (they must allow that header in CORS). Options, privacy and what is collected:{" "}
        <code>docs/browser.md</code>.
      </p>
    </Panel>
  );
}
