// Admin pages (docs/admin.md): users, API tokens, the audit log and the
// effective settings. The server enforces admin access; these pages only
// hide themselves from viewers.
import { useId, useState, type FormEvent, type ReactNode } from "react";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, buildUrl } from "../api/client";
import type {
  AdminSettings,
  AdminUser,
  ApiToken,
  AuditPage,
  TokenKind,
  TokenRates,
  User,
} from "../api/types";
import { Page } from "../components/Layout";
import { Empty, ErrorBox, Loading, Panel, Stat } from "../components/common";
import { useMe } from "../lib/auth";
import { fmtAgo, fmtDuration, fmtTime } from "../lib/format";
import {
  auditParams,
  describeAudit,
  flattenSettings,
  fmtTokenRates,
  parseTokenRate,
  rateInput,
  type AuditFilters,
} from "../lib/admin";

/** Renders children for admins; others see an explanation. */
function AdminOnly({ title, children }: { title: string; children: ReactNode }) {
  const me = useMe();
  if (me.isPending) return <Loading />;
  if (me.data?.role !== "admin")
    return (
      <Page title={title} noTime>
        <Empty>Only admins can open this page.</Empty>
      </Page>
    );
  return <>{children}</>;
}

/** A secret shown once, with a copy button. */
function SecretReveal({
  title,
  secret,
  children,
  onDone,
}: {
  title: string;
  secret: string;
  children?: ReactNode;
  onDone: () => void;
}) {
  const [copied, setCopied] = useState(false);
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(secret);
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    } catch {
      window.prompt("Copy this value", secret);
    }
  };
  return (
    <div className="banner secret-reveal" role="status">
      <div style={{ fontWeight: 600 }}>{title}</div>
      <div className="help" style={{ margin: "4px 0 8px" }}>
        Copy it now: it is not stored and can't be shown again.
      </div>
      <div style={{ display: "flex", gap: 8, alignItems: "center" }}>
        <code className="secret-value mono">{secret}</code>
        <button className="btn primary" type="button" onClick={() => void copy()}>
          {copied ? "✓ Copied" : "Copy"}
        </button>
        <button className="btn" type="button" onClick={onDone}>
          Done
        </button>
      </div>
      {children}
    </div>
  );
}

// ------------------------------------------------------------------ users ---

export function AdminUsersPage() {
  return (
    <AdminOnly title="Users">
      <UsersInner />
    </AdminOnly>
  );
}

