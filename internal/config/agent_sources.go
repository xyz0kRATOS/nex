package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// This file holds the agent's extra data sources (Prometheus scraping,
// Windows Event Log, integration presets) and agent-side redaction.

// PrometheusCollector scrapes Prometheus/OpenMetrics text endpoints.
type PrometheusCollector struct {
	// Interval and Timeout are the defaults for targets that set none.
	Interval Duration `yaml:"interval"`
	Timeout  Duration `yaml:"timeout"`
	// MaxResponseBytes bounds one scrape body (after decompression).
	MaxResponseBytes ByteSize `yaml:"max_response_bytes"`
	// SampleLimit fails a scrape that returns more samples than this.
	SampleLimit int `yaml:"sample_limit"`
	// DockerDiscovery scrapes containers labelled nex.scrape=true (needs the
	// Docker collector).
	DockerDiscovery bool           `yaml:"docker_discovery"`
	Targets         []ScrapeTarget `yaml:"targets"`
}

// ScrapeTarget is one statically configured endpoint.
type ScrapeTarget struct {
	URL      string            `yaml:"url"`     // e.g. http://localhost:9100/metrics
	Service  string            `yaml:"service"` // service.name; default: the host:port
	Interval Duration          `yaml:"interval"`
	Timeout  Duration          `yaml:"timeout"`
	Labels   map[string]string `yaml:"labels"` // added as resource attributes
	// Format is "prometheus" (default; also accepts OpenMetrics text) or
	// "nginx_stub_status".
	Format          string    `yaml:"format"`
	BearerToken     string    `yaml:"bearer_token" secret:"true"`
	BearerTokenFile string    `yaml:"bearer_token_file"`
	TLS             ScrapeTLS `yaml:"tls"`
}

// ScrapeTLS configures HTTPS scrapes.
type ScrapeTLS struct {
	CAFile             string `yaml:"ca_file"`
	CertFile           string `yaml:"cert_file"` // client certificate (mTLS)
	KeyFile            string `yaml:"key_file"`
	ServerName         string `yaml:"server_name"`
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify"`
}

// EventLogCollector reads the Windows Event Log. Ignored on other platforms.
type EventLogCollector struct {
	Enabled bool `yaml:"enabled"`
	// Channels to subscribe to, e.g. Application, System, Security (Security
	// requires running as an administrator or LocalSystem).
	Channels []string `yaml:"channels"`
}

// Integration is a preset for well-known software: log paths, a log parser
// and a metrics endpoint.
type Integration struct {
	Type    string `yaml:"type"`    // postgres | mysql | redis | nginx | caddy
	Service string `yaml:"service"` // service.name; default: the type
	// Logs overrides the preset's log file globs; an explicit empty list
	// disables file tailing for this integration.
	Logs []string `yaml:"logs"`
	// Metrics is the URL to scrape. Empty uses the preset's default (if
	// any); "none" disables scraping.
	Metrics string `yaml:"metrics"`
}

// IntegrationTypes lists the supported integration presets.
var IntegrationTypes = []string{"caddy", "mysql", "nginx", "postgres", "redis"}

// RedactionConfig masks sensitive data in logs and spans before export.
type RedactionConfig struct {
	Enabled bool `yaml:"enabled"`
	// Built-in rules.
	CreditCards  bool `yaml:"credit_cards"`  // 13-19 digit numbers passing the Luhn check
	JWTs         bool `yaml:"jwts"`          // eyJ... tokens
	BearerTokens bool `yaml:"bearer_tokens"` // Authorization: Bearer/Basic ..., token=...
	APIKeys      bool `yaml:"api_keys"`      // well-known key formats (GitHub, Slack, Stripe, Google, ...)
	AWSKeys      bool `yaml:"aws_keys"`      // AKIA/ASIA access key IDs, aws_secret_access_key=...
	Passwords    bool `yaml:"passwords"`     // password=..., "password": "...", user:pass@ in URLs
	Emails       bool `yaml:"emails"`
	IPv4         bool `yaml:"ipv4"`
	// Custom regular expressions (RE2 syntax) and their replacements.
	Custom []RedactionRule `yaml:"custom"`
	// DropKeys removes attributes with these keys; HashKeys replaces their
	// values with a salted SHA-256 prefix. Keys match case-insensitively.
	DropKeys []string `yaml:"drop_keys"`
	HashKeys []string `yaml:"hash_keys"`
	HashSalt string   `yaml:"hash_salt" secret:"true"`
}

// RedactionRule is a custom pattern.
type RedactionRule struct {
	Name        string `yaml:"name"`
	Pattern     string `yaml:"pattern"`
	Replacement string `yaml:"replacement"` // may use $1-style group references; default [REDACTED:<name>]
}

