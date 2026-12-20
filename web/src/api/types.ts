// Response shapes of the nex REST API (see docs/api.md).

export interface User {
  id: number;
  email: string;
  role: "admin" | "viewer";
}

/** Sign-in methods offered on the login page (GET /auth/providers). */
export interface AuthProviders {
  password: boolean;
  oidc?: { name: string; login_url: string };
}

export interface ServiceSummary {
  name: string;
  namespace?: string;
  first_seen: string;
  last_seen: string;
  calls: number;
  errors: number;
  rate_per_sec: number;
  error_rate: number;
  p50_ms: number;
  p95_ms: number;
  p99_ms: number;
  operations?: string[];
}

export interface REDPoint {
  time: string;
  calls: number;
  errors: number;
  rate_per_sec: number;
  error_rate: number;
  p50_ms: number;
  p95_ms: number;
  p99_ms: number;
}

export interface Edge {
  parent: string;
  child: string;
  calls: number;
  errors: number;
  rate_per_sec: number;
  error_rate: number;
  p50_ms: number;
  p95_ms: number;
  p99_ms: number;
}

export interface Resource {
  service: string;
  namespace?: string;
  host?: string;
  container_id?: string;
  container_name?: string;
}

export interface LogEntry {
  time: string;
  service: string;
  severity: string;
  severity_number: number;
  body: string;
  trace_id?: string;
  span_id?: string;
  fingerprint?: string;
  attributes?: Record<string, string>;
  resource: Resource;
}

export interface LogResult {
  logs: LogEntry[];
  next?: string;
}

export interface TailEvent {
  time: string;
  service: string;
  severity: string;
  severity_number: number;
  body: string;
  trace_id?: string;
  span_id?: string;
}

export interface ErrorGroup {
  fingerprint: string;
  service: string;
  template: string;
  severity_number: number;
  count: number;
  first_seen: string;
  last_seen: string;
}

export interface TraceSummary {
  trace_id: string;
  start: string;
  duration_ms: number;
  root_service: string;
  root_name: string;
  spans: number;
  errors: number;
}

export interface Span {
  span_id: string;
  parent_span_id?: string;
  service: string;
  name: string;
  kind: string;
  start: string;
  duration_ms: number;
  status: "unset" | "ok" | "error";
  status_message?: string;
  http_status?: number;
  peer?: string;
  attributes?: Record<string, string>;
  events?: SpanEvent[];
  resource: Resource;
}

export interface Segment {
  span_id: string;
  start_ms: number;
  end_ms: number;
}

export interface TraceAnalysis {
  duration_ms: number;
  critical_path: Segment[];
  critical_ms: Record<string, number>;
  self_ms: Record<string, number>;
  error_origins: string[];
  roots: string[];
  slowest?: string;
}

export interface SpanEvent {
  name: string;
  time: number;
  attrs?: Record<string, string>;
}

export interface TraceDetail {
  trace_id: string;
  spans: Span[];
  logs: LogEntry[];
  analysis: TraceAnalysis;
}

export interface ErrorOrigin {
  service: string;
  operation: string;
  peer?: string;
  message?: string;
  traces: number;
  example_trace: string;
  downstream: boolean;
}

export interface ErrorOriginsResult {
  service: string;
  sampled_traces: number;
  origins: ErrorOrigin[];
}

export interface MetricName {
  name: string;
  type: "gauge" | "sum" | "histogram";
  unit?: string;
  services: string[];
}

export interface MetricSeries {
  labels: Record<string, string>;
  points: [number, number][];
}

export interface MetricResult {
  name: string;
  unit?: string;
  step_seconds: number;
  resolution: "raw" | "1m" | "1h";
  series: MetricSeries[];
  truncated?: boolean;
}

export interface NexEvent {
  time: string;
  kind: string;
  service?: string;
  title: string;
  attributes?: Record<string, string>;
}

export interface Status {
  version: { version: string; commit: string };
  uptime_seconds: number;
  storage_bytes: Record<string, number>;
  ingested: { logs: number; spans: number; points: number };
}

export interface HealthComponent {
  name: "errors" | "latency" | "saturation" | "dependencies";
  score: number;
  weight: number;
  value: string;
  detail: string;
}

export interface Health {
  service: string;
  score: number;
  status: "healthy" | "degraded" | "critical" | "unknown";
  components: HealthComponent[];
  reasons: string[];
}

export interface HealthResult {
  from: string;
  to: string;
  services: Health[];
}

export interface EvidenceLink {
  type: "logs" | "traces" | "trace" | "metric" | "service" | "edge" | "incident";
  label: string;
  params: Record<string, string>;
}

export interface TimelineEntry {
  ts: number; // unix seconds
  kind:
    | "deploy"
    | "restart"
    | "oom"
    | "health"
    | "saturation"
    | "anomaly"
    | "new_error"
    | "dependency"
    | "recovery";
  service?: string;
  title: string;
  detail?: string;
  evidence?: EvidenceLink[];
}

