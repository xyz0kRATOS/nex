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
	Retention RetentionConfig `yaml:"retention"`
	Auth      AuthConfig      `yaml:"auth"`
	Incidents IncidentsConfig `yaml:"incidents"`
	AI        AIConfig        `yaml:"ai"`
	// Prometheus is the Prometheus-compatible query API (docs/grafana.md).
	Prometheus PrometheusConfig `yaml:"prometheus"`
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
			},
			Incidents: IncidentsConfig{Enabled: true, Sensitivity: "medium", Services: map[string]ServiceDetection{}},
			AI: AIConfig{
				Model: "claude-opus-5-5", Effort: "medium", Timeout: Duration(90 * time.Second), MaxTokens: 8192,
				AutoSummaries: true, AskMaxSteps: 8, AskTokenBudget: 200000, UserRequestsPerHour: 30,
			},
			Prometheus: PrometheusConfig{
				Enabled: true, Timeout: Duration(30 * time.Second),
				MaxSeries: 500, MaxPoints: 11000, MaxSamples: 5000000, MaxConcurrent: 4,
			},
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
				Host:   HostCollector{Enabled: true, Interval: Duration(10 * time.Second)},
				Docker: DockerCollector{Enabled: true, Interval: Duration(10 * time.Second)},
			},
			Pipeline: PipelineConfig{
				BatchMaxItems: 2048,
				BatchMaxWait:  Duration(2 * time.Second),
				SpoolMaxBytes: 256 << 20,
			},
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
