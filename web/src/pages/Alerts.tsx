import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { api } from "../api/client";
import type {
  AlertChannel,
  AlertNotification,
  AlertRule,
  FiringAlert,
  IncidentListItem,
  Silence,
  UptimeCheck,
} from "../api/types";
import { Page } from "../components/Layout";
import { Empty, ErrorBox, Loading, Panel, Stat } from "../components/common";
import { ChannelEditor, RuleEditor, SilenceEditor, useAction, useIsAdmin } from "../components/AlertForms";
import {
  CHANNEL_LABEL,
  channelTarget,
  describeMatchers,
  describeWeekly,
  fmtRuleValue,
  silenceStatus,
} from "../lib/alerts";
import { fmtAgo, fmtTime } from "../lib/format";
import { useSearchParams, useSetSearch } from "../lib/hooks";

const TABS = [
  ["firing", "Firing"],
  ["rules", "Rules"],
  ["silences", "Silences"],
  ["channels", "Channels"],
  ["log", "Notification log"],
] as const;
type Tab = (typeof TABS)[number][0];

const REFRESH = 30_000;

function useChannels() {
  return useQuery({
    queryKey: ["alerts", "channels"],
    queryFn: () => api.get<{ channels: AlertChannel[] }>("/alerts/channels"),
    refetchInterval: REFRESH,
  });
}

function useRules() {
  return useQuery({
    queryKey: ["alerts", "rules"],
    queryFn: () => api.get<{ rules: AlertRule[] }>("/alerts/rules"),
    refetchInterval: REFRESH,
  });
}

const BADGE: Record<string, string> = {
  pending: "inc-warning",
  scheduled: "inc-warning",
  waiting: "inc-warning",
  ok: "inc-resolved",
  up: "inc-resolved",
  active: "inc-resolved",
  sent: "inc-resolved",
  failed: "inc-critical",
  dropped: "inc-critical",
};

const SEVERITY_BADGE: Record<string, string> = {
  info: "inc-info",
  warning: "inc-warning",
  critical: "inc-critical",
};

/** A badge for an alert state; firing/down take the severity's colour. */
export function StateBadge({ state, severity }: { state: string; severity?: string }) {
  const cls =
    state === "firing" || state === "down"
      ? (SEVERITY_BADGE[severity ?? ""] ?? "inc-critical")
      : BADGE[state];
  return <span className={`badge ${cls ?? ""}`}>{state.toUpperCase()}</span>;
}

export function AlertsPage() {
  const search = useSearchParams();
  const setSearch = useSetSearch();
  const tab: Tab = TABS.some(([t]) => t === search.tab) ? (search.tab as Tab) : "firing";
  return (
    <Page title="Alerts" noTime>
      <div className="toolbar">
        <div className="seg">
          {TABS.map(([t, label]) => (
            <button
              key={t}
              className={`btn ${tab === t ? "active" : ""}`}
              onClick={() => setSearch({ tab: t === "firing" ? undefined : t })}
            >
              {label}
            </button>
          ))}
        </div>
      </div>
      {tab === "firing" && <FiringTab />}
      {tab === "rules" && <RulesTab />}
      {tab === "silences" && <SilencesTab />}
      {tab === "channels" && <ChannelsTab />}
      {tab === "log" && <LogTab />}
    </Page>
  );
}

// ------------------------------------------------------------------ firing

