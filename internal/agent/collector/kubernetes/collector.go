// Package kubernetes collects telemetry when nex-agent runs as a DaemonSet:
// container logs from /var/log/pods (CRI and Docker json-file formats), pod
// metadata for k8s.* resource attributes (via a list+watch of this node's
// pods), cluster events (on one elected agent), container lifecycle events,
// kubelet resource metrics, and Prometheus scrape targets from pod
// annotations. It talks to the API server with plain HTTP (package k8sapi),
// not client-go, to stay within the agent's memory budget.
package kubernetes

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/xyz0kRATOS/nex/internal/agent/collector/filetail"
	"github.com/xyz0kRATOS/nex/internal/agent/k8sapi"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// Sink receives telemetry (the pipeline implements it).
type Sink interface {
	AddLogs(ctx context.Context, rl []*logspb.ResourceLogs) error
	AddMetrics(ctx context.Context, rm []*metricspb.ResourceMetrics) error
}

var lifecycleScope = &commonpb.InstrumentationScope{Name: "nex-agent/k8s-pods"}

// Options configure New.
type Options struct {
	Config    config.KubernetesCollector
	Sink      Sink
	HostAttrs []*commonpb.KeyValue
	DataDir   string
	UserAgent string
	Log       *slog.Logger
	Getenv    func(string) string // default os.Getenv
}

// Collector runs the Kubernetes data sources.
type Collector struct {
	cfg       config.KubernetesCollector
	sink      Sink
	log       *slog.Logger
	getenv    func(string) string
	node      string
	client    *k8sapi.Client // nil when the API is not reachable (logs still work)
	store     *Store
	hostAttrs []*commonpb.KeyValue
	logs      *filetail.Collector

	fbMu     sync.Mutex
	fallback map[string]*resourcepb.Resource // log resources of pods without metadata
}

// New prepares the collector. It fails only on invalid settings; an
// unreachable or unauthorized API server is retried at run time.
func New(o Options) (*Collector, error) {
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	cfg := o.Config
	c := &Collector{
		cfg: cfg, sink: o.Sink, log: o.Log, getenv: o.Getenv,
		node:     NodeName(cfg.NodeName, o.Getenv),
		fallback: map[string]*resourcepb.Resource{},
	}
	c.hostAttrs = append(slices.Clone(o.HostAttrs), otlpx.Str("k8s.node.name", c.node))
	if cfg.Metadata || cfg.Events || cfg.KubeletMetrics {
		server := cfg.APIServer
		if server == "" {
			if s, err := k8sapi.InClusterServer(o.Getenv); err == nil {
				server = s
			}
		}
		if server == "" {
			o.Log.Warn("kubernetes api server unknown (set agent.collectors.kubernetes.api_server); pod metadata, events and kubelet metrics are off")
		} else {
			cl, err := k8sapi.New(k8sapi.Config{
				Server: server, TokenFile: cfg.TokenFile, CAFile: cfg.CAFile,
				InsecureSkipVerify: cfg.InsecureSkipVerify,
				MaxResponseBytes:   int64(cfg.MaxResponseBytes),
				UserAgent:          o.UserAgent,
			})
			if err != nil {
				return nil, err
			}
			c.client = cl
		}
	}
	var get getMetaFunc
	if c.client != nil {
		get = APIGetMeta(c.client)
	}
	c.store = NewStore(c.node, cfg.PodLabels, c.hostAttrs, get)
	c.store.onEvent = c.lifecycle
	if cfg.Logs {
		c.logs = filetail.NewDynamic(filetail.Dynamic{
			Name:           "kubernetes-logs",
			CheckpointFile: "k8s-logs.json",
			Discover:       func() []string { return DiscoverLogs(cfg.LogPath, c.skipLog) },
			Describe:       c.describeLog,
			NewDecoder:     func(string) filetail.Decoder { return NewDecoder() },
		}, o.Sink, c.hostAttrs, o.DataDir, o.Log.With("source", "pod-logs"))
	}
	return c, nil
}

// NodeName returns the configured node name, else $NODE_NAME, else the host
// name (which is the node name for host-network pods).
func NodeName(configured string, getenv func(string) string) string {
	for _, v := range []string{configured, getenv("NODE_NAME"), getenv("K8S_NODE_NAME")} {
		if v != "" {
			return v
		}
	}
	h, _ := os.Hostname()
	return h
}