function UsersInner() {
  const me = useMe();
  const qc = useQueryClient();
  const [f, setF] = useState({ email: "", role: "viewer", password: "" });
  const [reveal, setReveal] = useState<{ title: string; secret: string } | null>(null);
  const [actionError, setActionError] = useState<unknown>(null);
  const list = useQuery({
    queryKey: ["admin-users"],
    queryFn: () => api.get<{ users: AdminUser[] }>("/admin/users"),
  });
  const refresh = () => void qc.invalidateQueries({ queryKey: ["admin-users"] });
  const create = useMutation({
    mutationFn: () =>
      api.post<{ user: User; password?: string }>("/admin/users", {
        email: f.email,
        role: f.role,
        password: f.password,
      }),
    onSuccess: (res) => {
      if (res.password) setReveal({ title: `One-time password for ${res.user.email}`, secret: res.password });
      setF({ email: "", role: "viewer", password: "" });
      refresh();
    },
  });
  const act = useMutation({
    mutationFn: (fn: () => Promise<unknown>) => fn(),
    onMutate: () => setActionError(null),
    onError: (err) => setActionError(err),
    onSettled: refresh,
  });

  const setRole = (u: AdminUser, role: string) => {
    const msg =
      role === "admin"
        ? `Make ${u.email} an admin? Admins can manage users, tokens and every setting.`
        : `Make ${u.email} a viewer?${u.id === me.data?.id ? " You will lose access to the admin pages." : ""}`;
    if (!window.confirm(msg)) return;
    act.mutate(() => api.put(`/admin/users/${u.id}/role`, { role }));
  };
  const resetPassword = (u: AdminUser) => {
    const self = u.id === me.data?.id;
    if (
      !window.confirm(
        `Reset the password of ${u.email}? A new password is generated and ${self ? "you are" : "they are"} signed out everywhere.`,
      )
    )
      return;
    act.mutate(async () => {
      const res = await api.post<{ password: string }>(`/admin/users/${u.id}/reset-password`, {});
      setReveal({ title: `New password for ${u.email}`, secret: res.password });
    });
  };
  const revoke = (u: AdminUser) => {
    if (!window.confirm(`Sign ${u.email} out of every session?`)) return;
    act.mutate(() => api.post(`/admin/users/${u.id}/revoke-sessions`, {}));
  };
  const remove = (u: AdminUser) => {
    if (!window.confirm(`Delete ${u.email}? They are signed out and can't sign in again.`)) return;
    act.mutate(() => api.del(`/admin/users/${u.id}`));
  };

  return (
    <Page title="Users" noTime>
      {reveal && <SecretReveal {...reveal} onDone={() => setReveal(null)} />}
      <Panel title="New user">
        <form
          className="stack-narrow"
          style={{ display: "grid", gridTemplateColumns: "1fr 140px 1fr auto", gap: 10, alignItems: "end" }}
          onSubmit={(e: FormEvent) => {
            e.preventDefault();
            create.mutate();
          }}
        >
          <div className="field">
            <label htmlFor="admin-email">Email</label>
            <input
              id="admin-email"
              className="input"
              type="email"
              value={f.email}
              onChange={(e) => setF({ ...f, email: e.target.value })}
            />
          </div>
          <div className="field">
            <label htmlFor="admin-role">Role</label>
            <select
              id="admin-role"
              className="select"
              value={f.role}
              onChange={(e) => setF({ ...f, role: e.target.value })}
            >
              <option value="viewer">viewer</option>
              <option value="admin">admin</option>
            </select>
          </div>
          <div className="field">
            <label htmlFor="admin-password-blank-generate-one">Password (blank: generate one)</label>
            <input
              id="admin-password-blank-generate-one"
              className="input"
              type="password"
              autoComplete="new-password"
              value={f.password}
              onChange={(e) => setF({ ...f, password: e.target.value })}
            />
          </div>
          <button className="btn primary" type="submit" disabled={!f.email || create.isPending}>
            Create
          </button>
        </form>
        {create.error && <ErrorBox error={create.error} />}
      </Panel>
      <div style={{ marginTop: 12 }}>
        <Panel title="Users" sub="viewers can read everything; admins can also change settings" bodyClass="">
          {actionError != null && <ErrorBox error={actionError} />}
          {list.isPending ? (
            <Loading />
          ) : list.error ? (
            <ErrorBox error={list.error} />
          ) : (
            <table className="data">
              <thead>
                <tr>
                  <th>Email</th>
                  <th>Role</th>
                  <th className="num">Sessions</th>
                  <th>Created</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {list.data.users.map((u) => {
                  const self = u.id === me.data?.id;
                  return (
                    <tr key={u.id}>
                      <td>
                        {u.email} {self && <span className="faint">(you)</span>}
                      </td>
                      <td>
                        <select
                          className="select"
                          value={u.role}
                          disabled={act.isPending}
                          onChange={(e) => setRole(u, e.target.value)}
                          aria-label={`Role of ${u.email}`}
                        >
                          <option value="viewer">viewer</option>
                          <option value="admin">admin</option>
                        </select>
                      </td>
                      <td className="num">{u.sessions}</td>
                      <td className="faint" title={fmtTime(u.created_at)}>
                        {fmtAgo(u.created_at)}
                      </td>
                      <td className="num nowrap">
                        <span className="btn-row">
                          <button className="btn" disabled={act.isPending} onClick={() => resetPassword(u)}>
                            Reset password
                          </button>
                          <button
                            className="btn"
                            disabled={act.isPending || u.sessions === 0}
                            onClick={() => revoke(u)}
                          >
                            Sign out everywhere
                          </button>
                          <button
                            className="btn"
                            disabled={act.isPending || self}
                            title={self ? "You can't delete your own account" : undefined}
                            onClick={() => remove(u)}
                          >
                            Delete
                          </button>
                        </span>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          )}
        </Panel>
      </div>
      <p className="help">
        The last admin can't be deleted or made a viewer. Resetting a password signs the user out; changes to
        roles apply on their next request. Every change is recorded in the audit log.
      </p>
    </Page>
  );
}

// ----------------------------------------------------------------- tokens ---

const KIND_HELP: Record<TokenKind, string> = {
  ingest: "agents and SDKs sending telemetry (OTLP, deploy events)",
  read: "scripts and tools reading the query API (Grafana, CI)",
  browser: "the browser monitoring script on a website; public by design",
  backup: "nexctl backup: download backups of all data (POST /api/v1/admin/backup only)",
};

type RateText = Record<keyof TokenRates, string>;
const RATE_KEYS: (keyof TokenRates)[] = ["logs", "spans", "points", "bytes"];
const emptyRates: RateText = { logs: "", spans: "", points: "", bytes: "" };

function parseRates(t: RateText): TokenRates | string {
  const out: Partial<TokenRates> = {};
  for (const k of RATE_KEYS) {
    const v = parseTokenRate(t[k], k === "bytes");
    if (v === null)
      return `${k}: use a positive number${k === "bytes" ? " or size (5MiB)" : ""}, default or unlimited`;
    out[k] = v;
  }
  return out as TokenRates;
}

function RateFields({ value, onChange }: { value: RateText; onChange: (v: RateText) => void }) {
  // Rendered twice at once (new token form, a row being edited): ids must differ.
  const id = useId();
  return (
    <>
      {RATE_KEYS.map((k) => (
        <div className="field" key={k}>
          <label htmlFor={`${id}-${k}`}>
            {k === "bytes" ? "Bytes /s" : `${k[0]!.toUpperCase()}${k.slice(1)} /s`}
          </label>
          <input
            id={`${id}-${k}`}
            className="input mono"
            placeholder="default"
            value={value[k]}
            onChange={(e) => onChange({ ...value, [k]: e.target.value })}
          />
        </div>
      ))}
    </>
  );
}

export function AdminTokensPage() {
  return (
    <AdminOnly title="API tokens">
      <TokensInner />
    </AdminOnly>
  );
}

function TokensInner() {
  const qc = useQueryClient();
  const [f, setF] = useState({ name: "", kind: "ingest" as TokenKind, service: "", origins: "" });
  const [rates, setRates] = useState<RateText>(emptyRates);
  const [formError, setFormError] = useState("");
  const [reveal, setReveal] = useState<{ token: ApiToken; secret: string } | null>(null);
  const [editing, setEditing] = useState<{ id: number; rates: RateText } | null>(null);
  const [showRevoked, setShowRevoked] = useState(false);
  const list = useQuery({
    queryKey: ["admin-tokens"],
    queryFn: () => api.get<{ tokens: ApiToken[] }>("/admin/tokens"),
  });
  const refresh = () => void qc.invalidateQueries({ queryKey: ["admin-tokens"] });
  const create = useMutation({
    mutationFn: (body: unknown) => api.post<{ token: ApiToken; secret: string }>("/admin/tokens", body),
    onSuccess: (res) => {
      setReveal(res);
      setF({ name: "", kind: f.kind, service: "", origins: "" });
      setRates(emptyRates);
      refresh();
    },
  });
  const act = useMutation({
    mutationFn: (fn: () => Promise<unknown>) => fn(),
    onSuccess: () => setEditing(null),
    onSettled: refresh,
  });

  const submit = (e: FormEvent) => {
    e.preventDefault();
    setFormError("");
    const body: Record<string, unknown> = { name: f.name, kind: f.kind };
    if (f.kind === "ingest") {
      const r = parseRates(rates);
      if (typeof r === "string") return setFormError(r);
      if (RATE_KEYS.some((k) => r[k] !== 0)) body.rates = r;
    }
    if (f.kind === "browser") {
      body.service = f.service.trim();
      body.origins = f.origins
        .split(/[\s,]+/)
        .map((s) => s.trim())
        .filter(Boolean);
    }
    create.mutate(body);
  };
  const saveRates = () => {
    if (!editing) return;
    const r = parseRates(editing.rates);
    if (typeof r === "string") return setFormError(r);
    setFormError("");
    act.mutate(() => api.put(`/admin/tokens/${editing.id}/rates`, r));
  };
  const revoke = (t: ApiToken) => {
    if (
      !window.confirm(
        `Revoke ${t.kind} token “${t.name}” (${t.prefix}…)? Anything using it stops working within 30 seconds.`,
      )
    )
      return;
    act.mutate(() => api.del(`/admin/tokens/${t.id}`));
  };

  const tokens = (list.data?.tokens ?? []).filter((t) => showRevoked || !t.revoked);
  const revokedCount = (list.data?.tokens ?? []).filter((t) => t.revoked).length;

  return (
    <Page title="API tokens" noTime>
      {reveal && (
        <SecretReveal
          title={`${reveal.token.kind} token “${reveal.token.name}”`}
          secret={reveal.secret}
          onDone={() => setReveal(null)}
        >
          {reveal.token.kind === "browser" && (
            <div className="help" style={{ marginTop: 8 }}>
              Add it to your pages:{" "}
              <code>{`<script src="${window.location.origin}/rum/nex-rum.js" data-key="${reveal.secret}" async></script>`}</code>
            </div>
          )}
        </SecretReveal>
      )}
      <Panel title="New token">
        <form onSubmit={submit}>
          <div className="form-grid" style={{ padding: 0 }}>
            <div className="field">
              <label htmlFor="admin-name">Name</label>
              <input
                id="admin-name"
                className="input"
                placeholder="web-1"
                value={f.name}
                onChange={(e) => setF({ ...f, name: e.target.value })}
              />
            </div>
            <div className="field">
              <label htmlFor="admin-kind">Kind</label>
              <select
                id="admin-kind"
                className="select"
                value={f.kind}
                onChange={(e) => setF({ ...f, kind: e.target.value as TokenKind })}
              >
                <option value="ingest">ingest</option>
                <option value="read">read</option>
                <option value="browser">browser</option>
                <option value="backup">backup</option>
              </select>
            </div>
            {f.kind === "ingest" && <RateFields value={rates} onChange={setRates} />}
            {f.kind === "browser" && (
              <>
                <div className="field">
                  <label htmlFor="admin-service-default-the-name">Service (default: the name)</label>
                  <input
                    id="admin-service-default-the-name"
                    className="input mono"
                    value={f.service}
                    onChange={(e) => setF({ ...f, service: e.target.value })}
                  />
                </div>
                <div className="field wide">
                  <label htmlFor="admin-allowed-page-origins-blank-any">
                    Allowed page origins (blank: any)
                  </label>
                  <input
                    id="admin-allowed-page-origins-blank-any"
                    className="input mono"
                    placeholder="https://shop.example.com, https://*.example.org"
                    value={f.origins}
                    onChange={(e) => setF({ ...f, origins: e.target.value })}
                  />
                </div>
              </>
            )}
          </div>
          <div style={{ display: "flex", gap: 10, alignItems: "center", marginTop: 10 }}>
            <button className="btn primary" type="submit" disabled={!f.name || create.isPending}>
              Create token
            </button>
            <span className="help" style={{ margin: 0 }}>
              {KIND_HELP[f.kind]}
              {f.kind === "ingest" &&
                ". Rates are per second; blank uses server.limits, “unlimited” lifts it."}
            </span>
          </div>
        </form>
        {formError && <div className="error-box">{formError}</div>}
        {create.error && <ErrorBox error={create.error} />}
      </Panel>
      <div style={{ marginTop: 12 }}>
        <Panel
          title="Tokens"
          bodyClass=""
          actions={
            revokedCount > 0 && (
              <label className="check">
                <input
                  type="checkbox"
                  checked={showRevoked}
                  onChange={(e) => setShowRevoked(e.target.checked)}
                />
                show {revokedCount} revoked
              </label>
            )
          }
        >
          {act.error && <ErrorBox error={act.error} />}
          {list.isPending ? (
            <Loading />
          ) : list.error ? (
            <ErrorBox error={list.error} />
          ) : !tokens.length ? (
            <Empty>No tokens.</Empty>
          ) : (
            <table className="data">
              <thead>
                <tr>
                  <th>Name</th>
                  <th>Kind</th>
                  <th>Prefix</th>
                  <th>Created</th>
                  <th>Last used</th>
                  <th>Limits / browser</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {tokens.map((t) => (
                  <tr key={t.id} className={t.revoked ? "dim" : undefined}>
                    <td>
                      {t.name} {t.revoked && <span className="badge sev-ERROR">revoked</span>}
                    </td>
                    <td>{t.kind}</td>
                    <td className="mono">{t.prefix}…</td>
                    <td className="faint" title={fmtTime(t.created_at)}>
                      {fmtAgo(t.created_at)}
                    </td>
                    <td className="faint">
                      {t.last_used_at.startsWith("0001") ? "never" : fmtAgo(t.last_used_at)}
                    </td>
                    <td>
                      {t.kind === "ingest" &&
                        (editing?.id === t.id ? (
                          <div style={{ display: "grid", gridTemplateColumns: "repeat(4, 90px)", gap: 6 }}>
                            <RateFields
                              value={editing.rates}
                              onChange={(r) => setEditing({ id: t.id, rates: r })}
                            />
                          </div>
                        ) : (
                          <span className="muted">{fmtTokenRates(t.rates)}</span>
                        ))}
                      {t.kind === "browser" && (
                        <span className="muted">
                          service <span className="mono">{t.service}</span> · origins{" "}
                          {t.origins?.length ? t.origins.join(", ") : "any"}
                        </span>
                      )}
                    </td>
                    <td className="num nowrap">
                      {!t.revoked && (
                        <span className="btn-row">
                          {t.kind === "ingest" &&
                            (editing?.id === t.id ? (
                              <>
                                <button className="btn primary" disabled={act.isPending} onClick={saveRates}>
                                  Save
                                </button>
                                <button className="btn" onClick={() => setEditing(null)}>
                                  Cancel
                                </button>
                              </>
                            ) : (
                              <button
                                className="btn"
                                onClick={() =>
                                  setEditing({
                                    id: t.id,
                                    rates: {
                                      logs: rateInput(t.rates.logs),
                                      spans: rateInput(t.rates.spans),
                                      points: rateInput(t.rates.points),
                                      bytes: rateInput(t.rates.bytes),
                                    },
                                  })
                                }
                              >
                                Edit limits
                              </button>
                            ))}
                          <button className="btn" disabled={act.isPending} onClick={() => revoke(t)}>
                            Revoke
                          </button>
                        </span>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </Panel>
      </div>
    </Page>
  );
}

// ------------------------------------------------------------------ audit ---

const ACTIONS = [
  ["", "any action"],
  ["auth", "sign-ins and sign-outs"],
  ["user", "user changes"],
  ["token", "token changes"],
  ["admin.request", "other admin changes"],
] as const;

const SINCE = [
  ["now-24h", "last 24 hours"],
  ["now-7d", "last 7 days"],
  ["now-30d", "last 30 days"],
  ["", "all"],
] as const;

export function AdminAuditPage() {
  return (
    <AdminOnly title="Audit log">
      <AuditInner />
    </AdminOnly>
  );
}

function AuditInner() {
  const [f, setF] = useState<AuditFilters>({ actor: "", action: "", outcome: "", since: "now-7d" });
  const params = auditParams(f);
  const q = useInfiniteQuery({
    queryKey: ["admin-audit", params],
    queryFn: ({ pageParam }) =>
      api.get<AuditPage>("/admin/audit", { ...params, limit: 100, cursor: pageParam || undefined }),
    initialPageParam: 0,
    getNextPageParam: (last) => last.next_cursor || undefined,
  });
  const entries = q.data?.pages.flatMap((p) => p.entries) ?? [];

  return (
    <Page
      title="Audit log"
      noTime
      actions={
        <a className="btn" href={buildUrl("/admin/audit", { ...params, format: "csv" })} download>
          ⤓ CSV
        </a>
      }
    >
      <div className="toolbar">
        <input
          className="input"
          placeholder="actor (email, token, nexctl)"
          value={f.actor}
          onChange={(e) => setF({ ...f, actor: e.target.value })}
        />
        <select className="select" value={f.action} onChange={(e) => setF({ ...f, action: e.target.value })}>
          {ACTIONS.map(([v, label]) => (
            <option key={v} value={v}>
              {label}
            </option>
          ))}
        </select>
        <select
          className="select"
          value={f.outcome}
          onChange={(e) => setF({ ...f, outcome: e.target.value })}
        >
          <option value="">any outcome</option>
          <option value="success">success</option>
          <option value="failure">failure</option>
          <option value="denied">denied</option>
        </select>
        <select className="select" value={f.since} onChange={(e) => setF({ ...f, since: e.target.value })}>
          {SINCE.map(([v, label]) => (
            <option key={v} value={v}>
              {label}
            </option>
          ))}
        </select>
      </div>
      <Panel bodyClass="">
        {q.isPending ? (
          <Loading />
        ) : q.error ? (
          <ErrorBox error={q.error} />
        ) : !entries.length ? (
          <Empty>No entries match.</Empty>
        ) : (
          <table className="data">
            <thead>
              <tr>
                <th>Time</th>
                <th>Actor</th>
                <th>IP</th>
                <th>Action</th>
                <th>What</th>
                <th>Outcome</th>
              </tr>
            </thead>
            <tbody>
              {entries.map((e) => (
                <tr key={e.id}>
                  <td className="mono nowrap">{fmtTime(e.ts)}</td>
                  <td className="truncate" style={{ maxWidth: 220 }} title={`${e.actor_kind} ${e.actor}`}>
                    {e.actor || <span className="faint">{e.actor_kind}</span>}
                  </td>
                  <td className="mono faint">{e.ip || "–"}</td>
                  <td className="mono">{e.action}</td>
                  <td title={e.details ? JSON.stringify(e.details) : undefined}>{describeAudit(e)}</td>
                  <td>
                    <span className={`badge ${e.outcome === "success" ? "sev-INFO" : "sev-ERROR"}`}>
                      {e.outcome}
                    </span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Panel>
      {q.hasNextPage && (
        <div style={{ textAlign: "center", marginTop: 10 }}>
          <button className="btn" disabled={q.isFetchingNextPage} onClick={() => void q.fetchNextPage()}>
            {q.isFetchingNextPage ? "Loading…" : "Load more"}
          </button>
        </div>
      )}
      <p className="help">
        Sign-ins, user and token changes, and every change made by an admin are kept for{" "}
        <code>server.audit.retention</code>. Request bodies and secrets are never recorded.
      </p>
    </Page>
  );
}

// --------------------------------------------------------------- settings ---

export function AdminSettingsPage() {
  return (
    <AdminOnly title="Settings">
      <SettingsInner />
    </AdminOnly>
  );
}

function SettingsInner() {
  const [filter, setFilter] = useState("");
  const q = useQuery({
    queryKey: ["admin-settings"],
    queryFn: () => api.get<AdminSettings>("/admin/settings"),
  });
  if (q.isPending)
    return (
      <Page title="Settings" noTime>
        <Loading />
      </Page>
    );
  if (q.error)
    return (
      <Page title="Settings" noTime>
        <ErrorBox error={q.error} />
      </Page>
    );
  const s = q.data;
  const rows = flattenSettings(s.config).filter(([k, v]) =>
    `${k} ${v}`.toLowerCase().includes(filter.trim().toLowerCase()),
  );
  const uptime = Number(s.status?.uptime_seconds ?? NaN);
  return (
    <Page title="Settings" noTime>
      <div className="grid stack-narrow" style={{ gridTemplateColumns: "repeat(4, 1fr)", marginBottom: 12 }}>
        <Stat label="Version" value={s.build.version} hint={`commit ${s.build.commit}`} />
        <Stat
          label="Built"
          value={s.build.date === "unknown" ? "–" : s.build.date.slice(0, 10)}
          hint={s.build.go_version}
        />
        <Stat label="Platform" value={s.build.platform} />
        <Stat label="Uptime" value={isFinite(uptime) ? fmtDuration(uptime * 1000) : "–"} />
      </div>
      <Panel
        title="Effective configuration"
        sub={
          s.config_file
            ? `from ${s.config_file} and NEX_* variables`
            : "defaults and NEX_* variables (no file)"
        }
        actions={
          <input
            className="input"
            placeholder="filter"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
          />
        }
        bodyClass=""
      >
        <table className="data">
          <tbody>
            {rows.map(([k, v]) => (
              <tr key={k}>
                <td className="mono">{k}</td>
                <td className={`mono ${v === "<redacted>" ? "faint" : ""}`}>{v}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </Panel>
      <p className="help">
        Read-only: change settings in nex.yaml or NEX_* environment variables and restart. Secrets (API keys,
        webhook URLs, passwords) are shown as &lt;redacted&gt;.
      </p>
      {s.status && (
        <Panel title="Status">
          <pre className="stack" style={{ margin: 0 }}>
            {JSON.stringify(s.status, null, 2)}
          </pre>
        </Panel>
      )}
    </Page>
  );
}
