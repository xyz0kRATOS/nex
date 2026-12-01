package host

import (
	"context"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

type sink struct {
	mu  sync.Mutex
	got []*metricspb.ResourceMetrics
}

func (s *sink) AddMetrics(_ context.Context, rm []*metricspb.ResourceMetrics) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, rm...)
	return nil
}

func (s *sink) names() map[string]*metricspb.Metric {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]*metricspb.Metric{}
	for _, rm := range s.got {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				out[m.Name] = m
			}
		}
	}
	return out
}

// TestCollectsRealHostMetrics runs against the machine executing the test
// (Linux in CI, Windows locally) and checks the core metrics appear.
func TestCollectsRealHostMetrics(t *testing.T) {
	s := &sink{}
	c := New(config.HostCollector{Enabled: true, Interval: config.Duration(50 * time.Millisecond)}, s,
		[]*commonpb.KeyValue{otlpx.Str("host.name", "test")}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = c.Run(ctx); close(done) }()

	want := []string{
		"system.cpu.utilization", "system.cpu.logical.count", "system.memory.usage",
		"system.memory.utilization", "system.memory.limit", "system.network.io", "system.uptime",
	}
	if runtime.GOOS == "linux" {
		want = append(want, "system.cpu.load_average.1m")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got := s.names()
		missing := 0
		for _, w := range want {
			if got[w] == nil {
				missing++
			}
		}
		if missing == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done

	got := s.names()
	for _, w := range want {
		if got[w] == nil {
			t.Errorf("missing metric %s (have %d metrics)", w, len(got))
		}
	}
	if u := got["system.memory.utilization"]; u != nil {
		v := u.GetGauge().DataPoints[0].GetAsDouble()
		if v <= 0 || v > 1 {
			t.Errorf("memory utilization %v out of (0,1]", v)
		}
	}
	if s.got[0].Resource.Attributes[0].Value.GetStringValue() != "test" {
		t.Error("resource not attached")
	}
}

func TestCPUUtilization(t *testing.T) {
	prev := cpu.TimesStat{User: 10, System: 5, Idle: 85}
	cur := cpu.TimesStat{User: 40, System: 15, Idle: 145} // +30 user, +10 system, +60 idle = 100
	pts := cpuUtilization(prev, cur)
	got := map[string]float64{}
	for _, p := range pts {
		got[p.Attrs[0].Value.GetStringValue()] = p.Value
	}
	if got["user"] != 0.3 || got["system"] != 0.1 || got["idle"] != 0.6 {
		t.Fatalf("got %v", got)
	}
	if cpuUtilization(cur, cur) != nil {
		t.Fatal("zero delta should yield nil")
	}
}

func TestFilters(t *testing.T) {
	if !ignoredFS("tmpfs", "/tmp") || !ignoredFS("ext4", "/var/lib/docker/overlay2/x") || ignoredFS("ext4", "/") || !ignoredFS("iso9660", "/mnt/cdrom") {
		t.Error("filesystem filter wrong")
	}
	if !ignoredIface("veth1234") || !ignoredIface("lo") || ignoredIface("eth0") {
		t.Error("interface filter wrong")
	}
	if !ignoredDisk("loop0") || ignoredDisk("nvme0n1") {
		t.Error("disk filter wrong")
	}
}
