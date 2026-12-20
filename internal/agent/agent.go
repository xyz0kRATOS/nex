// Package agent wires up nex-agent: collectors and the local OTLP receiver
// feed the pipeline, which batches, buffers to disk and ships to nex-server.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"

	"github.com/xyz0kRATOS/nex/internal/agent/collector/docker"
	"github.com/xyz0kRATOS/nex/internal/agent/collector/eventlog"
	"github.com/xyz0kRATOS/nex/internal/agent/collector/filetail"
	"github.com/xyz0kRATOS/nex/internal/agent/collector/host"
	"github.com/xyz0kRATOS/nex/internal/agent/collector/kubernetes"
	"github.com/xyz0kRATOS/nex/internal/agent/collector/prom"
	"github.com/xyz0kRATOS/nex/internal/agent/exporter"
	"github.com/xyz0kRATOS/nex/internal/agent/hostinfo"
	"github.com/xyz0kRATOS/nex/internal/agent/integrations"
	"github.com/xyz0kRATOS/nex/internal/agent/pipeline"
	"github.com/xyz0kRATOS/nex/internal/agent/receiver"
	"github.com/xyz0kRATOS/nex/internal/agent/redact"
	"github.com/xyz0kRATOS/nex/internal/agent/spool"
	"github.com/xyz0kRATOS/nex/internal/cli"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/health"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
	"github.com/xyz0kRATOS/nex/internal/version"
)

// App is the nex-agent command definition.
var App = cli.App{
	Name:        "nex-agent",
	Summary:     "nex telemetry agent",
	ServiceName: "nex-agent",
	Validate:    (*config.Config).ValidateAgent,
	HealthURL: func(c *config.Config) string {
		return cli.LocalURL(c.Agent.HealthListen, false, "/healthz")
	},
	LogFile: func(c *config.Config) string { return filepath.Join(c.Agent.DataDir, "nex-agent.log") },
	Run:     Run,
}

type collector interface {
	Name() string
	Run(ctx context.Context) error
}