// Node returns this node's name.
func (c *Collector) Node() string { return c.node }

// Store returns the pod metadata store (empty unless metadata is enabled).
func (c *Collector) Store() *Store { return c.store }

// HostAttrs returns the host attributes plus k8s.node.name.
func (c *Collector) HostAttrs() []*commonpb.KeyValue { return c.hostAttrs }

// Runner is an agent collector.
type Runner interface {
	Name() string
	Run(ctx context.Context) error
}

// Runners returns the agent collectors to start.
func (c *Collector) Runners() []Runner {
	out := []Runner{c}
	if c.logs != nil {
		out = append(out, &logsRunner{c})
	}
	return out
}

// Name implements Runner.
func (c *Collector) Name() string { return "kubernetes" }

// Run watches pods, events and the kubelet until ctx is cancelled.
func (c *Collector) Run(ctx context.Context) error {
	if c.client == nil {
		<-ctx.Done()
		return nil
	}
	c.log.Info("kubernetes collector starting", "node", c.node, "metadata", c.cfg.Metadata,
		"events", c.cfg.Events, "kubelet_metrics", c.cfg.KubeletMetrics, "logs", c.cfg.Logs)
	var wg sync.WaitGroup
	if c.cfg.Metadata {
		wg.Go(func() { c.watchPods(ctx) })
	}
	if c.cfg.Events {
		wg.Go(func() { c.runEvents(ctx) })
	}
	if c.cfg.KubeletMetrics {
		wg.Go(func() { c.runKubelet(ctx) })
	}
	wg.Wait()
	return nil
}

func (c *Collector) watchPods(ctx context.Context) {
	lw := &k8sapi.ListWatch[k8sapi.Pod, *k8sapi.Pod]{
		Client:    c.client,
		Path:      "/api/v1/pods",
		Query:     url.Values{"fieldSelector": {"spec.nodeName=" + c.node}},
		OnReplace: func(items []*k8sapi.Pod) { c.store.Replace(ctx, items) },
		OnEvent: func(typ string, p *k8sapi.Pod) {
			if typ == k8sapi.Deleted {
				c.store.Delete(p)
				return
			}
			c.store.Upsert(ctx, p)
		},
		Log: c.log,
	}
	lw.Run(ctx)
}

func (c *Collector) runEvents(ctx context.Context) {
	conv := newEventConverter(c.store, APIGetPod(c.client), APIGetMeta(c.client))
	collect := func(ctx context.Context) {
		c.log.Info("collecting cluster events")
		lw := &k8sapi.ListWatch[k8sapi.Event, *k8sapi.Event]{
			Client:  c.client,
			Path:    "/api/v1/events",
			OnlyNew: true,
			OnEvent: func(typ string, e *k8sapi.Event) {
				if typ == k8sapi.Deleted {
					return // events expire (TTL); not news
				}
				if rl, ok := conv.convert(ctx, e); ok {
					if err := c.sink.AddLogs(ctx, rl); err != nil && ctx.Err() == nil {
						c.log.Debug("kubernetes event dropped", "err", err)
					}
				}
			},
			Log: c.log,
		}
		lw.Run(ctx)
	}
	if !c.cfg.LeaderElection {
		collect(ctx)
		return
	}
	le := &k8sapi.LeaderElector{
		Client:    c.client,
		Namespace: c.leaseNamespace(),
		Name:      c.cfg.LeaseName,
		Identity:  c.identity(),
		Log:       c.log,
	}
	le.Run(ctx, collect)
}

func (c *Collector) leaseNamespace() string {
	if c.cfg.LeaseNamespace != "" {
		return c.cfg.LeaseNamespace
	}
	if ns := c.getenv("POD_NAMESPACE"); ns != "" {
		return ns
	}
	if b, err := os.ReadFile(k8sapi.DefaultNamespaceFile); err == nil {
		if ns := strings.TrimSpace(string(b)); ns != "" {
			return ns
		}
	}
	return "default"
}

func (c *Collector) identity() string {
	if p := c.getenv("POD_NAME"); p != "" {
		return p
	}
	h, _ := os.Hostname()
	return h + "_" + c.node
}

