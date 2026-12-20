package config

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// ValidateCommon checks settings shared by every binary.
func (c *Config) ValidateCommon() error {
	var errs []error
	switch strings.ToLower(c.Log.Level) {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, fmt.Errorf("log.level: must be debug, info, warn or error (got %q)", c.Log.Level))
	}
	switch strings.ToLower(c.Log.Format) {
	case "json", "text":
	default:
		errs = append(errs, fmt.Errorf("log.format: must be json or text (got %q)", c.Log.Format))
	}
	return errors.Join(errs...)
}

// ValidateServer checks the settings nex-server uses.
func (c *Config) ValidateServer() error {
	s := c.Server
	errs := []error{c.ValidateCommon()}
	errs = append(errs,
		checkListen("server.http.listen", s.HTTP.Listen),
		checkListen("server.otlp.grpc_listen", s.OTLP.GRPCListen),
		checkTLS("server.http.tls", s.HTTP.TLS),
	)
	if _, err := ParsePrefixes(s.HTTP.TrustedProxies); err != nil {
		errs = append(errs, fmt.Errorf("server.http.trusted_proxies: %w", err))
	}
	if s.DataDir == "" {
		errs = append(errs, errors.New("server.data_dir: required"))
	}
	switch s.Storage.Backend {
	case StorageSQLite:
	case "clickhouse":
		errs = append(errs, errors.New(`server.storage.backend: "clickhouse" is not implemented yet; use "sqlite" (see docs/storage-backends.md)`))
	default:
		errs = append(errs, fmt.Errorf(`server.storage.backend: unknown backend %q; only "sqlite" is implemented (ClickHouse is not implemented yet)`, s.Storage.Backend))
	}
	if s.Backup.Interval.Std() < time.Hour {
		errs = append(errs, fmt.Errorf("server.backup.interval: must be at least 1h (got %s)", s.Backup.Interval))
	}
	if s.Backup.Keep < 1 {
		errs = append(errs, fmt.Errorf("server.backup.keep: must be at least 1 (got %d)", s.Backup.Keep))
	}
	r := s.Retention
	for _, d := range []struct {
		name string
		v    Duration
	}{
		{"logs", r.Logs},
		{"traces", r.Traces},
		{"metrics_raw", r.MetricsRaw},
		{"metrics_1m", r.Metrics1m},
		{"metrics_1h", r.Metrics1h},
	} {
		if d.v.Std() < time.Hour {
			errs = append(errs, fmt.Errorf("server.retention.%s: must be at least 1h (got %s)", d.name, d.v))
		}
	}
	if r.Metrics1m < r.MetricsRaw || r.Metrics1h < r.Metrics1m {
		errs = append(errs, errors.New("server.retention: expected metrics_raw <= metrics_1m <= metrics_1h"))
	}
	presets := map[string]bool{"low": true, "medium": true, "high": true}
	if !presets[s.Incidents.Sensitivity] {
		errs = append(errs, fmt.Errorf("server.incidents.sensitivity: must be low, medium or high (got %q)", s.Incidents.Sensitivity))
	}
	for name, o := range s.Incidents.Services {
		if o.Sensitivity != "" && !presets[o.Sensitivity] {
			errs = append(errs, fmt.Errorf("server.incidents.services.%s.sensitivity: must be low, medium or high (got %q)", name, o.Sensitivity))
		}
		if o.ErrorRate < 0 || o.ErrorRate > 1 {
			errs = append(errs, fmt.Errorf("server.incidents.services.%s.error_rate: must be between 0 and 1", name))
		}
		if o.P95 < 0 {
			errs = append(errs, fmt.Errorf("server.incidents.services.%s.p95: must not be negative", name))
		}
	}
	errs = append(errs, s.AI.validate())
	if s.HTTP.PublicURL != "" {
		if err := checkHTTPURL(s.HTTP.PublicURL); err != nil {
			errs = append(errs, fmt.Errorf("server.http.public_url: %w", err))
		}
	}
	al := s.Alerts
	if al.EvalInterval.Std() < 10*time.Second {
		errs = append(errs, errors.New("server.alerts.eval_interval: must be at least 10s"))
	}
	if al.NotifyTimeout.Std() < time.Second || al.NotifyTimeout.Std() > 2*time.Minute {
		errs = append(errs, errors.New("server.alerts.notify_timeout: must be between 1s and 2m"))
	}
	if al.UptimeHistory.Std() < time.Hour {
		errs = append(errs, errors.New("server.alerts.uptime_history: must be at least 1h"))
	}
	for name, ch := range al.Channels {
		if !ValidChannelName(name) {
			errs = append(errs, fmt.Errorf("server.alerts.channels.%s: name may only contain letters, digits, '_', '.' and '-' (max 64)", name))
		}
		if err := ch.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("server.alerts.channels.%s: %w", name, err))
		}
	}
	errs = append(errs, s.Prometheus.validate())
	errs = append(errs, s.Limits.validate(), s.Sampling.validate())
	if rum := s.RUM; rum.MaxBodyBytes < 1<<10 || rum.MaxBodyBytes > 1<<20 {
		errs = append(errs, errors.New("server.rum.max_body_bytes: must be between 1KiB and 1MiB"))
	}
	if s.RUM.TokenRequestsPerMinute < 1 || s.RUM.IPRequestsPerMinute < 1 {
		errs = append(errs, errors.New("server.rum: token_requests_per_minute and ip_requests_per_minute must be at least 1"))
	}
	if s.RUM.MaxRoutes < 1 || s.RUM.MaxRoutes > 10000 {
		errs = append(errs, errors.New("server.rum.max_routes: must be between 1 and 10000"))
	}
	if s.Auth.SessionTTL.Std() < 5*time.Minute {
		errs = append(errs, errors.New("server.auth.session_ttl: must be at least 5m"))
	}
	errs = append(errs, s.validateOIDC())
	if s.Audit.Retention.Std() < 24*time.Hour {
		errs = append(errs, errors.New("server.audit.retention: must be at least 1d"))
	}
	return errors.Join(errs...)
}