export interface Candidate {
  name: string;
  via?: string;
  kind: "service" | "dependency";
  score: number;
  reasons: string[];
}

export interface RootCause extends Candidate {
  confidence: "high" | "medium" | "low";
  summary: string;
  evidence: EvidenceLink[];
  others: string[];
}

export interface IncidentSignal {
  service: string;
  kind: string;
  start: number; // unix seconds
  value: number;
  baseline: number;
  detail: string;
  fingerprint?: number;
  last_seen: number;
  peak: number;
}

export interface Incident {
  id: number;
  status: "open" | "resolved";
  severity: "warning" | "critical";
  title: string;
  started_at: string;
  detected_at: string;
  last_activity: string;
  resolved_at?: string;
  services: string[];
  signals: IncidentSignal[];
  analysis: {
    affected: string[];
    root_cause?: RootCause;
    candidates?: Candidate[] | null;
    timeline?: TimelineEntry[] | null;
    summary?: string;
  };
  updated_at: string;
  acknowledged_at?: string;
  acknowledged_by?: string;
  assignee?: { id: number; email: string };
  postmortem_url?: string;
  resolved_by?: string;
  held_open?: boolean;
  ai_summary?: AISummary;
}

export interface AISummary {
  text?: string;
  model?: string;
  generated_at: string;
  error?: string;
}

export interface IncidentAction {
  id: number;
  incident_id: number;
  ts: string;
  actor: string;
  kind: "ack" | "assign" | "unassign" | "note" | "resolve" | "reopen" | "postmortem";
  body?: string;
}

/** GET /incidents/{id}: the incident with its action log. */
export interface IncidentDetail extends Incident {
  actions: IncidentAction[];
}

export interface AIInfo {
  enabled: boolean;
  model?: string;
  auto_summaries: boolean;
}

export interface AskToolCall {
  name: string;
  input: unknown;
  error?: string;
  result_bytes: number;
}

export interface AskAnswer {
  answer: string;
  tool_calls: AskToolCall[];
  links: EvidenceLink[];
  steps: number;
  tokens: number;
  model: string;
  stopped?: "max_steps" | "token_budget";
}

export interface IncidentListItem extends Incident {
  root_cause?: Pick<RootCause, "name" | "kind" | "confidence" | "summary">;
}

// ---------------------------------------------------- saved objects, SLOs ---

export interface SavedSearch {
  id: number;
  owner_id: number;
  name: string;
  query: string;
  range?: string;
  from?: number;
  to?: number;
  shared: boolean;
  mine: boolean;
}

export type PanelType = "metric" | "red" | "logs" | "stat";
export type REDShow = "rate" | "errors" | "latency";
export type Reducer = "last" | "avg" | "sum" | "min" | "max";

export interface DashboardPanel {
  id: string;
  title: string;
  type: PanelType;
  /** Grid columns (1-12) and rows (1-6). */
  w: number;
  h: number;
  metric?: {
    name: string;
    service?: string;
    agg?: string;
    group_by?: string;
    labels?: Record<string, string>;
  };
  red?: { service: string; operation?: string; show: REDShow };
  logs?: { q: string };
  stat?: { source: Exclude<PanelType, "stat">; reduce: Reducer };
}

export interface DashboardSpec {
  panels: DashboardPanel[];
  range?: string;
}

export interface Dashboard {
  id: number;
  owner_id: number;
  name: string;
  shared: boolean;
  mine: boolean;
  spec: DashboardSpec;
  updated_at: string;
}

export interface SLOStatus {
  sli: number | null;
  good: number;
  total: number;
  error_budget: number;
  budget_remaining: number;
  burn_rates: { "1h": number; "6h": number; "24h": number };
  state: "ok" | "warning" | "exhausted" | "no_data";
  from: string;
  to: string;
}

export interface SLO {
  id: number;
  name: string;
  service: string;
  operation?: string;
  kind: "availability" | "latency";
  target: number;
  threshold_ms?: number;
  window_days: number;
  status: SLOStatus;
  burndown?: [number, number][];
}

export interface LogMetric {
  id: number;
  name: string;
  metric: string;
  query: string;
  group_by_service: boolean;
  description?: string;
}

export interface REDWindow {
  calls: number;
  errors: number;
  error_rate: number;
  p95_ms: number;
}

export interface DeployCheck {
  event: NexEvent;
  before: REDWindow;
  after: REDWindow;
  verdict: "regression" | "ok" | "pending" | "no_data";
  reasons?: string[];
  window_seconds: number;
}

export interface LogCountResult {
  step_seconds: number;
  points: [number, number][];
}

// ---------------------------------------------------------------- alerting

export type ChannelType = "slack" | "discord" | "teams" | "pagerduty" | "email" | "webhook";
export type AlertSeverity = "info" | "warning" | "critical";

