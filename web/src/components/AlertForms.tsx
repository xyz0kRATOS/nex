import { useId, useState, type FormEvent, type ReactNode } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api, ApiError } from "../api/client";
import type {
  AlertChannel,
  AlertRule,
  AlertSeverity,
  ChannelType,
  CheckSpec,
  MetricName,
  RuleSample,
  RuleSpec,
  ServiceSummary,
  Silence,
  SilenceSpec,
  UptimeCheck,
} from "../api/types";
import { useMe } from "../lib/auth";
import {
  CHANNEL_LABEL,
  DAY_NAMES,
  METRIC_AGGS,
  RED_SIGNALS,
  formatLabels,
  fmtRuleValue,
  fromLocalInput,
  isDuration,
  parseLabels,
  ruleProblems,
  splitList,
  toLocalInput,
} from "../lib/alerts";

const REDACTED = "<redacted>";
const SEVERITIES: AlertSeverity[] = ["info", "warning", "critical"];

/** Whether the signed-in user may change alerting settings. */
export function useIsAdmin(): boolean {
  return useMe().data?.role === "admin";
}

/** A labelled form field; children get the input id. */
export function Field({
  label,
  hint,
  wide,
  children,
}: {
  label: string;
  hint?: ReactNode;
  wide?: boolean;
  children: (id: string) => ReactNode;
}) {
  const id = useId();
  return (
    <div className={`field ${wide ? "wide" : ""}`}>
      <label htmlFor={id}>{label}</label>
      {children(id)}
      {hint && <span className="help">{hint}</span>}
    </div>
  );
}

function Check({
  label,
  checked,
  onChange,
}: {
  label: string;
  checked: boolean;
  onChange: (v: boolean) => void;
}) {
  return (
    <label className="check">
      <input type="checkbox" checked={checked} onChange={(e) => onChange(e.target.checked)} /> {label}
    </label>
  );
}

/** Runs an async action, tracking busy state and the error message. */
export function useAction() {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const run = async (fn: () => Promise<unknown>): Promise<boolean> => {
    setBusy(true);
    setError("");
    try {
      await fn();
      return true;
    } catch (e) {
      setError(e instanceof ApiError || e instanceof Error ? e.message : String(e));
      return false;
    } finally {
      setBusy(false);
    }
  };
  return { busy, error, setError, run };
}

function ChannelPicker({
  channels,
  value,
  onChange,
}: {
  channels: AlertChannel[];
  value: string[];
  onChange: (v: string[]) => void;
}) {
  if (!channels.length) return <span className="help">No channels yet: add one on the Channels tab.</span>;
  return (
    <div className="check-row">
      {channels.map((c) => (
        <Check
          key={c.name}
          label={c.name}
          checked={value.includes(c.name)}
          onChange={(on) => onChange(on ? [...value, c.name] : value.filter((n) => n !== c.name))}
        />
      ))}
    </div>
  );
}

function FormActions({
  busy,
  error,
  onCancel,
  children,
}: {
  busy: boolean;
  error: string;
  onCancel: () => void;
  children?: ReactNode;
}) {
  return (
    <div className="form-actions">
      {error && <span className="err">{error}</span>}
      <span className="spacer" />
      {children}
      <button type="button" className="btn" onClick={onCancel}>
        Cancel
      </button>
      <button type="submit" className="btn primary" disabled={busy}>
        {busy ? "Saving…" : "Save"}
      </button>
    </div>
  );
}

// ------------------------------------------------------------------ rules

const NEW_RULE: RuleSpec = {
  name: "",
  kind: "red",
  signal: "p95",
  window: "5m",
  for: "2m",
  op: ">",
  threshold: 500,
  severity: "warning",
  channels: [],
};

