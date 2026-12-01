package agent

import (
	"context"
	"log/slog"
	"os"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/shirou/gopsutil/v4/process"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/xyz0kRATOS/nex/internal/agent/pipeline"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// ProcessStats describes the agent's own resource use.
type ProcessStats struct {
	RSSBytes   uint64  `json:"rss_bytes"`
	CPUPercent float64 `json:"cpu_percent"` // of one core, averaged since the previous sample
	HeapBytes  uint64  `json:"heap_bytes"`
	Goroutines int     `json:"goroutines"`
}

// selfMonitor samples the agent process and reports it as metrics, so the
// "minimal footprint" claim is visible in nex itself.
type selfMonitor struct {
	proc     *process.Process
	pipe     *pipeline.Pipeline
	resource *resourcepb.Resource
	interval time.Duration
	log      *slog.Logger
	started  time.Time

	prevCPU float64
	prevAt  time.Time
	last    atomic.Pointer[ProcessStats]
}

func newSelfMonitor(pipe *pipeline.Pipeline, hostAttrs []*commonpb.KeyValue, interval time.Duration, log *slog.Logger) *selfMonitor {
	p, _ := process.NewProcess(int32(os.Getpid())) //nolint:gosec // pids fit in int32
	r := &resourcepb.Resource{Attributes: []*commonpb.KeyValue{otlpx.Str("service.name", "nex-agent")}}
	otlpx.SetMissing(r, hostAttrs)
	return &selfMonitor{proc: p, pipe: pipe, resource: r, interval: interval, log: log, started: time.Now()}
}

func (s *selfMonitor) Name() string { return "self" }

// Sample measures the process now.
func (s *selfMonitor) Sample() ProcessStats {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	st := ProcessStats{HeapBytes: ms.HeapAlloc, Goroutines: runtime.NumGoroutine()}
	if s.proc != nil {
		if mi, err := s.proc.MemoryInfo(); err == nil {
			st.RSSBytes = mi.RSS
		}
		if t, err := s.proc.Times(); err == nil {
			cpu := t.User + t.System
			now := time.Now()
			if !s.prevAt.IsZero() {
				if dt := now.Sub(s.prevAt).Seconds(); dt > 0 {
					st.CPUPercent = (cpu - s.prevCPU) / dt * 100
				}
			}
			s.prevCPU, s.prevAt = cpu, now
		}
	}
	return st
}

func (s *selfMonitor) Run(ctx context.Context) error {
	first := s.Sample() // CPU baseline; RSS is valid immediately
	s.last.Store(&first)
	tick := time.NewTicker(s.interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			st := s.Sample()
			s.last.Store(&st)
			ps := s.pipe.Stats()
			now := uint64(time.Now().UnixNano())
			start := uint64(s.started.UnixNano())
			metrics := []*metricspb.Metric{
				otlpx.UpDown("nex.agent.memory.rss", "By", now, otlpx.I(int64(st.RSSBytes))), //nolint:gosec // RSS fits
				otlpx.Gauge("nex.agent.cpu.utilization", "1", now, otlpx.F(st.CPUPercent/100)),
				otlpx.UpDown("nex.agent.spool.size", "By", now, otlpx.I(ps.Spool.Bytes)),
				otlpx.Counter("nex.agent.items.dropped", "{item}", now, start, otlpx.I(ps.DroppedItems)),
				otlpx.Counter("nex.agent.export.errors", "{error}", now, start, otlpx.I(ps.ExportErrors)),
			}
			var sent []otlpx.Point
			for sig, n := range ps.Sent {
				sent = append(sent, otlpx.I(n, otlpx.Str("signal", sig)))
			}
			metrics = append(metrics, otlpx.Counter("nex.agent.items.sent", "{item}", now, start, sent...))
			_ = s.pipe.AddMetrics(ctx, []*metricspb.ResourceMetrics{{
				Resource:     s.resource,
				ScopeMetrics: []*metricspb.ScopeMetrics{{Scope: &commonpb.InstrumentationScope{Name: "nex-agent/self"}, Metrics: metrics}},
			}})
		}
	}
}

// Latest returns the most recent sample (zero before the first one).
func (s *selfMonitor) Latest() ProcessStats {
	if p := s.last.Load(); p != nil {
		return *p
	}
	return ProcessStats{}
}