// Run starts nex-agent and blocks until ctx is cancelled. Shutdown order:
// collectors and receiver stop first, then the pipeline flushes everything
// still in memory to the disk spool, so nothing collected is lost.
func Run(ctx context.Context, l config.Loaded, log *slog.Logger) error {
	cfg := l.Config.Agent
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}

	info := hostinfo.Detect(ctx, cfg.Collectors.Host.RootPath)
	hostAttrs := withOverrides(info.Attributes(), cfg.Resource)

	sp, err := spool.Open(filepath.Join(cfg.DataDir, "spool"), int64(cfg.Pipeline.SpoolMaxBytes))
	if err != nil {
		return fmt.Errorf("open spool: %w", err)
	}
	if cfg.Server.Token == "" && cfg.Server.TokenFile != "" {
		b, err := os.ReadFile(cfg.Server.TokenFile)
		if err != nil {
			return fmt.Errorf("read agent.server.token_file: %w", err)
		}
		cfg.Server.Token = strings.TrimSpace(string(b))
	}
	exp, err := exporter.New(cfg.Server, "nex-agent/"+version.Version)
	if err != nil {
		return fmt.Errorf("exporter: %w", err)
	}
	defer exp.Close()
	if cfg.Server.Token == "" {
		log.Warn("agent.server.token is empty; the server will reject telemetry once ingestion auth is enabled")
	}

	redactor, err := redact.New(cfg.Redaction)
	if err != nil {
		return fmt.Errorf("redaction: %w", err)
	}
	pcfg := pipeline.Config{
		MaxItems: cfg.Pipeline.BatchMaxItems,
		MaxWait:  cfg.Pipeline.BatchMaxWait.Std(),
	}
	if redactor != nil {
		pcfg.Processor = redactor // applies to collectors and the OTLP receiver alike
	}
	pipe := pipeline.New(pcfg, exp, sp, log.With("component", "pipeline"))

	sampler := newSampler(cfg.Sampling, pipe, log)
	var k8s *kubernetes.Collector
	if kc := cfg.Collectors.Kubernetes; kc.Active(os.Getenv) {
		k8s, err = kubernetes.New(kubernetes.Options{
			Config: kc, Sink: pipe, HostAttrs: hostAttrs, DataDir: cfg.DataDir,
			UserAgent: "nex-agent/" + version.Version, Log: log.With("component", "kubernetes"),
		})
		if err != nil {
			return fmt.Errorf("kubernetes: %w", err)
		}
		hostAttrs = k8s.HostAttrs() // adds k8s.node.name
	}

	self := newSelfMonitor(pipe, hostAttrs, 30*time.Second, log)
	collectors := []collector{self}
	cc := cfg.Collectors
	presetFiles, presetTargets := integrations.Expand(cfg.Integrations, runtime.GOOS)
	files := append(slices.Clone(cc.Files), presetFiles...)
	if cc.Host.Enabled {
		collectors = append(collectors, host.New(cc.Host, pipe, hostAttrs, log.With("component", "host")))
	}
	var dockerC *docker.Collector
	if cc.Docker.Enabled {
		var sink docker.Sink = pipe
		if k8s != nil && cc.Kubernetes.Metadata {
			sink = k8s.Store().WrapDockerSink(pipe) // pods on the Docker runtime (cri-dockerd)
		}
		dockerC = docker.New(cc.Docker, sink, hostAttrs, cfg.DataDir, log.With("component", "docker"))
		collectors = append(collectors, dockerC)
	}
	if len(files) > 0 {
		collectors = append(collectors, filetail.New(files, pipe, hostAttrs, cfg.DataDir, log.With("component", "files")))
	}
	if k8s != nil {
		for _, r := range k8s.Runners() {
			collectors = append(collectors, r)
		}
	}
	dockerDisc := dockerC != nil && cc.Prometheus.DockerDiscovery
	k8sDisc := k8s != nil && cc.Kubernetes.Metadata && cc.Kubernetes.PrometheusDiscovery
	if len(cc.Prometheus.Targets)+len(presetTargets) > 0 || dockerDisc || k8sDisc {
		var discover prom.Discoverer
		if dockerDisc || k8sDisc {
			discover = discoverTargets(dockerC, dockerDisc, k8s, k8sDisc)
		}
		promCfg := cc.Prometheus
		promCfg.DockerDiscovery = discover != nil // gates the discoverer, which covers pods too
		pc, err := prom.New(promCfg, presetTargets, pipe, hostAttrs, discover, "nex-agent/"+version.Version, log.With("component", "prometheus"))
		if err != nil {
			return err
		}
		collectors = append(collectors, pc)
	}
	if cc.EventLog.Enabled && eventlog.Supported {
		collectors = append(collectors, eventlog.New(cc.EventLog, pipe, hostAttrs, cfg.DataDir, log.With("component", "eventlog")))
	}
	if cfg.Receivers.OTLP.Enabled {
		rcv := receiver.New(cfg.Receivers.OTLP, pipe, hostAttrs, log.With("component", "otlp"))
		if k8s != nil && cc.Kubernetes.Metadata {
			rcv.PeerEnricher = k8s.Store().EnrichFromPeer // OTLP from pods gets k8s.* attributes
		}
		collectors = append(collectors, &receiverRunner{rcv})
	}

	names := make([]string, len(collectors))
	for i, c := range collectors {
		names[i] = c.Name()
	}
	log.Info("agent configured", "host", info.Name, "server", cfg.Server.Endpoint, "collectors", names,
		"spooled_batches", sp.Len())

	// The pipeline outlives the collectors so their final records are flushed.
	pipeCtx, pipeCancel := context.WithCancel(context.WithoutCancel(ctx))
	defer pipeCancel()
	pipeDone := make(chan struct{})
	go func() { pipe.Run(pipeCtx); close(pipeDone) }()
	// The sampler stops after the collectors and before the pipeline, so
	// buffered traces are decided and flushed.
	sampCtx, sampCancel := context.WithCancel(context.WithoutCancel(ctx))
	defer sampCancel()
	sampDone := make(chan struct{})
	go func() { sampler.Run(sampCtx); close(sampDone) }()

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	var fatal error
	var fatalOnce sync.Once
	var wg sync.WaitGroup
	for _, c := range collectors {
		wg.Go(func() {
			if err := c.Run(runCtx); err != nil && runCtx.Err() == nil {
				fatalOnce.Do(func() { fatal = fmt.Errorf("%s: %w", c.Name(), err) })
				stop()
			}
		})
	}

	reg := health.New(2 * time.Second)
	reg.Add("data_dir", health.DirWritable(cfg.DataDir))
	mux := http.NewServeMux()
	reg.Register(mux)
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version":    version.Version,
			"host":       info.Name,
			"collectors": names,
			"process":    self.Latest(),
			"pipeline":   pipe.Stats(),
			"redactions": redactor.Count(),
			"sampling":   sampler.Stats(),
		})
	})
	wg.Go(func() {
		if err := cli.Serve(runCtx, cli.NewHTTPServer(cfg.HealthListen, mux), config.TLSConfig{}, log); err != nil && runCtx.Err() == nil {
			fatalOnce.Do(func() { fatal = fmt.Errorf("health server: %w", err) })
			stop()
		}
	})

	<-runCtx.Done()
	log.Info("stopping collectors")
	waitTimeout(&wg, 10*time.Second, log)
	sampCancel()
	<-sampDone
	pipeCancel()
	<-pipeDone
	st := pipe.Stats()
	log.Info("pipeline flushed", "sent", st.Sent, "spooled_batches", st.Spool.Batches, "dropped_items", st.DroppedItems)
	return fatal
}

