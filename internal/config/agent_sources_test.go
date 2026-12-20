package config

import (
	"strings"
	"testing"
)

func TestValidateAgentSources(t *testing.T) {
	c := Default()
	c.Agent.Collectors.Prometheus.Targets = []ScrapeTarget{
		{URL: "ftp://x/metrics"},
		{URL: "http://localhost:9100/metrics", Format: "bogus", BearerToken: "a", BearerTokenFile: "b"},
		{URL: "https://localhost:9100/metrics", TLS: ScrapeTLS{CertFile: "c"}},
	}
	c.Agent.Collectors.EventLog.Channels = nil
	c.Agent.Integrations = []Integration{{Type: "oracle"}, {Type: "caddy", Metrics: "localhost:2019"}}
	c.Agent.Redaction.Custom = []RedactionRule{{Pattern: "("}}
	c.Agent.Collectors.Files = []FileCollector{{Include: []string{"/x"}, Format: "apache"}}
	err := c.ValidateAgent()
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{
		"targets[0].url", "targets[1].format", "mutually exclusive", "targets[2].tls",
		"eventlog.channels", "integrations[0].type", "integrations[1].metrics",
		"custom[0].name", "custom[0].pattern", "files[0].format",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}

	ok := Default()
	ok.Agent.Collectors.Prometheus.Targets = []ScrapeTarget{{URL: "http://localhost:9100/metrics", Format: "nginx_stub_status"}}
	ok.Agent.Integrations = []Integration{{Type: "nginx", Metrics: "none"}, {Type: "postgres", Metrics: "http://localhost:9187/metrics"}}
	ok.Agent.Redaction.Custom = []RedactionRule{{Name: "id", Pattern: `CUST-\d+`}}
	if err := ok.ValidateAgent(); err != nil {
		t.Fatal(err)
	}
}

func TestRedactionCoversScrapeTargets(t *testing.T) {
	c := Default()
	c.Agent.Collectors.Prometheus.Targets = []ScrapeTarget{{URL: "http://x:1/metrics", BearerToken: "scrape-secret"}}
	c.Agent.Redaction.HashSalt = "salty"
	out, err := c.YAML()
	if err != nil {
		t.Fatal(err)
	}
	if s := string(out); strings.Contains(s, "scrape-secret") || strings.Contains(s, "salty") {
		t.Fatalf("secret leaked:\n%s", s)
	}
	if c.Agent.Collectors.Prometheus.Targets[0].BearerToken != "scrape-secret" {
		t.Fatal("Redacted mutated the original slice")
	}
}
