package config

import (
	"os"
	"reflect"
	"testing"
)

// TestExampleConfigMatchesDefaults keeps configs/nex.example.yaml honest: it
// must parse strictly, validate, and describe exactly the built-in defaults.
func TestExampleConfigMatchesDefaults(t *testing.T) {
	const path = "../../configs/nex.example.yaml"
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got Config
	if err := decodeYAML(data, &got); err != nil {
		t.Fatalf("example does not parse: %v", err)
	}
	if err := got.ValidateServer(); err != nil {
		t.Errorf("example server section invalid: %v", err)
	}
	if err := got.ValidateAgent(); err != nil {
		t.Errorf("example agent section invalid: %v", err)
	}

	want := Default()
	// Data dirs are platform-specific in Default(); the example documents Unix.
	want.Server.DataDir, want.Agent.DataDir = "/var/lib/nex", "/var/lib/nex-agent"
	// Empty YAML collections decode to empty, non-nil values.
	want.Agent.Collectors.Files = []FileCollector{}
	want.Agent.Collectors.Prometheus.Targets = []ScrapeTarget{}
	want.Agent.Integrations = []Integration{}
	want.Agent.Collectors.Kubernetes.ExcludeNamespaces = []string{}
	want.Agent.Redaction.Custom = []RedactionRule{}
	want.Agent.Redaction.DropKeys, want.Agent.Redaction.HashKeys = []string{}, []string{}
	want.Agent.Resource = map[string]string{}
	want.Server.HTTP.TrustedProxies = []string{}
	want.Server.Auth.OIDC.AllowedEmailDomains, want.Server.Auth.OIDC.AdminGroups = []string{}, []string{}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("example drifted from defaults:\n got: %+v\nwant: %+v", got, want)
	}
}
