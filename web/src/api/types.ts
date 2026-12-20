// Response shapes of the nex REST API (see docs/api.md).

export interface User {
  id: number;
  email: string;
  role: "admin" | "viewer";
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