/** Create or edit an alert rule, with a live preview. */
export function RuleEditor({
  rule,
  channels,
  onDone,
}: {
  rule?: AlertRule;
  channels: AlertChannel[];
  onDone: () => void;
}) {
  const qc = useQueryClient();
  const [spec, setSpec] = useState<RuleSpec>(() => (rule ? { ...rule } : NEW_RULE));
  const [threshold, setThreshold] = useState(String(rule?.threshold ?? NEW_RULE.threshold));
  const [labels, setLabels] = useState(formatLabels(rule?.labels));
  const [groupBy, setGroupBy] = useState((rule?.group_by ?? []).join(", "));
  const [enabled, setEnabled] = useState(rule?.enabled ?? true);
  const [preview, setPreview] = useState<RuleSample[] | null>(null);
  const save = useAction();
  const prev = useAction();
  const services = useQuery({
    queryKey: ["services", "names"],
    queryFn: () => api.get<{ services: ServiceSummary[] }>("/services", { from: "now-24h", to: "now" }),
    staleTime: 60_000,
  });
  const metrics = useQuery({
    queryKey: ["metrics", "names"],
    queryFn: () => api.get<{ metrics: MetricName[] }>("/metrics"),
    staleTime: 60_000,
    enabled: spec.kind === "metric",
  });
  const set = (patch: Partial<RuleSpec>) => {
    setSpec((s) => ({ ...s, ...patch }));
    setPreview(null);
  };

  const body = (): RuleSpec & { enabled: boolean } => ({
    ...spec,
    threshold: threshold.trim() === "" ? NaN : Number(threshold),
    labels: spec.kind === "metric" ? parseLabels(labels) : undefined,
    group_by: spec.kind === "metric" ? splitList(groupBy) : undefined,
    for: spec.for.trim() || "0s",
    enabled,
  });

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const b = body();
    const problems = ruleProblems(b);
    if (problems.length) {
      save.setError(problems.join(" "));
      return;
    }
    const ok = await save.run(() =>
      rule ? api.put(`/alerts/rules/${rule.id}`, b) : api.post("/alerts/rules", b),
    );
    if (ok) {
      await qc.invalidateQueries({ queryKey: ["alerts"] });
      onDone();
    }
  };

  const runPreview = () =>
    void prev.run(async () => {
      const res = await api.post<{ samples: RuleSample[] }>("/alerts/rules/preview", body());
      setPreview(res.samples);
    });

  const serviceList = useId();
  const metricList = useId();
  return (
    <form className="panel form" onSubmit={(e) => void submit(e)}>
      <div className="panel-head">{rule ? `Edit rule “${rule.name}”` : "New alert rule"}</div>
      <div className="form-grid">
        <Field label="Name">
          {(id) => (
            <input
              id={id}
              className="input"
              value={spec.name}
              onChange={(e) => set({ name: e.target.value })}
              required
            />
          )}
        </Field>
        <Field label="Description" hint="Included in notifications." wide>
          {(id) => (
            <input
              id={id}
              className="input"
              value={spec.description ?? ""}
              onChange={(e) => set({ description: e.target.value })}
            />
          )}
        </Field>
        <Field label="Measure" wide>
          {() => (
            <div className="seg">
              {(
                [
                  ["red", "Service requests"],
                  ["metric", "Metric"],
                  ["log", "Log count"],
                ] as const
              ).map(([k, label]) => (
                <button
                  key={k}
                  type="button"
                  className={`btn ${spec.kind === k ? "active" : ""}`}
                  onClick={() => set({ kind: k, signal: k === "red" ? (spec.signal ?? "p95") : undefined })}
                >
                  {label}
                </button>
              ))}
            </div>
          )}
        </Field>

        {spec.kind === "red" && (
          <>
            <Field label="Service" hint="Empty: every service, each alerting separately.">
              {(id) => (
                <>
                  <input
                    id={id}
                    className="input"
                    list={serviceList}
                    value={spec.service ?? ""}
                    onChange={(e) => set({ service: e.target.value })}
                  />
                  <datalist id={serviceList}>
                    {services.data?.services.map((s) => (
                      <option key={s.name} value={s.name} />
                    ))}
                  </datalist>
                </>
              )}
            </Field>
            <Field label="Operation" hint="Optional, e.g. GET /checkout.">
              {(id) => (
                <input
                  id={id}
                  className="input"
                  value={spec.operation ?? ""}
                  disabled={!spec.service}
                  onChange={(e) => set({ operation: e.target.value })}
                />
              )}
            </Field>
            <Field label="Signal">
              {(id) => (
                <select
                  id={id}
                  className="select"
                  value={spec.signal}
                  onChange={(e) => set({ signal: e.target.value })}
                >
                  {RED_SIGNALS.map((s) => (
                    <option key={s.value} value={s.value}>
                      {s.label}
                    </option>
                  ))}
                </select>
              )}
            </Field>
            <Field label="Minimum requests" hint="Ignore latency/error rate below this many requests.">
              {(id) => (
                <input
                  id={id}
                  className="input"
                  type="number"
                  min={0}
                  value={spec.min_calls ?? 0}
                  onChange={(e) => set({ min_calls: Number(e.target.value) || 0 })}
                />
              )}
            </Field>
          </>
        )}

        {spec.kind === "metric" && (
          <>
            <Field label="Metric">
              {(id) => (
                <>
                  <input
                    id={id}
                    className="input mono"
                    list={metricList}
                    value={spec.metric ?? ""}
                    onChange={(e) => set({ metric: e.target.value })}
                  />
                  <datalist id={metricList}>
                    {metrics.data?.metrics.map((m) => (
                      <option key={m.name} value={m.name} />
                    ))}
                  </datalist>
                </>
              )}
            </Field>
            <Field label="Aggregation" hint="Over the window; rate is per second for counters.">
              {(id) => (
                <select
                  id={id}
                  className="select"
                  value={spec.agg ?? "avg"}
                  onChange={(e) => set({ agg: e.target.value })}
                >
                  {METRIC_AGGS.map((a) => (
                    <option key={a}>{a}</option>
                  ))}
                </select>
              )}
            </Field>
            <Field label="Label filters" hint="k=v, comma-separated; service, host and container work too.">
              {(id) => (
                <input
                  id={id}
                  className="input mono"
                  value={labels}
                  onChange={(e) => setLabels(e.target.value)}
                />
              )}
            </Field>
            <Field label="Alert per" hint="Labels to split by, e.g. service, host. Empty: one series.">
              {(id) => (
                <input
                  id={id}
                  className="input mono"
                  value={groupBy}
                  onChange={(e) => setGroupBy(e.target.value)}
                />
              )}
            </Field>
          </>
        )}

        {spec.kind === "log" && (
          <Field
            label="Log search"
            hint="Same syntax as the Logs page, e.g. service:checkout level:error timeout."
            wide
          >
            {(id) => (
              <input
                id={id}
                className="input mono"
                value={spec.query ?? ""}
                onChange={(e) => set({ query: e.target.value })}
              />
            )}
          </Field>
        )}

        <Field label="Condition">
          {(id) => (
            <div className="inline">
              <select
                id={id}
                className="select"
                value={spec.op}
                onChange={(e) => set({ op: e.target.value as RuleSpec["op"] })}
              >
                {[">", ">=", "<", "<="].map((o) => (
                  <option key={o}>{o}</option>
                ))}
              </select>
              <input
                className="input"
                aria-label="Threshold"
                inputMode="decimal"
                value={threshold}
                onChange={(e) => {
                  setThreshold(e.target.value);
                  setPreview(null);
                }}
              />
            </div>
          )}
        </Field>
        <Field label="Window" hint="Range each evaluation looks at.">
          {(id) => (
            <input
              id={id}
              className={`input ${isDuration(spec.window) ? "" : "invalid"}`}
              value={spec.window}
              onChange={(e) => set({ window: e.target.value })}
            />
          )}
        </Field>
        <Field label="For" hint="How long it must hold before firing (0s: at once).">
          {(id) => (
            <input
              id={id}
              className="input"
              value={spec.for}
              onChange={(e) => set({ for: e.target.value })}
            />
          )}
        </Field>
        <Field label="Severity">
          {(id) => (
            <select
              id={id}
              className="select"
              value={spec.severity}
              onChange={(e) => set({ severity: e.target.value as AlertSeverity })}
            >
              {SEVERITIES.map((s) => (
                <option key={s}>{s}</option>
              ))}
            </select>
          )}
        </Field>
        <Field label="Notify" wide>
          {() => (
            <ChannelPicker
              channels={channels}
              value={spec.channels}
              onChange={(channels) => set({ channels })}
            />
          )}
        </Field>
        <Field label="State" wide>
          {() => <Check label="Enabled" checked={enabled} onChange={setEnabled} />}
        </Field>
      </div>
      {preview && (
        <div className="preview">
          {preview.length === 0 ? (
            <span className="help">No data in the window yet.</span>
          ) : (
            <table className="data">
              <thead>
                <tr>
                  <th>Series</th>
                  <th className="num">Value now</th>
                  <th>Condition</th>
                </tr>
              </thead>
              <tbody>
                {preview.map((s) => (
                  <tr key={s.key}>
                    <td className="mono">{s.key || "–"}</td>
                    <td className="num">{fmtRuleValue(spec, s.value)}</td>
                    <td className={s.match ? "err" : "ok"}>{s.match ? "would fire" : "ok"}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      )}
      <FormActions busy={save.busy} error={save.error || prev.error} onCancel={onDone}>
        <button type="button" className="btn" onClick={runPreview} disabled={prev.busy}>
          {prev.busy ? "Evaluating…" : "Preview"}
        </button>
      </FormActions>
    </form>
  );
}

// --------------------------------------------------------------- silences

function localZone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
  } catch {
    return "UTC";
  }
}

/** Create or edit a silence (one-off or recurring weekly). */
export function SilenceEditor({ silence, onDone }: { silence?: Silence; onDone: () => void }) {
  const qc = useQueryClient();
  const [spec, setSpec] = useState<SilenceSpec>(() => (silence ? { ...silence } : { comment: "", kind: "" }));
  // New silences default to the next two hours.
  const [start, setStart] = useState(() => toLocalInput(silence?.starts_at ?? new Date().toISOString()));
  const [end, setEnd] = useState(() =>
    toLocalInput(silence ? silence.ends_at : new Date(Date.now() + 2 * 3600_000).toISOString()),
  );
  const [weekly, setWeekly] = useState(
    () => silence?.weekly ?? { days: [6, 0], start: "22:00", end: "02:00", timezone: localZone() },
  );
  const [recurring, setRecurring] = useState(!!silence?.weekly);
  const save = useAction();
  const set = (patch: Partial<SilenceSpec>) => setSpec((s) => ({ ...s, ...patch }));

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const body: SilenceSpec = {
      ...spec,
      incident_id: spec.incident_id || undefined,
      starts_at: fromLocalInput(start),
      ends_at: fromLocalInput(end),
      weekly: recurring ? weekly : undefined,
    };
    const ok = await save.run(() =>
      silence ? api.put(`/alerts/silences/${silence.id}`, body) : api.post("/alerts/silences", body),
    );
    if (ok) {
      await qc.invalidateQueries({ queryKey: ["alerts"] });
      onDone();
    }
  };

  return (
    <form className="panel form" onSubmit={(e) => void submit(e)}>
      <div className="panel-head">{silence ? "Edit silence" : "New silence"}</div>
      <div className="form-grid">
        <Field label="Comment" wide>
          {(id) => (
            <input
              id={id}
              className="input"
              placeholder="Why, e.g. database maintenance"
              value={spec.comment}
              onChange={(e) => set({ comment: e.target.value })}
            />
          )}
        </Field>
        <Field label="Alert type">
          {(id) => (
            <select
              id={id}
              className="select"
              value={spec.kind ?? ""}
              onChange={(e) => set({ kind: e.target.value as SilenceSpec["kind"] })}
            >
              <option value="">any</option>
              <option value="incident">incidents</option>
              <option value="rule">alert rules</option>
              <option value="uptime">uptime checks</option>
            </select>
          )}
        </Field>
        <Field label="Service" hint="* wildcards; matches any service of the alert.">
          {(id) => (
            <input
              id={id}
              className="input"
              value={spec.service ?? ""}
              onChange={(e) => set({ service: e.target.value })}
            />
          )}
        </Field>
        <Field label="Rule or check name" hint="* wildcards.">
          {(id) => (
            <input
              id={id}
              className="input"
              value={spec.name ?? ""}
              onChange={(e) => set({ name: e.target.value })}
            />
          )}
        </Field>
        <Field label="Incident #">
          {(id) => (
            <input
              id={id}
              className="input"
              type="number"
              min={0}
              value={spec.incident_id || ""}
              onChange={(e) => set({ incident_id: Number(e.target.value) || undefined })}
            />
          )}
        </Field>
        <Field label="Starts">
          {(id) => (
            <input
              id={id}
              className="input"
              type="datetime-local"
              value={start}
              onChange={(e) => setStart(e.target.value)}
            />
          )}
        </Field>
        <Field label="Ends" hint={recurring ? "Optional for recurring windows." : undefined}>
          {(id) => (
            <input
              id={id}
              className="input"
              type="datetime-local"
              value={end}
              onChange={(e) => setEnd(e.target.value)}
            />
          )}
        </Field>
        <Field label="Repeat" wide>
          {() => (
            <Check label="Recurring weekly maintenance window" checked={recurring} onChange={setRecurring} />
          )}
        </Field>
        {recurring && (
          <>
            <Field label="Days" wide>
              {() => (
                <div className="check-row">
                  {DAY_NAMES.map((d, i) => (
                    <Check
                      key={d}
                      label={d}
                      checked={weekly.days.includes(i)}
                      onChange={(on) =>
                        setWeekly((w) => ({
                          ...w,
                          days: on ? [...w.days, i] : w.days.filter((x) => x !== i),
                        }))
                      }
                    />
                  ))}
                </div>
              )}
            </Field>
            <Field label="From" hint="An end before the start crosses midnight.">
              {(id) => (
                <input
                  id={id}
                  className="input"
                  type="time"
                  value={weekly.start}
                  onChange={(e) => setWeekly((w) => ({ ...w, start: e.target.value }))}
                />
              )}
            </Field>
            <Field label="Until">
              {(id) => (
                <input
                  id={id}
                  className="input"
                  type="time"
                  value={weekly.end}
                  onChange={(e) => setWeekly((w) => ({ ...w, end: e.target.value }))}
                />
              )}
            </Field>
            <Field label="Time zone" hint="IANA name, e.g. Europe/Berlin.">
              {(id) => (
                <input
                  id={id}
                  className="input"
                  value={weekly.timezone}
                  onChange={(e) => setWeekly((w) => ({ ...w, timezone: e.target.value }))}
                />
              )}
            </Field>
          </>
        )}
      </div>
      <FormActions busy={save.busy} error={save.error} onCancel={onDone} />
    </form>
  );
}

// --------------------------------------------------------------- channels

const CHANNEL_TYPES: ChannelType[] = ["slack", "discord", "teams", "pagerduty", "email", "webhook"];

/** Create or edit a channel. Secrets are write-only: blank keeps the stored value. */
export function ChannelEditor({ channel, onDone }: { channel?: AlertChannel; onDone: () => void }) {
  const qc = useQueryClient();
  const [c, setC] = useState<AlertChannel>(() =>
    channel
      ? {
          ...channel,
          url: channel.url === REDACTED ? "" : channel.url,
          routing_key: "",
          secret: "",
          password: "",
        }
      : { name: "", type: "slack", incidents: true, enabled: true, source: "api" },
  );
  const [to, setTo] = useState((channel?.to ?? []).join(", "));
  const save = useAction();
  const set = (patch: Partial<AlertChannel>) => setC((x) => ({ ...x, ...patch }));
  const keep = (v: string | undefined, old: string | undefined) => v || (old === REDACTED ? REDACTED : "");
  const secretHint = (old: string | undefined) =>
    old === REDACTED ? "Stored; leave blank to keep it." : undefined;

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const body = {
      ...c,
      url: keep(c.url, channel?.url),
      routing_key: keep(c.routing_key, channel?.routing_key),
      secret: keep(c.secret, channel?.secret),
      password: keep(c.password, channel?.password),
      to: c.type === "email" ? splitList(to) : undefined,
      smtp_port: c.smtp_port || undefined,
    };
    const ok = await save.run(() =>
      channel
        ? api.put(`/alerts/channels/${encodeURIComponent(channel.name)}`, body)
        : api.post("/alerts/channels", body),
    );
    if (ok) {
      await qc.invalidateQueries({ queryKey: ["alerts"] });
      onDone();
    }
  };

  const urlLabel =
    c.type === "pagerduty"
      ? "Events API URL (optional)"
      : c.type === "teams"
        ? "Workflow or incoming webhook URL"
        : "Webhook URL";
  return (
    <form className="panel form" onSubmit={(e) => void submit(e)} autoComplete="off">
      <div className="panel-head">{channel ? `Edit channel “${channel.name}”` : "New channel"}</div>
      <div className="form-grid">
        <Field label="Name" hint="Letters, digits, _ . -">
          {(id) => (
            <input
              id={id}
              className="input"
              value={c.name}
              disabled={!!channel}
              onChange={(e) => set({ name: e.target.value })}
              required
            />
          )}
        </Field>
        <Field label="Type">
          {(id) => (
            <select
              id={id}
              className="select"
              value={c.type}
              onChange={(e) => set({ type: e.target.value as ChannelType })}
            >
              {CHANNEL_TYPES.map((t) => (
                <option key={t} value={t}>
                  {CHANNEL_LABEL[t]}
                </option>
              ))}
            </select>
          )}
        </Field>
        {c.type !== "email" && (
          <Field label={urlLabel} hint={secretHint(channel?.url)} wide>
            {(id) => (
              <input
                id={id}
                className="input mono"
                type="url"
                value={c.url ?? ""}
                onChange={(e) => set({ url: e.target.value })}
                required={c.type !== "pagerduty" && channel?.url !== REDACTED}
              />
            )}
          </Field>
        )}
        {c.type === "pagerduty" && (
          <Field label="Integration (routing) key" hint={secretHint(channel?.routing_key)}>
            {(id) => (
              <input
                id={id}
                className="input mono"
                type="password"
                value={c.routing_key ?? ""}
                onChange={(e) => set({ routing_key: e.target.value })}
              />
            )}
          </Field>
        )}
        {c.type === "webhook" && (
          <Field
            label="Signing secret (optional)"
            hint={secretHint(channel?.secret) ?? "Adds an HMAC-SHA256 X-Nex-Signature header."}
          >
            {(id) => (
              <input
                id={id}
                className="input mono"
                type="password"
                value={c.secret ?? ""}
                onChange={(e) => set({ secret: e.target.value })}
              />
            )}
          </Field>
        )}
        {c.type === "email" && (
          <>
            <Field label="SMTP host">
              {(id) => (
                <input
                  id={id}
                  className="input"
                  value={c.smtp_host ?? ""}
                  onChange={(e) => set({ smtp_host: e.target.value })}
                />
              )}
            </Field>
            <Field label="Port" hint="Empty: 587, 465 for TLS, 25 for none.">
              {(id) => (
                <input
                  id={id}
                  className="input"
                  type="number"
                  value={c.smtp_port || ""}
                  onChange={(e) => set({ smtp_port: Number(e.target.value) || undefined })}
                />
              )}
            </Field>
            <Field label="Encryption">
              {(id) => (
                <select
                  id={id}
                  className="select"
                  value={c.smtp_tls || "starttls"}
                  onChange={(e) => set({ smtp_tls: e.target.value as AlertChannel["smtp_tls"] })}
                >
                  <option value="starttls">STARTTLS</option>
                  <option value="tls">TLS</option>
                  <option value="none">none</option>
                </select>
              )}
            </Field>
            <Field label="Username">
              {(id) => (
                <input
                  id={id}
                  className="input"
                  value={c.username ?? ""}
                  onChange={(e) => set({ username: e.target.value })}
                />
              )}
            </Field>
            <Field label="Password" hint={secretHint(channel?.password)}>
              {(id) => (
                <input
                  id={id}
                  className="input"
                  type="password"
                  autoComplete="new-password"
                  value={c.password ?? ""}
                  onChange={(e) => set({ password: e.target.value })}
                />
              )}
            </Field>
            <Field label="From">
              {(id) => (
                <input
                  id={id}
                  className="input"
                  value={c.from ?? ""}
                  onChange={(e) => set({ from: e.target.value })}
                />
              )}
            </Field>
            <Field label="To" hint="Comma-separated addresses." wide>
              {(id) => <input id={id} className="input" value={to} onChange={(e) => setTo(e.target.value)} />}
            </Field>
          </>
        )}
        <Field label="Options" wide>
          {() => (
            <div className="check-row">
              <Check
                label="Send detected incidents here"
                checked={c.incidents}
                onChange={(incidents) => set({ incidents })}
              />
              <Check label="Enabled" checked={c.enabled} onChange={(enabled) => set({ enabled })} />
            </div>
          )}
        </Field>
      </div>
      <FormActions busy={save.busy} error={save.error} onCancel={onDone} />
    </form>
  );
}