// discoverTargets merges Docker label and Kubernetes pod annotation scrape
// discovery.
func discoverTargets(d *docker.Collector, useDocker bool, k *kubernetes.Collector, useK8s bool) prom.Discoverer {
	var dock prom.Discoverer
	if useDocker {
		dock = dockerTargets(d)
	}
	return func() []prom.Container {
		var out []prom.Container
		if dock != nil {
			out = dock()
		}
		if useK8s {
			out = append(out, k.Store().ScrapeTargets()...)
		}
		return out
	}
}

// dockerTargets adapts the Docker collector's container list for scrape
// discovery.
func dockerTargets(d *docker.Collector) prom.Discoverer {
	return func() []prom.Container {
		list := d.Containers()
		out := make([]prom.Container, len(list))
		for i, c := range list {
			out[i] = prom.Container{
				ID: c.ID, Name: c.Name, Labels: c.Labels, IPs: c.IPs, Ports: c.Ports,
				HostNet: c.HostNet, Resource: c.Resource,
			}
		}
		return out
	}
}

type receiverRunner struct{ r *receiver.Receiver }

func (r *receiverRunner) Name() string                  { return "otlp" }
func (r *receiverRunner) Run(ctx context.Context) error { return r.r.Run(ctx) }

// withOverrides applies agent.resource on top of detected host attributes.
func withOverrides(attrs []*commonpb.KeyValue, overrides map[string]string) []*commonpb.KeyValue {
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		replaced := false
		for i, a := range attrs {
			if a.Key == k {
				attrs[i] = otlpx.Str(k, overrides[k])
				replaced = true
			}
		}
		if !replaced {
			attrs = append(attrs, otlpx.Str(k, overrides[k]))
		}
	}
	return attrs
}

func waitTimeout(wg *sync.WaitGroup, d time.Duration, log *slog.Logger) {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		log.Warn("collectors did not stop in time; continuing shutdown")
	}
}
