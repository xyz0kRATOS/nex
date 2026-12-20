package config

import (
	"io/fs"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func files(m map[string]string) func(string) ([]byte, error) {
	return func(p string) ([]byte, error) {
		if v, ok := m[p]; ok {
			return []byte(v), nil
		}
		return nil, fs.ErrNotExist
	}
}

func TestDefaultsAreValid(t *testing.T) {
	c := Default()
	if err := c.ValidateServer(); err != nil {
		t.Fatalf("server defaults invalid: %v", err)
	}
	if err := c.ValidateAgent(); err != nil {
		t.Fatalf("agent defaults invalid: %v", err)
	}
}

func TestLoadNoFileUsesDefaults(t *testing.T) {
	l, err := load("", env(nil), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	if l.Source != "" {
		t.Fatalf("source = %q, want empty", l.Source)
	}
	if l.Config.Server.HTTP.Listen != ":8080" {
		t.Fatalf("listen = %q", l.Config.Server.HTTP.Listen)
	}
}

func TestLoadExplicitMissingIsError(t *testing.T) {
	if _, err := load("/nope.yaml", env(nil), files(nil)); err == nil {
		t.Fatal("expected error for missing explicit config")
	}
	if _, err := load("", env(map[string]string{"NEX_CONFIG": "/nope.yaml"}), files(nil)); err == nil {
		t.Fatal("expected error for missing NEX_CONFIG file")
	}
}

func TestLoadFileMergesOverDefaults(t *testing.T) {
	yml := `
log: {level: debug}
server:
  http: {listen: "127.0.0.1:9000"}
  retention: {logs: 14d, traces: 1d12h}
agent:
  pipeline: {spool_max_bytes: 1GiB}
  collectors:
    files:
      - include: ["/var/log/app/*.log"]
        service: app
`
	l, err := load("", env(nil), files(map[string]string{"nex.yaml": yml}))
	if err != nil {
		t.Fatal(err)
	}
	c := l.Config
	if l.Source != "nex.yaml" {
		t.Errorf("source = %q", l.Source)
	}
	if c.Log.Level != "debug" || c.Log.Format != "json" {
		t.Errorf("log = %+v (format default should survive)", c.Log)
	}
	if c.Server.HTTP.Listen != "127.0.0.1:9000" || c.Server.OTLP.GRPCListen != ":4317" {
		t.Errorf("listen merge wrong: %+v %+v", c.Server.HTTP, c.Server.OTLP)
	}
	if c.Server.Retention.Logs.Std() != 14*24*time.Hour || c.Server.Retention.Traces.Std() != 36*time.Hour {
		t.Errorf("retention = %+v", c.Server.Retention)
	}
	if c.Agent.Pipeline.SpoolMaxBytes != 1<<30 {
		t.Errorf("spool = %d", c.Agent.Pipeline.SpoolMaxBytes)
	}
	if len(c.Agent.Collectors.Files) != 1 || c.Agent.Collectors.Files[0].Service != "app" {
		t.Errorf("files = %+v", c.Agent.Collectors.Files)
	}
}

func TestUnknownKeyRejected(t *testing.T) {
	_, err := load("", env(nil), files(map[string]string{"nex.yaml": "server:\n  htpp: {}\n"}))
	if err == nil || !strings.Contains(err.Error(), "htpp") {
		t.Fatalf("want unknown-field error, got %v", err)
	}
}

func TestEnvOverridesFile(t *testing.T) {
	l, err := load("", env(map[string]string{
		"NEX_SERVER_HTTP_LISTEN":             ":7000",
		"NEX_SERVER_RETENTION_LOGS":          "2d",
		"NEX_AGENT_SERVER_INSECURE":          "true",
		"NEX_AGENT_PIPELINE_BATCH_MAX_ITEMS": "10",
		"NEX_AGENT_PIPELINE_SPOOL_MAX_BYTES": "64MiB",
		"NEX_AGENT_SERVER_TOKEN":             "s3cret",
	}), files(map[string]string{"nex.yaml": "server: {http: {listen: ':9000'}}"}))
	if err != nil {
		t.Fatal(err)
	}
	c := l.Config
	if c.Server.HTTP.Listen != ":7000" {
		t.Errorf("env should beat file: %q", c.Server.HTTP.Listen)
	}
	if c.Server.Retention.Logs.Std() != 48*time.Hour || !c.Agent.Server.Insecure ||
		c.Agent.Pipeline.BatchMaxItems != 10 || c.Agent.Pipeline.SpoolMaxBytes != 64<<20 ||
		c.Agent.Server.Token != "s3cret" {
		t.Errorf("env not applied: %+v", c)
	}
}

func TestEnvBadValue(t *testing.T) {
	_, err := load("", env(map[string]string{"NEX_AGENT_SERVER_INSECURE": "maybe"}), files(nil))
	if err == nil || !strings.Contains(err.Error(), "NEX_AGENT_SERVER_INSECURE") {
		t.Fatalf("want error naming the variable, got %v", err)
	}
	_, err = load("", env(map[string]string{"NEX_AGENT_COLLECTORS_FILES": "x"}), files(nil))
	if err == nil {
		t.Fatal("want error for file-only setting via env")
	}
}

func TestValidationErrors(t *testing.T) {
	c := Default()
	c.Log.Level = "loud"
	c.Server.HTTP.Listen = "8080"
	c.Server.Retention.Metrics1m = Duration(time.Hour)
	c.Server.HTTP.TLS.CertFile = "cert.pem"
	c.Server.Prometheus.MaxSeries = 0
	c.Server.Prometheus.Timeout = 0
	err := c.ValidateServer()
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"log.level", "server.http.listen", "metrics_raw <= metrics_1m", "cert_file and key_file", "prometheus.max_series", "prometheus.timeout"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in: %v", want, err)
		}
	}

	a := Default()
	a.Agent.Server.Endpoint = "nohost"
	a.Agent.Collectors.Files = []FileCollector{{Service: "x"}}
	a.Agent.Pipeline.SpoolMaxBytes = 10
	a.Agent.Server.Token = "nexi_abc\n"
	err = a.ValidateAgent()
	for _, want := range []string{"agent.server.endpoint", "files[0].include", "spool_max_bytes", "agent.server.token"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in: %v", want, err)
		}
	}
}