// ----------------------------------------------------------------- uptime

const NEW_CHECK: CheckSpec = {
  name: "",
  type: "http",
  target: "https://",
  method: "GET",
  interval: "1m",
  timeout: "10s",
  failure_threshold: 3,
  cert_expiry_days: 14,
  severity: "critical",
  channels: [],
};

/** Create or edit an uptime check. */
export function CheckEditor({
  check,
  channels,
  onDone,
}: {
  check?: UptimeCheck;
  channels: AlertChannel[];
  onDone: () => void;
}) {
  const qc = useQueryClient();
  const [spec, setSpec] = useState<CheckSpec>(() => (check ? { ...check } : NEW_CHECK));
  const [enabled, setEnabled] = useState(check?.enabled ?? true);
  const save = useAction();
  const set = (patch: Partial<CheckSpec>) => setSpec((s) => ({ ...s, ...patch }));
  const http = spec.type === "http";

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!isDuration(spec.interval) || !isDuration(spec.timeout)) {
      save.setError("Interval and timeout must be durations such as 1m or 10s.");
      return;
    }
    const body = { ...spec, enabled };
    const ok = await save.run(() =>
      check ? api.put(`/uptime/checks/${check.id}`, body) : api.post("/uptime/checks", body),
    );
    if (ok) {
      await qc.invalidateQueries({ queryKey: ["uptime"] });
      await qc.invalidateQueries({ queryKey: ["alerts"] });
      onDone();
    }
  };

  return (
    <form className="panel form" onSubmit={(e) => void submit(e)}>
      <div className="panel-head">{check ? `Edit check “${check.name}”` : "New uptime check"}</div>
      <div className="form-grid">
        <Field label="Name">
          {(id) => (
            <input
              id={id}
              className="input"
              value={spec.name}
              onChange={(e) => set({ name: e.target.value })}
              required
            />
          )}
        </Field>
        <Field label="Type">
          {(id) => (
            <select
              id={id}
              className="select"
              value={spec.type}
              onChange={(e) => {
                const type = e.target.value as CheckSpec["type"];
                set({ type, target: type === "tcp" ? "" : "https://" });
              }}
            >
              <option value="http">HTTP(S)</option>
              <option value="tcp">TCP connect</option>
            </select>
          )}
        </Field>
        <Field label={http ? "URL" : "Host:port"} wide>
          {(id) => (
            <input
              id={id}
              className="input mono"
              value={spec.target}
              placeholder={http ? "https://example.com/health" : "db.internal:5432"}
              onChange={(e) => set({ target: e.target.value })}
              required
            />
          )}
        </Field>
        {http && (
          <>
            <Field label="Method">
              {(id) => (
                <select
                  id={id}
                  className="select"
                  value={spec.method}
                  onChange={(e) => set({ method: e.target.value })}
                >
                  <option>GET</option>
                  <option>HEAD</option>
                  <option>POST</option>
                </select>
              )}
            </Field>
            <Field label="Expected status" hint="Empty: any 2xx or 3xx.">
              {(id) => (
                <input
                  id={id}
                  className="input"
                  type="number"
                  value={spec.expect_status || ""}
                  onChange={(e) => set({ expect_status: Number(e.target.value) || undefined })}
                />
              )}
            </Field>
            <Field label="Body contains" hint="Optional text the response must include.">
              {(id) => (
                <input
                  id={id}
                  className="input"
                  value={spec.body_contains ?? ""}
                  onChange={(e) => set({ body_contains: e.target.value })}
                />
              )}
            </Field>
            <Field label="Certificate warning" hint="Days before expiry; 0 turns it off.">
              {(id) => (
                <input
                  id={id}
                  className="input"
                  type="number"
                  min={0}
                  value={spec.cert_expiry_days ?? 0}
                  onChange={(e) => set({ cert_expiry_days: Number(e.target.value) || 0 })}
                />
              )}
            </Field>
          </>
        )}
        <Field label="Every">
          {(id) => (
            <input
              id={id}
              className="input"
              value={spec.interval}
              onChange={(e) => set({ interval: e.target.value })}
            />
          )}
        </Field>
        <Field label="Timeout">
          {(id) => (
            <input
              id={id}
              className="input"
              value={spec.timeout}
              onChange={(e) => set({ timeout: e.target.value })}
            />
          )}
        </Field>
        <Field label="Alert after" hint="Consecutive failures.">
          {(id) => (
            <input
              id={id}
              className="input"
              type="number"
              min={1}
              max={20}
              value={spec.failure_threshold}
              onChange={(e) => set({ failure_threshold: Number(e.target.value) || 1 })}
            />
          )}
        </Field>
        <Field label="Service" hint="Optional: for silences and context.">
          {(id) => (
            <input
              id={id}
              className="input"
              value={spec.service ?? ""}
              onChange={(e) => set({ service: e.target.value })}
            />
          )}
        </Field>
        <Field label="Severity">
          {(id) => (
            <select
              id={id}
              className="select"
              value={spec.severity}
              onChange={(e) => set({ severity: e.target.value as AlertSeverity })}
            >
              {SEVERITIES.map((s) => (
                <option key={s}>{s}</option>
              ))}
            </select>
          )}
        </Field>
        <Field label="Notify" wide>
          {() => (
            <ChannelPicker
              channels={channels}
              value={spec.channels}
              onChange={(channels) => set({ channels })}
            />
          )}
        </Field>
        <Field label="Options" wide>
          {() => (
            <div className="check-row">
              {http && (
                <Check
                  label="Follow redirects"
                  checked={!!spec.follow_redirects}
                  onChange={(follow_redirects) => set({ follow_redirects })}
                />
              )}
              <Check label="Enabled" checked={enabled} onChange={setEnabled} />
            </div>
          )}
        </Field>
      </div>
      <FormActions busy={save.busy} error={save.error} onCancel={onDone} />
    </form>
  );
}
