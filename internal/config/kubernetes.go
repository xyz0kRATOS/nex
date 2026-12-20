package config

import (
	"errors"
	"net/url"
	"time"
)

// KubernetesCollector collects pod logs, pod metadata, cluster events and
// kubelet metrics when the agent runs as a DaemonSet (see docs/kubernetes.md).
type KubernetesCollector struct {
	// Enabled forces the collector on; AutoDetect turns it on when the agent
	// runs in a pod (KUBERNETES_SERVICE_HOST is set).
	Enabled    bool `yaml:"enabled"`
	AutoDetect bool `yaml:"auto_detect"`
	// NodeName is this node; empty: $NODE_NAME, else the host name.
	NodeName string `yaml:"node_name"`
	// APIServer is the API URL; empty: https://$KUBERNETES_SERVICE_HOST:$KUBERNETES_SERVICE_PORT.
	APIServer          string `yaml:"api_server"`
	TokenFile          string `yaml:"token_file"`
	CAFile             string `yaml:"ca_file"`
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify"`
	// MaxResponseBytes bounds one API response (and one watch event).
	MaxResponseBytes ByteSize `yaml:"max_response_bytes"`

	// Logs tails container logs under LogPath (/var/log/pods/<ns>_<pod>_<uid>/<container>/<n>.log).
	Logs              bool     `yaml:"logs"`
	LogPath           string   `yaml:"log_path"`
	ExcludeNamespaces []string `yaml:"exclude_namespaces"`

	// Metadata watches this node's pods and adds k8s.* attributes to logs,
	// metrics and OTLP data received from pods.
	Metadata bool `yaml:"metadata"`
	// PodLabels are copied to k8s.pod.label.<key> resource attributes.
	PodLabels []string `yaml:"pod_labels"`

	// Events ships cluster events as logs. With LeaderElection only one agent
	// (the holder of the LeaseName lease) does it.
	Events         bool   `yaml:"events"`
	LeaderElection bool   `yaml:"leader_election"`
	LeaseNamespace string `yaml:"lease_namespace"` // empty: the agent's own namespace
	LeaseName      string `yaml:"lease_name"`

	// KubeletMetrics reads pod/container CPU and memory from the kubelet
	// summary API (/stats/summary).
	KubeletMetrics bool `yaml:"kubelet_metrics"`
	// KubeletEndpoint is the kubelet base URL; empty: https://$NODE_IP:10250
	// (or the node name when NODE_IP is not set).
	KubeletEndpoint           string   `yaml:"kubelet_endpoint"`
	KubeletInsecureSkipVerify bool     `yaml:"kubelet_insecure_skip_verify"`
	KubeletInterval           Duration `yaml:"kubelet_interval"`

	// PrometheusDiscovery scrapes this node's pods annotated
	// prometheus.io/scrape: "true" (prometheus.io/port, prometheus.io/path).
	PrometheusDiscovery bool `yaml:"prometheus_discovery"`
}

// Active reports whether the collector should run.
func (k KubernetesCollector) Active(getenv func(string) string) bool {
	return k.Enabled || (k.AutoDetect && getenv("KUBERNETES_SERVICE_HOST") != "")
}

func defaultKubernetes() KubernetesCollector {
	return KubernetesCollector{ //nolint:gosec // token_file is a path, not a credential
		AutoDetect:       true,
		TokenFile:        "/var/run/secrets/kubernetes.io/serviceaccount/token",
		CAFile:           "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt",
		MaxResponseBytes: 32 << 20,
		Logs:             true,
		LogPath:          "/var/log/pods",
		Metadata:         true,
		PodLabels: []string{
			"app", "app.kubernetes.io/name", "app.kubernetes.io/instance", "app.kubernetes.io/version",
			"app.kubernetes.io/component", "app.kubernetes.io/part-of",
		},
		Events:              true,
		LeaderElection:      true,
		LeaseName:           "nex-agent-events",
		KubeletMetrics:      true,
		KubeletInterval:     Duration(30 * time.Second),
		PrometheusDiscovery: true,
	}
}

func (k KubernetesCollector) validate() error {
	var errs []error
	if k.APIServer != "" {
		if u, err := url.Parse(k.APIServer); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			errs = append(errs, errors.New("agent.collectors.kubernetes.api_server: want an https:// URL"))
		}
	}
	if k.KubeletEndpoint != "" {
		if u, err := url.Parse(k.KubeletEndpoint); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			errs = append(errs, errors.New("agent.collectors.kubernetes.kubelet_endpoint: want an https:// URL"))
		}
	}
	if k.MaxResponseBytes < 1<<20 {
		errs = append(errs, errors.New("agent.collectors.kubernetes.max_response_bytes: must be at least 1MiB"))
	}
	if k.Logs && k.LogPath == "" {
		errs = append(errs, errors.New("agent.collectors.kubernetes.log_path: required when logs is true"))
	}
	if k.Events && k.LeaderElection && k.LeaseName == "" {
		errs = append(errs, errors.New("agent.collectors.kubernetes.lease_name: required with leader_election"))
	}
	if k.KubeletMetrics && k.KubeletInterval.Std() < 5*time.Second {
		errs = append(errs, errors.New("agent.collectors.kubernetes.kubelet_interval: must be at least 5s"))
	}
	return errors.Join(errs...)
}
