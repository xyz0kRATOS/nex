package kubernetes

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/xyz0kRATOS/nex/internal/agent/k8sapi"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

var kubeletScope = &commonpb.InstrumentationScope{Name: "nex-agent/kubelet"}

// summary is the kubelet's /stats/summary response (subset).
type summary struct {
	Node struct {
		NodeName string    `json:"nodeName"`
		CPU      *cpuStats `json:"cpu"`
		Memory   *memStats `json:"memory"`
	} `json:"node"`
	Pods []podStats `json:"pods"`
}

type podStats struct {
	PodRef struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		UID       string `json:"uid"`
	} `json:"podRef"`
	StartTime  *time.Time       `json:"startTime"`
	Containers []containerStats `json:"containers"`
	CPU        *cpuStats        `json:"cpu"`
	Memory     *memStats        `json:"memory"`
	Network    *netStats        `json:"network"`
}

type containerStats struct {
	Name      string     `json:"name"`
	StartTime *time.Time `json:"startTime"`
	CPU       *cpuStats  `json:"cpu"`
	Memory    *memStats  `json:"memory"`
}

type cpuStats struct {
	UsageNanoCores       *uint64 `json:"usageNanoCores"`
	UsageCoreNanoSeconds *uint64 `json:"usageCoreNanoSeconds"`
}

type memStats struct {
	WorkingSetBytes *uint64 `json:"workingSetBytes"`
	UsageBytes      *uint64 `json:"usageBytes"`
	RSSBytes        *uint64 `json:"rssBytes"`
}

type netStats struct {
	RxBytes *uint64 `json:"rxBytes"`
	TxBytes *uint64 `json:"txBytes"`
}

// kubeletScraper reads the kubelet summary API.
type kubeletScraper struct {
	url     string
	client  *http.Client
	token   func() string
	maxBody int64
	store   *Store
	host    *resourcepb.Resource // node-level metrics
	cores   float64              // CPU utilization denominator for containers without a limit
}

func (k *kubeletScraper) scrape(ctx context.Context) ([]*metricspb.ResourceMetrics, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	b, err := k8sapi.RawGet(ctx, k.client, strings.TrimSuffix(k.url, "/")+"/stats/summary", k.token(), k.maxBody)
	if err != nil {
		return nil, err
	}
	var s summary
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	return k.convert(&s, time.Now()), nil
}

func (k *kubeletScraper) convert(s *summary, now time.Time) []*metricspb.ResourceMetrics {
	ts := uint64(now.UnixNano())
	cores := k.cores
	if cores <= 0 {
		cores = float64(runtime.NumCPU())
	}
	var out []*metricspb.ResourceMetrics
	add := func(res *resourcepb.Resource, ms []*metricspb.Metric) {
		if len(ms) > 0 {
			out = append(out, &metricspb.ResourceMetrics{
				Resource: res, ScopeMetrics: []*metricspb.ScopeMetrics{{Scope: kubeletScope, Metrics: ms}},
			})
		}
	}
	// Node.
	var node []*metricspb.Metric
	if c := s.Node.CPU; c != nil && c.UsageNanoCores != nil {
		node = append(node, otlpx.Gauge("k8s.node.cpu.usage", "{cpu}", ts, otlpx.F(float64(*c.UsageNanoCores)/1e9)))
	}
	if m := s.Node.Memory; m != nil && m.WorkingSetBytes != nil {
		node = append(node, otlpx.UpDown("k8s.node.memory.working_set", "By", ts, otlpx.I(clampInt(*m.WorkingSetBytes))))
	}
	add(k.host, node)

	for _, p := range s.Pods {
		view, known := k.store.Pod(p.PodRef.UID)
		if known && !view.Collect {
			continue
		}
		podRes := view.Resource
		if !known {
			podRes = k.store.resource([]*commonpb.KeyValue{
				otlpx.Str("service.name", guessWorkloadFromPodName(p.PodRef.Name)),
				otlpx.Str("k8s.namespace.name", p.PodRef.Namespace),
				otlpx.Str("k8s.pod.name", p.PodRef.Name),
				otlpx.Str("k8s.pod.uid", p.PodRef.UID),
			})
		}
		start := uint64(0)
		if p.StartTime != nil {
			start = uint64(p.StartTime.UnixNano())
		}
		var pod []*metricspb.Metric
		if c := p.CPU; c != nil && c.UsageNanoCores != nil {
			pod = append(pod, otlpx.Gauge("k8s.pod.cpu.usage", "{cpu}", ts, otlpx.F(float64(*c.UsageNanoCores)/1e9)))
		}
		if m := p.Memory; m != nil && m.WorkingSetBytes != nil {
			pod = append(pod, otlpx.UpDown("k8s.pod.memory.working_set", "By", ts, otlpx.I(clampInt(*m.WorkingSetBytes))))
		}
		if n := p.Network; n != nil && n.RxBytes != nil && n.TxBytes != nil {
			pod = append(pod, otlpx.Counter("k8s.pod.network.io", "By", ts, start,
				otlpx.F(float64(*n.RxBytes), otlpx.Str("network.io.direction", "receive")),
				otlpx.F(float64(*n.TxBytes), otlpx.Str("network.io.direction", "transmit"))))
		}
		add(podRes, pod)

		for _, c := range p.Containers {
			res := view.Containers[c.Name]
			if res == nil {
				attrs := append([]*commonpb.KeyValue(nil), podRes.GetAttributes()...)
				res = &resourcepb.Resource{Attributes: append(attrs,
					otlpx.Str("k8s.container.name", c.Name),
					otlpx.Str("container.name", containerName(p.PodRef.Namespace, p.PodRef.Name, c.Name)))}
			}
			add(res, k.containerMetrics(c, view, ts, cores))
		}
	}
	return out
}