// ValidateAgent checks the settings nex-agent uses.
func (c *Config) ValidateAgent() error {
	a := c.Agent
	errs := []error{c.ValidateCommon()}
	if _, _, err := net.SplitHostPort(a.Server.Endpoint); err != nil {
		errs = append(errs, fmt.Errorf("agent.server.endpoint: want host:port (got %q)", a.Server.Endpoint))
	}
	if strings.IndexFunc(a.Server.Token, func(r rune) bool { return r < 0x21 || r > 0x7e }) >= 0 {
		errs = append(errs, errors.New("agent.server.token: contains whitespace or non-printable characters (check for a trailing newline)"))
	}
	if a.Server.Insecure && a.Server.CAFile != "" {
		errs = append(errs, errors.New("agent.server: insecure and ca_file are mutually exclusive"))
	}
	errs = append(errs, checkListen("agent.health_listen", a.HealthListen))
	if a.DataDir == "" {
		errs = append(errs, errors.New("agent.data_dir: required"))
	}
	if o := a.Receivers.OTLP; o.Enabled {
		errs = append(errs,
			checkListen("agent.receivers.otlp.grpc_listen", o.GRPCListen),
			checkListen("agent.receivers.otlp.http_listen", o.HTTPListen))
	}
	if h := a.Collectors.Host; h.Enabled && h.Interval.Std() < time.Second {
		errs = append(errs, errors.New("agent.collectors.host.interval: must be at least 1s"))
	}
	if d := a.Collectors.Docker; d.Enabled && d.Interval.Std() < time.Second {
		errs = append(errs, errors.New("agent.collectors.docker.interval: must be at least 1s"))
	}
	for i, f := range a.Collectors.Files {
		if len(f.Include) == 0 {
			errs = append(errs, fmt.Errorf("agent.collectors.files[%d].include: at least one glob required", i))
		}
		if !validLogFormat(f.Format) {
			errs = append(errs, fmt.Errorf("agent.collectors.files[%d].format: unknown format %q", i, f.Format))
		}
	}
	errs = append(errs, c.validateAgentSources())
	p := a.Pipeline
	if p.BatchMaxItems < 1 || p.BatchMaxItems > 100_000 {
		errs = append(errs, errors.New("agent.pipeline.batch_max_items: must be between 1 and 100000"))
	}
	if p.BatchMaxWait.Std() < 100*time.Millisecond {
		errs = append(errs, errors.New("agent.pipeline.batch_max_wait: must be at least 100ms"))
	}
	if p.SpoolMaxBytes < 1<<20 {
		errs = append(errs, errors.New("agent.pipeline.spool_max_bytes: must be at least 1MiB"))
	}
	errs = append(errs, a.Sampling.validate())
	return errors.Join(errs...)
}