/** A notification channel. Set secrets come back as "<redacted>". */
export interface AlertChannel {
  id?: number;
  name: string;
  type: ChannelType;
  incidents: boolean;
  url?: string;
  routing_key?: string;
  secret?: string;
  smtp_host?: string;
  smtp_port?: number;
  smtp_tls?: "" | "starttls" | "tls" | "none";
  username?: string;
  password?: string;
  from?: string;
  to?: string[];
  enabled: boolean;
  source: "config" | "api";
  updated_at?: string;
}

export type RuleKind = "red" | "metric" | "log";
export type RuleOp = ">" | ">=" | "<" | "<=";

/** The editable part of an alert rule. */
export interface RuleSpec {
  name: string;
  description?: string;
  kind: RuleKind;
  service?: string;
  operation?: string;
  signal?: string;
  min_calls?: number;
  metric?: string;
  labels?: Record<string, string>;
  agg?: string;
  group_by?: string[];
  query?: string;
  window: string;
  op: RuleOp;
  threshold: number;
  for: string;
  severity: AlertSeverity;
  channels: string[];
}

export interface RuleState {
  rule_id: number;
  key: string;
  labels?: Record<string, string>;
  state: "pending" | "firing";
  since: string;
  value: number;
  fired_at?: string;
  updated_at: string;
}

export interface RuleSample {
  key: string;
  labels?: Record<string, string>;
  value: number;
  match: boolean;
}

export interface AlertRule extends RuleSpec {
  id: number;
  enabled: boolean;
  created_at: string;
  updated_at: string;
  condition: string;
  states: RuleState[];
  last_eval?: { at: string; error?: string; samples: RuleSample[] };
}

export interface FiringAlert extends RuleState {
  rule: string;
  severity: AlertSeverity;
}

export interface WeeklyWindow {
  days: number[];
  start: string;
  end: string;
  timezone: string;
}

export interface SilenceSpec {
  comment: string;
  kind?: "" | "incident" | "rule" | "uptime";
  service?: string;
  name?: string;
  incident_id?: number;
  weekly?: WeeklyWindow;
  starts_at?: string;
  ends_at?: string;
}

export interface Silence extends SilenceSpec {
  id: number;
  starts_at: string;
  created_by: string;
  created_at: string;
  active: boolean;
}

export interface AlertNotification {
  id: number;
  time: string;
  channel: string;
  kind: string;
  key: string;
  state: string;
  title: string;
  status: "sent" | "failed" | "silenced" | "dropped";
  error?: string;
}

export interface CheckSpec {
  name: string;
  type: "http" | "tcp";
  target: string;
  method?: string;
  expect_status?: number;
  body_contains?: string;
  follow_redirects?: boolean;
  cert_expiry_days?: number;
  interval: string;
  timeout: string;
  failure_threshold: number;
  service?: string;
  severity: AlertSeverity;
  channels: string[];
}

export interface UptimeCheck extends CheckSpec {
  id: number;
  enabled: boolean;
  status: "pending" | "up" | "down";
  status_since?: string;
  consecutive_failures: number;
  last_check?: string;
  last_error?: string;
  cert_expiry?: string;
  cert_alert: boolean;
  uptime_24h: number | null;
  uptime_7d: number | null;
  avg_latency_ms_24h: number;
  cert_days_left?: number;
}

export interface UptimePoint {
  time: string;
  checks: number;
  up: number;
  latency_ms: number | null;
}

export interface UptimeResult {
  time: string;
  ok: boolean;
  latency_ms: number;
  status?: number;
  error?: string;
}

// ---- admin (docs/admin.md)

export interface AdminUser extends User {
  created_at: string;
  /** Signed-in (unexpired) sessions. */
  sessions: number;
}

export interface TokenRates {
  logs: number;
  spans: number;
  points: number;
  bytes: number;
}

export type TokenKind = "ingest" | "read" | "browser" | "backup";

export interface ApiToken {
  id: number;
  name: string;
  kind: TokenKind;
  prefix: string;
  created_at: string;
  last_used_at: string;
  revoked: boolean;
  rates: TokenRates;
  service?: string;
  origins?: string[];
}

export interface AuditEntry {
  id: number;
  ts: string;
  actor_kind: "user" | "token" | "cli" | "anonymous" | "system";
  actor_id?: number;
  actor: string;
  ip?: string;
  action: string;
  target_type?: string;
  target_id?: string;
  details?: Record<string, unknown>;
  outcome: "success" | "failure" | "denied";
}

export interface AuditPage {
  entries: AuditEntry[];
  next_cursor?: number;
}

export interface AdminSettings {
  config: Record<string, unknown>;
  config_file: string;
  build: { version: string; commit: string; date: string; go_version: string; platform: string };
  status?: Record<string, unknown>;
}