// containerMetrics uses the Docker collector's metric names, so the
// Infrastructure page and dashboards treat pods' containers alike.
func (k *kubeletScraper) containerMetrics(c containerStats, view PodView, ts uint64, cores float64) []*metricspb.Metric {
	var ms []*metricspb.Metric
	lim := view.limits[c.Name]
	start := uint64(0)
	if c.StartTime != nil {
		start = uint64(c.StartTime.UnixNano())
	}
	if cpu := c.CPU; cpu != nil {
		if cpu.UsageCoreNanoSeconds != nil {
			ms = append(ms, otlpx.Counter("container.cpu.time", "s", ts, start, otlpx.F(float64(*cpu.UsageCoreNanoSeconds)/1e9)))
		}
		if cpu.UsageNanoCores != nil {
			used := float64(*cpu.UsageNanoCores) / 1e9
			denom := cores
			if lim.cpu > 0 {
				denom = lim.cpu
			}
			ms = append(ms, otlpx.Gauge("container.cpu.usage", "{cpu}", ts, otlpx.F(used)))
			if denom > 0 {
				ms = append(ms, otlpx.Gauge("container.cpu.utilization", "1", ts, otlpx.F(min(used/denom, 1))))
			}
		}
	}
	if m := c.Memory; m != nil && m.WorkingSetBytes != nil {
		used := clampInt(*m.WorkingSetBytes)
		ms = append(ms, otlpx.UpDown("container.memory.usage", "By", ts, otlpx.I(used)))
		if lim.mem > 0 {
			ms = append(ms,
				otlpx.UpDown("container.memory.limit", "By", ts, otlpx.I(lim.mem)),
				otlpx.Gauge("container.memory.utilization", "1", ts, otlpx.F(float64(used)/float64(lim.mem))))
		}
	}
	if n, ok := view.restarts[c.Name]; ok {
		ms = append(ms, otlpx.UpDown("container.restarts", "{restart}", ts, otlpx.I(int64(n))))
	}
	if c.StartTime != nil {
		ms = append(ms, otlpx.Gauge("container.uptime", "s", ts, otlpx.F(time.Unix(0, int64(ts)).Sub(*c.StartTime).Seconds()))) //nolint:gosec // ts is a current UnixNano
	}
	return ms
}

func clampInt(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

func parseLimits(l map[string]string) limits {
	var out limits
	if v, ok := ParseQuantity(l["cpu"]); ok {
		out.cpu = v
	}
	if v, ok := ParseQuantity(l["memory"]); ok {
		out.mem = int64(v)
	}
	return out
}

// ParseQuantity parses a Kubernetes resource quantity such as "500m", "2",
// "128Mi", "1G" or "1e3".
func ParseQuantity(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	suffixes := []struct {
		s string
		m float64
	}{
		{"Ki", 1 << 10},
		{"Mi", 1 << 20},
		{"Gi", 1 << 30},
		{"Ti", 1 << 40},
		{"Pi", 1 << 50},
		{"Ei", 1 << 60},
		{"n", 1e-9},
		{"u", 1e-6},
		{"m", 1e-3},
		{"k", 1e3},
		{"M", 1e6},
		{"G", 1e9},
		{"T", 1e12},
		{"P", 1e15},
		{"E", 1e18},
	}
	mult := 1.0
	for _, sf := range suffixes {
		if num, ok := strings.CutSuffix(s, sf.s); ok {
			s, mult = num, sf.m
			break
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 || math.IsInf(v, 0) || math.IsNaN(v) {
		return 0, false
	}
	return v * mult, true
}
