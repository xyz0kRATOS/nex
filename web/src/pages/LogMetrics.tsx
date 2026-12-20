import { useState, type FormEvent } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { api } from "../api/client";
import type { LogMetric } from "../api/types";
import { Page } from "../components/Layout";
import { Empty, ErrorBox, Loading, Panel } from "../components/common";
import { useMe } from "../lib/auth";

export function LogMetricsPage() {
  const me = useMe();
  const qc = useQueryClient();
  const isAdmin = me.data?.role === "admin";
  const [f, setF] = useState({ name: "", query: "", group_by_service: true, description: "" });
  const list = useQuery({
    queryKey: ["log-metrics"],
    queryFn: () => api.get<{ log_metrics: LogMetric[] }>("/log-metrics"),
  });
  const create = useMutation({
    mutationFn: () => api.post<LogMetric>("/log-metrics", f),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ["log-metrics"] });
      void qc.invalidateQueries({ queryKey: ["metric-names"] });
      setF({ name: "", query: "", group_by_service: true, description: "" });
    },
  });
  const remove = useMutation({
    mutationFn: (id: number) => api.del(`/log-metrics/${id}`),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ["log-metrics"] }),
  });

  return (
    <Page
      title={
        <>
          <Link to="/metrics" search={(p: Record<string, unknown>) => p} className="muted">
            Metrics
          </Link>
          <span className="faint">/</span>
          <span>Log-based metrics</span>
        </>
      }
      noTime
    >
      <p className="help" style={{ marginTop: 0 }}>
        A log-based metric counts the records matching a log search, per minute, as the metric{" "}
        <code>log.&lt;name&gt;</code> (optionally one series per service). Counting happens as logs arrive, so
        it works in Metrics, dashboards and alerts like any other metric. Only records received after the
        metric is defined are counted. Chart it with <code>agg=sum</code> (records per bucket) or{" "}
        <code>rate</code> (per second).
      </p>
      {isAdmin && (
        <Panel title="New log metric">
          <form
            className="stack-narrow"
            style={{
              display: "grid",
              gridTemplateColumns: "200px 1fr auto auto",
              gap: 10,
              alignItems: "end",
            }}
            onSubmit={(e: FormEvent) => {
              e.preventDefault();
              create.mutate();
            }}
          >
            <div className="field">
              <label htmlFor="logmetric-name-log">Name (log.…)</label>
              <input
                id="logmetric-name-log"
                className="input mono"
                placeholder="payment_declined"
                value={f.name}
                onChange={(e) => setF({ ...f, name: e.target.value })}
              />
            </div>
            <div className="field">
              <label htmlFor="logmetric-log-search">Log search</label>
              <input
                id="logmetric-log-search"
                className="input mono"
                placeholder='service:checkout "payment declined"'
                value={f.query}
                onChange={(e) => setF({ ...f, query: e.target.value })}
              />
            </div>
            <label
              className="muted"
              style={{ display: "flex", gap: 6, alignItems: "center", paddingBottom: 6 }}
            >
              <input
                type="checkbox"
                checked={f.group_by_service}
                onChange={(e) => setF({ ...f, group_by_service: e.target.checked })}
              />
              per service
            </label>
            <button className="btn primary" type="submit" disabled={!f.name || !f.query || create.isPending}>
              Create
            </button>
          </form>
          {create.error && <ErrorBox error={create.error} />}
        </Panel>
      )}
      <div style={{ marginTop: 12 }}>
        <Panel title="Defined log metrics" bodyClass="">
          {list.isPending ? (
            <Loading />
          ) : list.error ? (
            <ErrorBox error={list.error} />
          ) : !list.data.log_metrics.length ? (
            <Empty>None yet.</Empty>
          ) : (
            <table className="data">
              <thead>
                <tr>
                  <th>Metric</th>
                  <th>Search</th>
                  <th>Series</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {list.data.log_metrics.map((m) => (
                  <tr key={m.id}>
                    <td>
                      <Link
                        to="/metrics"
                        search={{ name: m.metric, agg: "sum", group_by: m.group_by_service ? "service" : "" }}
                        className="mono"
                      >
                        {m.metric}
                      </Link>
                    </td>
                    <td>
                      <Link to="/logs" search={{ q: m.query }} className="mono">
                        {m.query}
                      </Link>
                    </td>
                    <td className="faint">{m.group_by_service ? "per service" : "one"}</td>
                    <td className="num">
                      {isAdmin && (
                        <button
                          className="btn"
                          onClick={() => {
                            if (window.confirm(`Delete ${m.metric}? Counted data stays until retention.`))
                              remove.mutate(m.id);
                          }}
                        >
                          Delete
                        </button>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
          {remove.error && <ErrorBox error={remove.error} />}
        </Panel>
      </div>
    </Page>
  );
}
