// Package config defines nex's single configuration file (nex.yaml), shared by
// nex-server and nex-agent. Each binary reads the top-level "log" section plus
// its own "server" or "agent" section. Every field can be overridden with an
// environment variable named NEX_<PATH>, e.g. NEX_SERVER_HTTP_LISTEN.
package config

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Config is the root of nex.yaml.
type Config struct {
	Log    LogConfig    `yaml:"log"`
	Server ServerConfig `yaml:"server"`
	Agent  AgentConfig  `yaml:"agent"`
}

// LogConfig controls the process's own logging.
type LogConfig struct {
	Level  string `yaml:"level"`  // debug | info | warn | error
	Format string `yaml:"format"` // json | text
}

// TLSConfig enables TLS when both files are set.
type TLSConfig struct {
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

// Enabled reports whether TLS is configured.
func (t TLSConfig) Enabled() bool { return t.CertFile != "" && t.KeyFile != "" }

// ServerConfig configures nex-server.
type ServerConfig struct {
	HTTP      HTTPConfig      `yaml:"http"`
	OTLP      ServerOTLP      `yaml:"otlp"`
	DataDir   string          `yaml:"data_dir"`
	Storage   StorageConfig   `yaml:"storage"`
	Retention RetentionConfig `yaml:"retention"`
	Auth      AuthConfig      `yaml:"auth"`
	// Audit is the admin audit log (docs/admin.md).
	Audit     AuditConfig     `yaml:"audit"`
	Incidents IncidentsConfig `yaml:"incidents"`
	AI        AIConfig        `yaml:"ai"`
	Alerts    AlertsConfig    `yaml:"alerts"`
	// Prometheus is the Prometheus-compatible query API (docs/grafana.md).
	Prometheus PrometheusConfig `yaml:"prometheus"`
	Limits     LimitsConfig     `yaml:"limits"`
	Sampling   ServerSampling   `yaml:"sampling"`
	RUM        RUMConfig        `yaml:"rum"`
	// Backup schedules backups of the data directory (docs/backup.md).
	Backup BackupConfig `yaml:"backup"`
}

// BackupConfig controls scheduled backups (docs/backup.md). On-demand
// backups (nexctl backup, nex-server backup) work whether or not this is
// enabled.
type BackupConfig struct {
	// Enabled writes a backup every Interval into Dir.
	Enabled bool `yaml:"enabled"`
	// Dir holds scheduled backups; "" means <data_dir>/backups.
	Dir string `yaml:"dir"`
	// Interval between scheduled backups.
	Interval Duration `yaml:"interval"`
	// Keep is how many scheduled backups to keep; older ones are deleted.
	Keep int `yaml:"keep"`
	// MetaOnly backs up meta.db only (users, tokens, alert rules,
	// dashboards, incidents, ...), not telemetry.
	MetaOnly bool `yaml:"meta_only"`
}

// BackupDir is the scheduled backup directory.
func (s ServerConfig) BackupDir() string {
	if s.Backup.Dir != "" {
		return s.Backup.Dir
	}
	return filepath.Join(s.DataDir, "backups")
}

// StorageConfig selects the telemetry storage backend (docs/storage-backends.md).
type StorageConfig struct {
	// Backend stores logs, traces, metrics and rollups. Only "sqlite" (files
	// under data_dir) is implemented.
	Backend string `yaml:"backend"`
}

// StorageSQLite is the embedded SQLite storage backend (the only one).
const StorageSQLite = "sqlite"

// RUMConfig controls browser monitoring ingest (POST /v1/rum, docs/browser.md).
type RUMConfig struct {
	// Enabled accepts browser data and serves the RUM script.
	Enabled bool `yaml:"enabled"`
	// MaxBodyBytes bounds one beacon.
	MaxBodyBytes ByteSize `yaml:"max_body_bytes"`
	// TokenRequestsPerMinute limits beacons per browser token (the site's
	// total traffic); IPRequestsPerMinute limits them per client address.
	TokenRequestsPerMinute int `yaml:"token_requests_per_minute"`
	IPRequestsPerMinute    int `yaml:"ip_requests_per_minute"`
	// MaxRoutes caps distinct page routes per token; further routes are
	// recorded as "/(other)".
	MaxRoutes int `yaml:"max_routes"`
}

// AlertsConfig controls custom alert rules, uptime checks and notifications.
type AlertsConfig struct {
	// Enabled runs rule evaluation, uptime checks and sends notifications.
	Enabled bool `yaml:"enabled"`
	// EvalInterval is how often alert rules are evaluated.
	EvalInterval Duration `yaml:"eval_interval"`
	// NotifyTimeout bounds one delivery attempt to a channel.
	NotifyTimeout Duration `yaml:"notify_timeout"`
	// UptimeHistory is how long uptime check results are kept.
	UptimeHistory Duration `yaml:"uptime_history"`
	// Channels defined here, keyed by name. More can be added in the
	// dashboard; these are read-only there.
	Channels map[string]ChannelConfig `yaml:"channels"`
}

// Notification channel types.
const (
	ChannelSlack     = "slack"
	ChannelDiscord   = "discord"
	ChannelTeams     = "teams"
	ChannelPagerDuty = "pagerduty"
	ChannelEmail     = "email"
	ChannelWebhook   = "webhook"
)

// ChannelConfig is one notification destination.
type ChannelConfig struct {
	Type string `yaml:"type" json:"type"` // slack, discord, teams, pagerduty, email, webhook
	// Incidents sends detected incidents (opened/resolved) to this channel.
	// Rules and uptime checks name their channels themselves.
	Incidents bool `yaml:"incidents" json:"incidents"`
	// URL is the incoming webhook URL (slack, discord, teams, webhook), or an
	// Events API override for pagerduty (e.g. the EU endpoint).
	URL string `yaml:"url" json:"url,omitempty" secret:"true"`
	// RoutingKey is the PagerDuty Events API v2 integration key.
	RoutingKey string `yaml:"routing_key" json:"routing_key,omitempty" secret:"true"`
	// Secret signs generic webhook bodies (X-Nex-Signature, HMAC-SHA256).
	Secret string `yaml:"secret" json:"secret,omitempty" secret:"true"`
	// SMTP settings for email.
	SMTPHost string   `yaml:"smtp_host" json:"smtp_host,omitempty"`
	SMTPPort int      `yaml:"smtp_port" json:"smtp_port,omitempty"` // 0: 587 (starttls), 465 (tls), 25 (none)
	SMTPTLS  string   `yaml:"smtp_tls" json:"smtp_tls,omitempty"`   // starttls (default), tls, none
	Username string   `yaml:"username" json:"username,omitempty"`
	Password string   `yaml:"password" json:"password,omitempty" secret:"true"`
	From     string   `yaml:"from" json:"from,omitempty"`
	To       []string `yaml:"to" json:"to,omitempty"`
}

// PrometheusConfig controls the Prometheus-compatible query API served under
// /prometheus/api/v1 (for Grafana's Prometheus data source).
type PrometheusConfig struct {
	Enabled bool `yaml:"enabled"`
	// Timeout bounds one query's evaluation.
	Timeout Duration `yaml:"timeout"`
	// MaxSeries caps the series one query selects.
	MaxSeries int `yaml:"max_series"`
	// MaxPoints caps the steps per series of a range query.
	MaxPoints int `yaml:"max_points"`
	// MaxSamples caps samples loaded plus points computed by one query.
	MaxSamples int `yaml:"max_samples"`
	// MaxConcurrent caps queries evaluated at once; others wait.
	MaxConcurrent int `yaml:"max_concurrent"`
}

// AIConfig enables the optional Claude-powered features: incident summaries
// and "ask your data". Off unless Enabled is true and APIKey is set. When on,
// incident data and query results are sent to Anthropic's API.
type AIConfig struct {
	Enabled bool `yaml:"enabled"`
	// APIKey is an Anthropic API key (prefer NEX_SERVER_AI_API_KEY).
	APIKey string `yaml:"api_key" secret:"true"`
	// Model is the Claude model id.
	Model string `yaml:"model"`
	// Effort is the model's effort level: low, medium or high.
	Effort string `yaml:"effort"`
	// Timeout bounds one model request.
	Timeout Duration `yaml:"timeout"`
	// MaxTokens caps the output (thinking included) of one model response.
	MaxTokens int `yaml:"max_tokens"`
	// AutoSummaries summarizes incidents in the background as they open,
	// change and resolve. Off: summaries are only made on request.
	AutoSummaries bool `yaml:"auto_summaries"`
	// AskMaxSteps caps model turns (tool-call rounds) for one question.
	AskMaxSteps int `yaml:"ask_max_steps"`
	// AskTokenBudget caps input+output tokens spent on one question.
	AskTokenBudget int `yaml:"ask_token_budget"`
	// UserRequestsPerHour limits questions and summary regenerations per user
	// (or API token).
	UserRequestsPerHour int `yaml:"user_requests_per_hour"`
}

// Active reports whether the AI features are enabled and configured.
func (a AIConfig) Active() bool { return a.Enabled && a.APIKey != "" }

// IncidentsConfig controls anomaly detection and incident creation.
type IncidentsConfig struct {
	Enabled bool `yaml:"enabled"`
	// Sensitivity preset: low, medium or high.
	Sensitivity string `yaml:"sensitivity"`
	// Per-service overrides, keyed by service name.
	Services map[string]ServiceDetection `yaml:"services"`
}

// ServiceDetection overrides detection for one service.
type ServiceDetection struct {
	Disabled    bool   `yaml:"disabled"`
	Sensitivity string `yaml:"sensitivity"` // preset name; empty = global
	// ErrorRate (0..1) that is always anomalous; 0 = from the preset.
	ErrorRate float64 `yaml:"error_rate"`
	// P95 latency that is always anomalous; 0 = only relative to the baseline.
	P95 Duration `yaml:"p95"`
}

// HTTPConfig serves the UI, the REST API and OTLP/HTTP.
type HTTPConfig struct {
	Listen string    `yaml:"listen"`
	TLS    TLSConfig `yaml:"tls"`
	// PublicURL is the dashboard's external address (e.g.
	// https://nex.example.com), used for links in notifications. Optional.
	PublicURL string `yaml:"public_url"`
	// TrustedProxies lists reverse proxies (IPs or CIDRs) whose
	// X-Forwarded-For header is believed when finding the client address,
	// e.g. for login rate limiting. Empty: the connection's address is used.
	TrustedProxies []string `yaml:"trusted_proxies"`
}

// ParsePrefixes parses IP addresses and CIDR ranges; a bare IP becomes a
// single-address prefix.
func ParsePrefixes(ss []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(ss))
	for _, s := range ss {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("%q is not an IP address or CIDR range", s)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

// ServerOTLP configures the OTLP/gRPC ingest listener.
type ServerOTLP struct {
	GRPCListen string `yaml:"grpc_listen"`
}

// RetentionConfig sets how long each signal is kept.
type RetentionConfig struct {
	Logs       Duration `yaml:"logs"`
	Traces     Duration `yaml:"traces"`
	MetricsRaw Duration `yaml:"metrics_raw"`
	Metrics1m  Duration `yaml:"metrics_1m"`
	Metrics1h  Duration `yaml:"metrics_1h"`
}

// AuthConfig controls dashboard/API authentication.
type AuthConfig struct {
	// BootstrapAdminEmail/Password create the first admin on an empty database.
	// Leave the password empty to have one generated and printed once at startup.
	BootstrapAdminEmail    string   `yaml:"bootstrap_admin_email"`
	BootstrapAdminPassword string   `yaml:"bootstrap_admin_password" secret:"true"`
	SessionTTL             Duration `yaml:"session_ttl"`
	// AgentTokenFile, if set, makes the server create an ingest token for a
	// co-located agent on first start and write it to this file (the bundled
	// compose agent reads it from a shared volume).
	AgentTokenFile string `yaml:"agent_token_file"`
	// OIDC is single sign-on through an OpenID Connect provider (docs/sso.md).
	OIDC OIDCConfig `yaml:"oidc"`
}

// AuditConfig controls the audit log of sign-ins and admin changes kept in
// meta.db (docs/admin.md).
type AuditConfig struct {
	// Retention is how long audit entries are kept.
	Retention Duration `yaml:"retention"`
}

// AgentConfig configures nex-agent.
type AgentConfig struct {
	Server       AgentServer       `yaml:"server"`
	HealthListen string            `yaml:"health_listen"`
	DataDir      string            `yaml:"data_dir"`
	Receivers    AgentReceivers    `yaml:"receivers"`
	Collectors   AgentCollectors   `yaml:"collectors"`
	Pipeline     PipelineConfig    `yaml:"pipeline"`
	Resource     map[string]string `yaml:"resource"` // extra resource attributes added to everything
	// Integrations are presets for well-known software (see docs/integrations.md).
	Integrations []Integration   `yaml:"integrations"`
	Redaction    RedactionConfig `yaml:"redaction"`
	Sampling     AgentSampling   `yaml:"sampling"`
}

// AgentServer is where the agent ships telemetry.
type AgentServer struct {
	Endpoint string `yaml:"endpoint"` // host:port of nex-server OTLP/gRPC
	Token    string `yaml:"token" secret:"true"`
	// TokenFile is read when Token is empty (e.g. a token provisioned by the server).
	TokenFile string `yaml:"token_file"`
	Insecure  bool   `yaml:"insecure"` // plaintext gRPC; only for trusted networks (e.g. a compose network)
	CAFile    string `yaml:"ca_file"`
}

// AgentReceivers are inbound data paths.
type AgentReceivers struct {
	OTLP AgentOTLPReceiver `yaml:"otlp"`
}

// AgentOTLPReceiver accepts OTLP from local applications.
type AgentOTLPReceiver struct {
	Enabled    bool   `yaml:"enabled"`
	GRPCListen string `yaml:"grpc_listen"`
	HTTPListen string `yaml:"http_listen"`
}

// AgentCollectors are zero-config telemetry sources.
type AgentCollectors struct {
	Host   HostCollector   `yaml:"host"`
	Docker DockerCollector `yaml:"docker"`
	Files  []FileCollector `yaml:"files"`
	// Prometheus scrapes /metrics endpoints.
	Prometheus PrometheusCollector `yaml:"prometheus"`
	// EventLog reads the Windows Event Log (Windows only).
	EventLog EventLogCollector `yaml:"eventlog"`
	// Kubernetes collects pod logs, metadata, events and kubelet metrics.
	Kubernetes KubernetesCollector `yaml:"kubernetes"`
}

// HostCollector gathers host metrics.
type HostCollector struct {
	Enabled  bool     `yaml:"enabled"`
	Interval Duration `yaml:"interval"`
	// RootPath points at the host filesystem when the agent runs in a container (e.g. /hostfs).
	RootPath string `yaml:"root_path"`
}

// DockerCollector gathers container logs, stats and events.
type DockerCollector struct {
	Enabled  bool     `yaml:"enabled"`
	Endpoint string   `yaml:"endpoint"` // empty = platform default socket / named pipe
	Interval Duration `yaml:"interval"`
}

// FileCollector tails log files matching globs.
type FileCollector struct {
	Include []string `yaml:"include"`
	Exclude []string `yaml:"exclude"`
	Service string   `yaml:"service"`
	// Format selects a log parser: auto (default) or a preset's format
	// (nginx, postgres, mysql, redis, caddy).
	Format string `yaml:"format"`
}

// PipelineConfig controls batching and on-disk buffering.
type PipelineConfig struct {
	BatchMaxItems int      `yaml:"batch_max_items"`
	BatchMaxWait  Duration `yaml:"batch_max_wait"`
	SpoolMaxBytes ByteSize `yaml:"spool_max_bytes"`
}

// Default returns the configuration used when no file or env override is set.
func Default() Config {
	day := 24 * time.Hour
	return Config{
		Log: LogConfig{Level: "info", Format: "json"},
		Server: ServerConfig{
			HTTP:    HTTPConfig{Listen: ":8080"},
			OTLP:    ServerOTLP{GRPCListen: ":4317"},
			DataDir: platformDir("/var/lib/nex", "server"),
			Storage: StorageConfig{Backend: StorageSQLite},
			Retention: RetentionConfig{
				Logs:       Duration(7 * day),
				Traces:     Duration(3 * day),
				MetricsRaw: Duration(7 * day),
				Metrics1m:  Duration(30 * day),
				Metrics1h:  Duration(365 * day),
			},
			Auth: AuthConfig{
				BootstrapAdminEmail: "admin@localhost",
				SessionTTL:          Duration(7 * day),
				OIDC:                defaultOIDC(),
			},
			Audit:     AuditConfig{Retention: Duration(365 * day)},
			Incidents: IncidentsConfig{Enabled: true, Sensitivity: "medium", Services: map[string]ServiceDetection{}},
			AI: AIConfig{
				Model: "claude-opus-5-5", Effort: "medium", Timeout: Duration(90 * time.Second), MaxTokens: 8192,
				AutoSummaries: true, AskMaxSteps: 8, AskTokenBudget: 200000, UserRequestsPerHour: 30,
			},
			Alerts: AlertsConfig{
				Enabled:       true,
				EvalInterval:  Duration(time.Minute),
				NotifyTimeout: Duration(10 * time.Second),
				UptimeHistory: Duration(7 * day),
				Channels:      map[string]ChannelConfig{},
			},
			Prometheus: PrometheusConfig{
				Enabled: true, Timeout: Duration(30 * time.Second),
				MaxSeries: 500, MaxPoints: 11000, MaxSamples: 5000000, MaxConcurrent: 4,
			},
			Limits:   defaultLimits(),
			Sampling: defaultServerSampling(),
			RUM: RUMConfig{
				Enabled: true, MaxBodyBytes: 64 << 10,
				TokenRequestsPerMinute: 6000, IPRequestsPerMinute: 120, MaxRoutes: 200,
			},
			Backup: BackupConfig{Interval: Duration(day), Keep: 7},
		},
		Agent: AgentConfig{
			Server:       AgentServer{Endpoint: "localhost:4317"},
			HealthListen: "127.0.0.1:13133",
			DataDir:      platformDir("/var/lib/nex-agent", "agent"),
			Receivers: AgentReceivers{OTLP: AgentOTLPReceiver{
				Enabled:    true,
				GRPCListen: "127.0.0.1:4317",
				HTTPListen: "127.0.0.1:4318",
			}},
			Collectors: AgentCollectors{
				Host:       HostCollector{Enabled: true, Interval: Duration(10 * time.Second)},
				Docker:     DockerCollector{Enabled: true, Interval: Duration(10 * time.Second)},
				Prometheus: defaultPrometheus(),
				EventLog:   defaultEventLog(),
				Kubernetes: defaultKubernetes(),
			},
			Redaction: defaultRedaction(),
			Pipeline: PipelineConfig{
				BatchMaxItems: 2048,
				BatchMaxWait:  Duration(2 * time.Second),
				SpoolMaxBytes: 256 << 20,
			},
			Sampling: defaultAgentSampling(),
		},
	}
}

// platformDir returns unixPath on Unix and %ProgramData%\nex\<sub> on Windows.
func platformDir(unixPath, sub string) string {
	if runtime.GOOS != "windows" {
		return unixPath
	}
	base := os.Getenv("ProgramData")
	if base == "" {
		base = `C:\ProgramData`
	}
	return filepath.Join(base, "nex", sub)
}