func TestRedaction(t *testing.T) {
	c := Default()
	c.Agent.Server.Token = "tok-123"
	out, err := c.YAML()
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if strings.Contains(s, "tok-123") || !strings.Contains(s, redactedValue) {
		t.Fatalf("token not redacted:\n%s", s)
	}
	if c.Agent.Server.Token != "tok-123" {
		t.Fatal("Redacted must not mutate the receiver")
	}
	if !strings.Contains(s, "logs: 7d") || !strings.Contains(s, "spool_max_bytes: 256MiB") {
		t.Fatalf("human units expected in output:\n%s", s)
	}
}

func TestParseDuration(t *testing.T) {
	cases := map[string]time.Duration{
		"10s": 10 * time.Second, "7d": 7 * 24 * time.Hour, "1d12h": 36 * time.Hour, "90m": 90 * time.Minute,
	}
	for in, want := range cases {
		got, err := ParseDuration(in)
		if err != nil || got.Std() != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", in, got.Std(), err, want)
		}
	}
	for _, bad := range []string{"", "xd", "5x", "d"} {
		if _, err := ParseDuration(bad); err == nil {
			t.Errorf("ParseDuration(%q) should fail", bad)
		}
	}
}

func TestParseByteSize(t *testing.T) {
	cases := map[string]ByteSize{
		"4096": 4096, "1KB": 1000, "1KiB": 1024, "256MiB": 256 << 20, "1.5GiB": 3 << 29, "2 gb": 2e9,
	}
	for in, want := range cases {
		got, err := ParseByteSize(in)
		if err != nil || got != want {
			t.Errorf("ParseByteSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "MiB", "12XB", "-1"} {
		if _, err := ParseByteSize(bad); err == nil {
			t.Errorf("ParseByteSize(%q) should fail", bad)
		}
	}
}

func TestRedactionCoversAllSecrets(t *testing.T) {
	c := Default()
	c.Server.AI.APIKey = "sk-ai-secret"
	c.Server.Auth.BootstrapAdminPassword = "boot-secret"
	c.Server.Alerts.Channels = map[string]ChannelConfig{
		"pd":   {Type: ChannelPagerDuty, RoutingKey: "pd-secret"},
		"hook": {Type: ChannelWebhook, URL: "https://hook.example/url-secret", Secret: "hmac-secret"},
		"mail": {Type: ChannelEmail, SMTPHost: "smtp.example.com", Password: "smtp-secret", From: "a@b.c", To: []string{"d@e.f"}},
	}
	c.Agent.Server.Token = "agent-secret"
	c.Agent.Collectors.Prometheus.Targets = []ScrapeTarget{{URL: "http://x:1/metrics", BearerToken: "scrape-secret"}}
	c.Agent.Redaction.HashSalt = "salt-secret"
	out, err := c.YAML()
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, secret := range []string{"sk-ai-secret", "boot-secret", "pd-secret", "url-secret", "hmac-secret", "smtp-secret", "agent-secret", "scrape-secret", "salt-secret"} {
		if strings.Contains(s, secret) {
			t.Errorf("%s leaked", secret)
		}
	}
	if n := strings.Count(s, redactedValue); n != 9 {
		t.Errorf("%d redacted values, want 9:\n%s", n, s)
	}
	if c.Server.AI.APIKey != "sk-ai-secret" || c.Server.Alerts.Channels["pd"].RoutingKey != "pd-secret" ||
		c.Agent.Collectors.Prometheus.Targets[0].BearerToken != "scrape-secret" {
		t.Fatal("Redacted mutated the original config")
	}
}
