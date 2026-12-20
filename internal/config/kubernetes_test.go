package config

import (
	"strings"
	"testing"
	"time"
)

func TestKubernetesActive(t *testing.T) {
	k := Default().Agent.Collectors.Kubernetes
	inPod := func(string) string { return "10.96.0.1" }
	outside := func(string) string { return "" }
	if k.Active(outside) || !k.Active(inPod) {
		t.Fatal("auto-detect should follow KUBERNETES_SERVICE_HOST")
	}
	k.AutoDetect = false
	if k.Active(inPod) {
		t.Fatal("auto_detect: false must stay off")
	}
	k.Enabled = true
	if !k.Active(outside) {
		t.Fatal("enabled: true forces it on")
	}
}

func TestKubernetesValidation(t *testing.T) {
	c := Default()
	k := &c.Agent.Collectors.Kubernetes
	k.APIServer = "not a url"
	k.KubeletEndpoint = "ftp://x"
	k.MaxResponseBytes = 10
	k.LogPath = ""
	k.LeaseName = ""
	k.KubeletInterval = Duration(time.Second)
	err := c.ValidateAgent()
	if err == nil {
		t.Fatal("want errors")
	}
	for _, want := range []string{"api_server", "kubelet_endpoint", "max_response_bytes", "log_path", "lease_name", "kubelet_interval"} {
		if !strings.Contains(err.Error(), "agent.collectors.kubernetes."+want) {
			t.Errorf("missing %s error in %v", want, err)
		}
	}
}

func TestKubernetesEnvOverride(t *testing.T) {
	c := Default()
	env := map[string]string{
		"NEX_AGENT_COLLECTORS_KUBERNETES_NODE_NAME":          "node-7",
		"NEX_AGENT_COLLECTORS_KUBERNETES_EXCLUDE_NAMESPACES": "kube-system, nex",
		"NEX_AGENT_COLLECTORS_KUBERNETES_EVENTS":             "false",
	}
	if err := applyEnv(&c, func(k string) (string, bool) { v, ok := env[k]; return v, ok }); err != nil {
		t.Fatal(err)
	}
	k := c.Agent.Collectors.Kubernetes
	if k.NodeName != "node-7" || k.Events || len(k.ExcludeNamespaces) != 2 || k.ExcludeNamespaces[1] != "nex" {
		t.Fatalf("env not applied: %+v", k)
	}
}