func (c *Collector) runKubelet(ctx context.Context) {
	endpoint := c.cfg.KubeletEndpoint
	if endpoint == "" {
		host := c.getenv("NODE_IP")
		if host == "" {
			host = c.node
		}
		endpoint = "https://" + net.JoinHostPort(host, "10250")
	}
	tlsCfg, err := k8sapi.TLSConfig(c.cfg.CAFile, c.cfg.KubeletInsecureSkipVerify)
	if err != nil {
		c.log.Warn("kubelet metrics disabled", "err", err)
		return
	}
	k := &kubeletScraper{
		url:     endpoint,
		client:  &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{TLSClientConfig: tlsCfg, MaxIdleConnsPerHost: 1}},
		token:   func() string { return c.client.Token(false) },
		maxBody: int64(c.cfg.MaxResponseBytes),
		store:   c.store,
		host:    &resourcepb.Resource{Attributes: c.hostAttrs},
	}
	if !c.waitMetadata(ctx) {
		return
	}
	tick := time.NewTicker(c.cfg.KubeletInterval.Std())
	defer tick.Stop()
	ok := true
	for {
		rm, err := k.scrape(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil && ok:
			c.log.Warn("kubelet stats unavailable (check RBAC nodes/stats and kubelet TLS; see docs/kubernetes.md)", "url", endpoint, "err", err)
			ok = false
		case err != nil:
			c.log.Debug("kubelet stats unavailable", "url", endpoint, "err", err)
		default:
			if !ok {
				c.log.Info("kubelet stats recovered", "url", endpoint)
				ok = true
			}
			if err := c.sink.AddMetrics(ctx, rm); err != nil && ctx.Err() == nil {
				c.log.Debug("kubelet metrics dropped", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// lifecycle ships a container restart/OOM record from the pod watch.
func (c *Collector) lifecycle(res *resourcepb.Resource, lr *logspb.LogRecord) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.sink.AddLogs(ctx, []*logspb.ResourceLogs{{
		Resource: res, ScopeLogs: []*logspb.ScopeLogs{{Scope: lifecycleScope, LogRecords: []*logspb.LogRecord{lr}}},
	}})
}

// skipLog filters discovered log files: excluded namespaces and pods
// annotated nex.io/collect: "false".
func (c *Collector) skipLog(ref LogRef) bool {
	return slices.Contains(c.cfg.ExcludeNamespaces, ref.Namespace) || c.store.Excluded(ref.UID)
}

// describeLog returns a pod log file's resource: from pod metadata when
// known, else from what the path tells (namespace, pod, uid, container).
func (c *Collector) describeLog(path string) (*resourcepb.Resource, string, []*commonpb.KeyValue) {
	ref, ok := ParseLogPath(c.cfg.LogPath, path)
	if !ok {
		return nil, "", nil
	}
	if res, format, ok := c.store.Container(ref.UID, ref.Container); ok {
		return res, format, nil
	}
	c.fbMu.Lock()
	defer c.fbMu.Unlock()
	key := ref.UID + "/" + ref.Container
	if r := c.fallback[key]; r != nil {
		return r, "", nil
	}
	if len(c.fallback) >= 4096 {
		clear(c.fallback)
	}
	r := c.store.resource([]*commonpb.KeyValue{
		otlpx.Str("service.name", guessWorkloadFromPodName(ref.Pod)),
		otlpx.Str("k8s.namespace.name", ref.Namespace),
		otlpx.Str("k8s.pod.name", ref.Pod),
		otlpx.Str("k8s.pod.uid", ref.UID),
		otlpx.Str("k8s.container.name", ref.Container),
		otlpx.Str("container.name", containerName(ref.Namespace, ref.Pod, ref.Container)),
		otlpx.Str("k8s.node.name", c.node),
	})
	c.fallback[key] = r
	return r, "", nil
}

// logsRunner starts pod log tailing once pod metadata is loaded (or after a
// short wait), so the first files opened already carry full attributes and
// opted-out pods are skipped.
type logsRunner struct{ c *Collector }

func (l *logsRunner) Name() string { return l.c.logs.Name() }

func (l *logsRunner) Run(ctx context.Context) error {
	if !l.c.waitMetadata(ctx) {
		return nil
	}
	return l.c.logs.Run(ctx)
}

// waitMetadata waits (up to 15s) for the first pod list, so data collected
// right after start is attributed fully. It returns false if ctx ends first.
func (c *Collector) waitMetadata(ctx context.Context) bool {
	if c.client == nil || !c.cfg.Metadata {
		return true
	}
	deadline := time.Now().Add(15 * time.Second)
	for !c.store.Ready() && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
	return true
}