func checkListen(field, addr string) error {
	if _, port, err := net.SplitHostPort(addr); err != nil || port == "" {
		return fmt.Errorf("%s: want [host]:port (got %q)", field, addr)
	}
	return nil
}

func checkTLS(field string, t TLSConfig) error {
	if (t.CertFile == "") != (t.KeyFile == "") {
		return fmt.Errorf("%s: cert_file and key_file must be set together", field)
	}
	return nil
}

func (p PrometheusConfig) validate() error {
	var errs []error
	if t := p.Timeout.Std(); t < time.Second || t > 10*time.Minute {
		errs = append(errs, errors.New("server.prometheus.timeout: must be between 1s and 10m"))
	}
	if p.MaxSeries < 1 || p.MaxSeries > 100000 {
		errs = append(errs, errors.New("server.prometheus.max_series: must be between 1 and 100000"))
	}
	if p.MaxPoints < 100 || p.MaxPoints > 100000 {
		errs = append(errs, errors.New("server.prometheus.max_points: must be between 100 and 100000"))
	}
	if p.MaxSamples < 10000 || p.MaxSamples > 500000000 {
		errs = append(errs, errors.New("server.prometheus.max_samples: must be between 10000 and 500000000"))
	}
	if p.MaxConcurrent < 1 || p.MaxConcurrent > 64 {
		errs = append(errs, errors.New("server.prometheus.max_concurrent: must be between 1 and 64"))
	}
	return errors.Join(errs...)
}

func (a AIConfig) validate() error {
	var errs []error
	if a.Enabled && strings.TrimSpace(a.APIKey) == "" {
		errs = append(errs, errors.New("server.ai.api_key: required when server.ai.enabled is true (set NEX_SERVER_AI_API_KEY)"))
	}
	if strings.TrimSpace(a.Model) == "" {
		errs = append(errs, errors.New("server.ai.model: required"))
	}
	switch a.Effort {
	case "", "low", "medium", "high":
	default:
		errs = append(errs, fmt.Errorf("server.ai.effort: must be low, medium or high (got %q)", a.Effort))
	}
	if t := a.Timeout.Std(); t < 5*time.Second || t > 10*time.Minute {
		errs = append(errs, errors.New("server.ai.timeout: must be between 5s and 10m"))
	}
	if a.MaxTokens < 1024 || a.MaxTokens > 64000 {
		errs = append(errs, errors.New("server.ai.max_tokens: must be between 1024 and 64000"))
	}
	if a.AskMaxSteps < 1 || a.AskMaxSteps > 20 {
		errs = append(errs, errors.New("server.ai.ask_max_steps: must be between 1 and 20"))
	}
	if a.AskTokenBudget < 10000 || a.AskTokenBudget > 2000000 {
		errs = append(errs, errors.New("server.ai.ask_token_budget: must be between 10000 and 2000000"))
	}
	if a.UserRequestsPerHour < 1 || a.UserRequestsPerHour > 10000 {
		errs = append(errs, errors.New("server.ai.user_requests_per_hour: must be between 1 and 10000"))
	}
	return errors.Join(errs...)
}