func defaultPrometheus() PrometheusCollector {
	return PrometheusCollector{
		Interval:         Duration(30 * time.Second),
		Timeout:          Duration(10 * time.Second),
		MaxResponseBytes: 4 << 20,
		SampleLimit:      50_000,
		DockerDiscovery:  true,
	}
}

func defaultEventLog() EventLogCollector {
	return EventLogCollector{Enabled: true, Channels: []string{"Application", "System"}}
}

func defaultRedaction() RedactionConfig {
	return RedactionConfig{
		Enabled:     true,
		CreditCards: true, JWTs: true, BearerTokens: true, APIKeys: true, AWSKeys: true, Passwords: true,
	}
}

// validateAgentSources checks the Prometheus, event log, integration and
// redaction settings.
func (c *Config) validateAgentSources() error {
	a := c.Agent
	var errs []error
	p := a.Collectors.Prometheus
	if p.Interval.Std() < time.Second {
		errs = append(errs, errors.New("agent.collectors.prometheus.interval: must be at least 1s"))
	}
	if p.Timeout.Std() < 100*time.Millisecond {
		errs = append(errs, errors.New("agent.collectors.prometheus.timeout: must be at least 100ms"))
	}
	if p.MaxResponseBytes < 1<<10 {
		errs = append(errs, errors.New("agent.collectors.prometheus.max_response_bytes: must be at least 1KiB"))
	}
	if p.SampleLimit < 1 {
		errs = append(errs, errors.New("agent.collectors.prometheus.sample_limit: must be at least 1"))
	}
	for i, t := range p.Targets {
		errs = append(errs, validateTarget(fmt.Sprintf("agent.collectors.prometheus.targets[%d]", i), t))
	}
	if e := a.Collectors.EventLog; e.Enabled && len(e.Channels) == 0 {
		errs = append(errs, errors.New("agent.collectors.eventlog.channels: at least one channel required when enabled"))
	}
	errs = append(errs, a.Collectors.Kubernetes.validate())
	for i, in := range a.Integrations {
		field := fmt.Sprintf("agent.integrations[%d]", i)
		if !slices.Contains(IntegrationTypes, in.Type) {
			errs = append(errs, fmt.Errorf("%s.type: must be one of %s (got %q)", field, strings.Join(IntegrationTypes, ", "), in.Type))
		}
		if in.Metrics != "" && in.Metrics != "none" {
			if err := checkScrapeURL(in.Metrics); err != nil {
				errs = append(errs, fmt.Errorf("%s.metrics: %w", field, err))
			}
		}
	}
	for i, r := range a.Redaction.Custom {
		field := fmt.Sprintf("agent.redaction.custom[%d]", i)
		if r.Name == "" {
			errs = append(errs, fmt.Errorf("%s.name: required", field))
		}
		if r.Pattern == "" {
			errs = append(errs, fmt.Errorf("%s.pattern: required", field))
		} else if _, err := regexp.Compile(r.Pattern); err != nil {
			errs = append(errs, fmt.Errorf("%s.pattern: %w", field, err))
		}
	}
	return errors.Join(errs...)
}

func validateTarget(field string, t ScrapeTarget) error {
	var errs []error
	if err := checkScrapeURL(t.URL); err != nil {
		errs = append(errs, fmt.Errorf("%s.url: %w", field, err))
	}
	if t.Interval != 0 && t.Interval.Std() < time.Second {
		errs = append(errs, fmt.Errorf("%s.interval: must be at least 1s", field))
	}
	if t.Timeout != 0 && t.Timeout.Std() < 100*time.Millisecond {
		errs = append(errs, fmt.Errorf("%s.timeout: must be at least 100ms", field))
	}
	switch t.Format {
	case "", "prometheus", "nginx_stub_status":
	default:
		errs = append(errs, fmt.Errorf("%s.format: must be prometheus or nginx_stub_status (got %q)", field, t.Format))
	}
	if t.BearerToken != "" && t.BearerTokenFile != "" {
		errs = append(errs, fmt.Errorf("%s: bearer_token and bearer_token_file are mutually exclusive", field))
	}
	if (t.TLS.CertFile == "") != (t.TLS.KeyFile == "") {
		errs = append(errs, fmt.Errorf("%s.tls: cert_file and key_file must be set together", field))
	}
	return errors.Join(errs...)
}

func checkScrapeURL(s string) error {
	u, err := url.Parse(s)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("want an http:// or https:// URL (got %q)", s)
	}
	return nil
}

// LogFormats are the values accepted by agent.collectors.files[].format.
var LogFormats = []string{"auto", "caddy", "mysql", "nginx", "postgres", "redis"}

func validLogFormat(f string) bool { return f == "" || slices.Contains(LogFormats, f) }