function FiringTab() {
  const firing = useQuery({
    queryKey: ["alerts", "firing"],
    queryFn: () => api.get<{ rules: FiringAlert[]; uptime: UptimeCheck[] }>("/alerts/firing"),
    refetchInterval: REFRESH,
  });
  const rules = useRules();
  const incidents = useQuery({
    queryKey: ["incidents", "open-count"],
    queryFn: () => api.get<{ incidents: IncidentListItem[] }>("/incidents", { status: "open", limit: 50 }),
    refetchInterval: REFRESH,
  });
  if (firing.isPending) return <Loading />;
  if (firing.error) return <ErrorBox error={firing.error} />;
  const byId = new Map((rules.data?.rules ?? []).map((r) => [r.id, r]));
  const list = firing.data.rules;
  const down = firing.data.uptime;
  const openIncidents = incidents.data?.incidents.length ?? 0;
  return (
    <>
      <div className="grid cols-3" style={{ marginBottom: 12 }}>
        <Stat
          label="Firing rules"
          value={list.filter((f) => f.state === "firing").length}
          cls={list.length ? "err" : "ok"}
        />
        <Stat label="Failing uptime checks" value={down.length} cls={down.length ? "err" : "ok"} />
        <Stat
          label="Open incidents"
          value={
            <Link to="/incidents" search={{ status: "open" }}>
              {openIncidents}
            </Link>
          }
          cls={openIncidents ? "warn" : "ok"}
        />
      </div>
      <Panel
        title="Alert rules"
        sub="pending series fire once their condition has held for the rule's “for” time"
        bodyClass=""
      >
        {!list.length ? (
          <Empty>No rule is firing or pending.</Empty>
        ) : (
          <table className="data">
            <thead>
              <tr>
                <th>State</th>
                <th>Rule</th>
                <th>Series</th>
                <th className="num">Value</th>
                <th className="num">Since</th>
              </tr>
            </thead>
            <tbody>
              {list.map((f) => {
                const rule = byId.get(f.rule_id);
                return (
                  <tr key={`${f.rule_id}/${f.key}`}>
                    <td>
                      <StateBadge state={f.state} severity={f.severity} />
                    </td>
                    <td>
                      {f.rule}
                      {rule && <div className="help">{rule.condition}</div>}
                    </td>
                    <td className="mono">{f.key || "–"}</td>
                    <td className="num">{rule ? fmtRuleValue(rule, f.value) : f.value}</td>
                    <td className="num faint nowrap" title={f.since}>
                      {fmtAgo(f.since)}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </Panel>
      <div style={{ height: 12 }} />
      <Panel title="Uptime checks" bodyClass="">
        {!down.length ? (
          <Empty>All uptime checks are passing.</Empty>
        ) : (
          <table className="data">
            <thead>
              <tr>
                <th>State</th>
                <th>Check</th>
                <th>Problem</th>
                <th className="num">Since</th>
              </tr>
            </thead>
            <tbody>
              {down.map((c) => (
                <tr key={c.id}>
                  <td>
                    <StateBadge state={c.status === "down" ? "down" : "pending"} severity={c.severity} />
                  </td>
                  <td>
                    <Link to="/uptime" search={{ check: c.id }}>
                      {c.name}
                    </Link>
                  </td>
                  <td className="muted">
                    {c.status === "down"
                      ? c.last_error
                      : `certificate expires in ${c.cert_days_left ?? "?"} days`}
                  </td>
                  <td className="num faint nowrap">{c.status_since ? fmtAgo(c.status_since) : "–"}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Panel>
    </>
  );
}

// ------------------------------------------------------------------- rules

function RulesTab() {
  const admin = useIsAdmin();
  const rules = useRules();
  const channels = useChannels();
  const qc = useQueryClient();
  const del = useAction();
  const [editing, setEditing] = useState<AlertRule | "new" | null>(null);

  const remove = (r: AlertRule) => {
    if (!window.confirm(`Delete rule “${r.name}”? Firing alerts are resolved.`)) return;
    void del.run(async () => {
      await api.del(`/alerts/rules/${r.id}`);
      await qc.invalidateQueries({ queryKey: ["alerts"] });
    });
  };

  return (
    <>
      {editing ? (
        <RuleEditor
          key={editing === "new" ? "new" : editing.id}
          rule={editing === "new" ? undefined : editing}
          channels={channels.data?.channels ?? []}
          onDone={() => setEditing(null)}
        />
      ) : (
        <div className="toolbar">
          {admin && (
            <button className="btn primary" onClick={() => setEditing("new")}>
              New rule
            </button>
          )}
          <span className="help">
            Rules are evaluated every minute on the 1-minute rollups (request rate, errors, latency, metrics)
            and the log store. Notifications go to the rule's channels when a series starts firing and when it
            recovers.
          </span>
        </div>
      )}
      {del.error && <div className="error-box">{del.error}</div>}
      <Panel title="Alert rules" bodyClass="">
        {rules.isPending ? (
          <Loading />
        ) : rules.error ? (
          <ErrorBox error={rules.error} />
        ) : !rules.data.rules.length ? (
          <Empty>No alert rules yet.</Empty>
        ) : (
          <table className="data">
            <thead>
              <tr>
                <th>State</th>
                <th>Rule</th>
                <th>Severity</th>
                <th>Channels</th>
                <th className="num">Evaluated</th>
                {admin && <th />}
              </tr>
            </thead>
            <tbody>
              {rules.data.rules.map((r) => {
                const firing = r.states.filter((s) => s.state === "firing").length;
                const state = !r.enabled
                  ? "disabled"
                  : firing
                    ? "firing"
                    : r.states.length
                      ? "pending"
                      : "ok";
                return (
                  <tr key={r.id}>
                    <td>
                      <StateBadge state={state} severity={r.severity} />
                      {firing > 1 && <span className="faint"> ×{firing}</span>}
                    </td>
                    <td>
                      {r.name}
                      <div className="help mono">{r.condition}</div>
                    </td>
                    <td>{r.severity}</td>
                    <td className="mono">{r.channels.join(", ") || <span className="faint">none</span>}</td>
                    <td className="num nowrap">
                      {r.last_eval ? (
                        r.last_eval.error ? (
                          <span className="err" title={r.last_eval.error}>
                            error
                          </span>
                        ) : (
                          <span className="faint">{fmtAgo(r.last_eval.at)}</span>
                        )
                      ) : (
                        <span className="faint">–</span>
                      )}
                    </td>
                    {admin && (
                      <td className="num nowrap">
                        <button className="btn" onClick={() => setEditing(r)}>
                          Edit
                        </button>{" "}
                        <button className="btn" onClick={() => remove(r)} disabled={del.busy}>
                          Delete
                        </button>
                      </td>
                    )}
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </Panel>
    </>
  );
}

// ---------------------------------------------------------------- silences

function SilencesTab() {
  const admin = useIsAdmin();
  const [all, setAll] = useState(false);
  const [editing, setEditing] = useState<Silence | "new" | null>(null);
  const qc = useQueryClient();
  const del = useAction();
  const list = useQuery({
    queryKey: ["alerts", "silences", all],
    queryFn: () => api.get<{ silences: Silence[] }>("/alerts/silences", { all }),
    refetchInterval: REFRESH,
  });
  const remove = (s: Silence) =>
    void del.run(async () => {
      await api.del(`/alerts/silences/${s.id}`);
      await qc.invalidateQueries({ queryKey: ["alerts"] });
    });

  return (
    <>
      {editing ? (
        <SilenceEditor
          key={editing === "new" ? "new" : editing.id}
          silence={editing === "new" ? undefined : editing}
          onDone={() => setEditing(null)}
        />
      ) : (
        <div className="toolbar">
          {admin && (
            <button className="btn primary" onClick={() => setEditing("new")}>
              New silence
            </button>
          )}
          <label className="check">
            <input type="checkbox" checked={all} onChange={(e) => setAll(e.target.checked)} /> Show ended
          </label>
          <span className="help">
            Silenced notifications are recorded in the log but not sent. Use a weekly window for recurring
            maintenance.
          </span>
        </div>
      )}
      {del.error && <div className="error-box">{del.error}</div>}
      <Panel title="Silences" bodyClass="">
        {list.isPending ? (
          <Loading />
        ) : list.error ? (
          <ErrorBox error={list.error} />
        ) : !list.data.silences.length ? (
          <Empty>No silences.</Empty>
        ) : (
          <table className="data">
            <thead>
              <tr>
                <th>Status</th>
                <th>Mutes</th>
                <th>When</th>
                <th>Comment</th>
                <th>By</th>
                {admin && <th />}
              </tr>
            </thead>
            <tbody>
              {list.data.silences.map((s) => (
                <tr key={s.id}>
                  <td>
                    <StateBadge state={silenceStatus(s)} />
                  </td>
                  <td>{describeMatchers(s)}</td>
                  <td className="nowrap">
                    {s.weekly && <div>{describeWeekly(s.weekly)}</div>}
                    <span className={s.weekly ? "help" : ""}>
                      {fmtTime(s.starts_at).slice(0, 16)} →{" "}
                      {s.ends_at ? fmtTime(s.ends_at).slice(0, 16) : "no end"}
                    </span>
                  </td>
                  <td className="muted">{s.comment || "–"}</td>
                  <td className="faint">{s.created_by || "–"}</td>
                  {admin && (
                    <td className="num nowrap">
                      <button className="btn" onClick={() => setEditing(s)}>
                        Edit
                      </button>{" "}
                      <button className="btn" onClick={() => remove(s)} disabled={del.busy}>
                        Delete
                      </button>
                    </td>
                  )}
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Panel>
    </>
  );
}

// ---------------------------------------------------------------- channels

function ChannelsTab() {
  const admin = useIsAdmin();
  const channels = useChannels();
  const qc = useQueryClient();
  const act = useAction();
  const [editing, setEditing] = useState<AlertChannel | "new" | null>(null);
  const [tested, setTested] = useState<Record<string, { ok: boolean; error?: string }>>({});

  const test = (c: AlertChannel) =>
    void act.run(async () => {
      const res = await api.post<{ ok: boolean; error?: string }>(
        `/alerts/channels/${encodeURIComponent(c.name)}/test`,
        {},
      );
      setTested((t) => ({ ...t, [c.name]: res }));
      await qc.invalidateQueries({ queryKey: ["alerts", "log"] });
    });
  const remove = (c: AlertChannel) => {
    if (!window.confirm(`Delete channel “${c.name}”? Rules that use it stop sending there.`)) return;
    void act.run(async () => {
      await api.del(`/alerts/channels/${encodeURIComponent(c.name)}`);
      await qc.invalidateQueries({ queryKey: ["alerts"] });
    });
  };

  return (
    <>
      {editing ? (
        <ChannelEditor
          key={editing === "new" ? "new" : editing.name}
          channel={editing === "new" ? undefined : editing}
          onDone={() => setEditing(null)}
        />
      ) : (
        <div className="toolbar">
          {admin && (
            <button className="btn primary" onClick={() => setEditing("new")}>
              Add channel
            </button>
          )}
          <span className="help">
            Channels from nex.yaml are read-only here. Secrets are never shown again after saving.
          </span>
        </div>
      )}
      {act.error && <div className="error-box">{act.error}</div>}
      <Panel title="Notification channels" bodyClass="">
        {channels.isPending ? (
          <Loading />
        ) : channels.error ? (
          <ErrorBox error={channels.error} />
        ) : !channels.data.channels.length ? (
          <Empty>No channels yet. Add Slack, Discord, Teams, PagerDuty, email or a webhook.</Empty>
        ) : (
          <table className="data">
            <thead>
              <tr>
                <th>Name</th>
                <th>Type</th>
                <th>Destination</th>
                <th>Incidents</th>
                <th>Source</th>
                {admin && <th />}
              </tr>
            </thead>
            <tbody>
              {channels.data.channels.map((c) => {
                const t = tested[c.name];
                return (
                  <tr key={c.name}>
                    <td className="mono">
                      {c.name} {!c.enabled && <span className="faint">(disabled)</span>}
                    </td>
                    <td>{CHANNEL_LABEL[c.type]}</td>
                    <td className="muted">{channelTarget(c)}</td>
                    <td>{c.incidents ? "yes" : <span className="faint">no</span>}</td>
                    <td className="faint">{c.source === "config" ? "nex.yaml" : "dashboard"}</td>
                    {admin && (
                      <td className="num nowrap">
                        {t && (
                          <span className={t.ok ? "ok" : "err"} title={t.error}>
                            {t.ok ? "sent ✓ " : `failed: ${t.error} `}
                          </span>
                        )}
                        <button className="btn" onClick={() => test(c)} disabled={act.busy}>
                          Test
                        </button>
                        {c.source === "api" && (
                          <>
                            {" "}
                            <button className="btn" onClick={() => setEditing(c)}>
                              Edit
                            </button>{" "}
                            <button className="btn" onClick={() => remove(c)} disabled={act.busy}>
                              Delete
                            </button>
                          </>
                        )}
                      </td>
                    )}
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </Panel>
    </>
  );
}

// --------------------------------------------------------------------- log

function LogTab() {
  const log = useQuery({
    queryKey: ["alerts", "log"],
    queryFn: () => api.get<{ notifications: AlertNotification[] }>("/alerts/notifications", { limit: 200 }),
    refetchInterval: REFRESH,
  });
  return (
    <Panel title="Recent notifications" sub="kept for 30 days" bodyClass="">
      {log.isPending ? (
        <Loading />
      ) : log.error ? (
        <ErrorBox error={log.error} />
      ) : !log.data.notifications.length ? (
        <Empty>Nothing has been sent yet.</Empty>
      ) : (
        <table className="data">
          <thead>
            <tr>
              <th className="num">Time</th>
              <th>Status</th>
              <th>Channel</th>
              <th>Alert</th>
              <th>Event</th>
            </tr>
          </thead>
          <tbody>
            {log.data.notifications.map((n) => (
              <tr key={n.id}>
                <td className="num faint nowrap" title={n.time}>
                  {fmtAgo(n.time)}
                </td>
                <td>
                  <StateBadge state={n.status} />
                  {n.error && <div className="help err">{n.error}</div>}
                </td>
                <td className="mono">{n.channel}</td>
                <td>{n.title}</td>
                <td className="faint">
                  {n.kind} {n.state}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </Panel>
  );
}
