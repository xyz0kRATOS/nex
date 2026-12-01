// Package host collects host metrics using OpenTelemetry semantic-convention
// names (system.cpu.*, system.memory.*, system.filesystem.*, system.disk.*,
// system.network.*). It works on Linux and Windows; load average is Linux-only.
package host

import (
	"context"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/common"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/shirou/gopsutil/v4/net"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/xyz0kRATOS/nex/internal/agent/hostinfo"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// Sink receives collected metrics (the pipeline implements it).
type Sink interface {
	AddMetrics(ctx context.Context, rm []*metricspb.ResourceMetrics) error
}

// Collector samples host metrics on an interval.
type Collector struct {
	cfg      config.HostCollector
	sink     Sink
	resource *resourcepb.Resource
	log      *slog.Logger

	prevCPU  *cpu.TimesStat
	bootTime uint64
}

// New returns a host collector emitting under the given resource.
func New(cfg config.HostCollector, sink Sink, resource []*commonpb.KeyValue, log *slog.Logger) *Collector {
	return &Collector{cfg: cfg, sink: sink, resource: &resourcepb.Resource{Attributes: resource}, log: log}
}

// Name implements the agent collector interface.
func (c *Collector) Name() string { return "host" }

// Run collects until ctx is cancelled.
func (c *Collector) Run(ctx context.Context) error {
	hctx := hostinfo.Context(ctx, c.cfg.RootPath)
	if bt, err := host.BootTimeWithContext(hctx); err == nil {
		c.bootTime = bt * uint64(time.Second)
	}
	// Prime the CPU baseline so the first emitted sample has a real delta.
	if t, err := cpu.TimesWithContext(hctx, false); err == nil && len(t) > 0 {
		c.prevCPU = &t[0]
	}
	tick := time.NewTicker(c.cfg.Interval.Std())
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			metrics := c.Collect(hctx)
			if len(metrics) == 0 {
				continue
			}
			rm := []*metricspb.ResourceMetrics{{
				Resource:     c.resource,
				ScopeMetrics: []*metricspb.ScopeMetrics{{Scope: scope, Metrics: metrics}},
			}}
			if err := c.sink.AddMetrics(ctx, rm); err != nil && ctx.Err() == nil {
				c.log.Warn("host metrics dropped", "err", err)
			}
		}
	}
}

var scope = &commonpb.InstrumentationScope{Name: "nex-agent/host"}

// Collect takes one sample. Sources that fail are skipped (and logged at
// debug) so one unsupported metric never blocks the rest.
func (c *Collector) Collect(ctx context.Context) []*metricspb.Metric {
	now := uint64(time.Now().UnixNano())
	var out []*metricspb.Metric
	add := func(m ...*metricspb.Metric) { out = append(out, m...) }
	skip := func(what string, err error) { c.log.Debug("host metric unavailable", "metric", what, "err", err) }

	// CPU
	if t, err := cpu.TimesWithContext(ctx, false); err != nil || len(t) == 0 {
		skip("cpu", err)
	} else {
		if c.prevCPU != nil {
			if pts := cpuUtilization(*c.prevCPU, t[0]); pts != nil {
				add(otlpx.Gauge("system.cpu.utilization", "1", now, pts...))
			}
		}
		c.prevCPU = &t[0]
	}
	if n, err := cpu.CountsWithContext(ctx, true); err == nil {
		add(otlpx.UpDown("system.cpu.logical.count", "{cpu}", now, otlpx.I(int64(n))))
	}
	if runtime.GOOS == "linux" {
		if l, err := load.AvgWithContext(ctx); err == nil {
			add(
				otlpx.Gauge("system.cpu.load_average.1m", "{thread}", now, otlpx.F(l.Load1)),
				otlpx.Gauge("system.cpu.load_average.5m", "{thread}", now, otlpx.F(l.Load5)),
				otlpx.Gauge("system.cpu.load_average.15m", "{thread}", now, otlpx.F(l.Load15)),
			)
		}
	}

	// Memory
	if v, err := mem.VirtualMemoryWithContext(ctx); err != nil {
		skip("memory", err)
	} else {
		state := func(s string) *commonpb.KeyValue { return otlpx.Str("system.memory.state", s) }
		pts := []otlpx.Point{otlpx.I(clamp(v.Used), state("used")), otlpx.I(clamp(v.Free), state("free"))}
		if runtime.GOOS == "linux" {
			pts = append(pts, otlpx.I(clamp(v.Cached), state("cached")), otlpx.I(clamp(v.Buffers), state("buffers")))
		}
		add(
			otlpx.UpDown("system.memory.usage", "By", now, pts...),
			otlpx.UpDown("system.memory.limit", "By", now, otlpx.I(clamp(v.Total))),
			otlpx.Gauge("system.memory.utilization", "1", now, otlpx.F(v.UsedPercent/100, state("used"))),
		)
	}

	// Filesystems
	if parts, err := disk.PartitionsWithContext(ctx, false); err != nil {
		skip("filesystem", err)
	} else {
		var usage, util []otlpx.Point
		seen := map[string]bool{}
		for _, p := range parts {
			if ignoredFS(p.Fstype, p.Mountpoint) || seen[p.Device] || strings.HasPrefix(p.Device, "/dev/loop") {
				continue
			}
			seen[p.Device] = true
			u, err := disk.UsageWithContext(ctx, filepath.Join(c.cfg.RootPath, p.Mountpoint))
			if err != nil || u.Total == 0 {
				continue
			}
			attrs := []*commonpb.KeyValue{
				otlpx.Str("system.device", p.Device), otlpx.Str("system.filesystem.mountpoint", p.Mountpoint),
				otlpx.Str("system.filesystem.type", p.Fstype),
			}
			with := func(state string) []*commonpb.KeyValue {
				return append(append([]*commonpb.KeyValue{}, attrs...), otlpx.Str("system.filesystem.state", state))
			}
			usage = append(usage, otlpx.I(clamp(u.Used), with("used")...), otlpx.I(clamp(u.Free), with("free")...))
			util = append(util, otlpx.F(u.UsedPercent/100, attrs...))
		}
		if len(usage) > 0 {
			add(otlpx.UpDown("system.filesystem.usage", "By", now, usage...),
				otlpx.Gauge("system.filesystem.utilization", "1", now, util...))
		}
	}

	// Disk I/O
	if io, err := disk.IOCountersWithContext(ctx); err != nil {
		skip("disk io", err)
	} else {
		var bytes, ops []otlpx.Point
		for name, d := range io {
			if ignoredDisk(name) {
				continue
			}
			dev := otlpx.Str("system.device", name)
			r, w := otlpx.Str("disk.io.direction", "read"), otlpx.Str("disk.io.direction", "write")
			bytes = append(bytes, otlpx.I(clamp(d.ReadBytes), dev, r), otlpx.I(clamp(d.WriteBytes), dev, w))
			ops = append(ops, otlpx.I(clamp(d.ReadCount), dev, r), otlpx.I(clamp(d.WriteCount), dev, w))
		}
		if len(bytes) > 0 {
			add(otlpx.Counter("system.disk.io", "By", now, c.bootTime, bytes...),
				otlpx.Counter("system.disk.operations", "{operation}", now, c.bootTime, ops...))
		}
	}

	// Network
	if ifs, err := c.netCounters(ctx); err != nil {
		skip("network", err)
	} else {
		var bytes, errs, drops []otlpx.Point
		for _, n := range ifs {
			if ignoredIface(n.Name) {
				continue
			}
			dev := otlpx.Str("network.interface.name", n.Name)
			tx, rx := otlpx.Str("network.io.direction", "transmit"), otlpx.Str("network.io.direction", "receive")
			bytes = append(bytes, otlpx.I(clamp(n.BytesSent), dev, tx), otlpx.I(clamp(n.BytesRecv), dev, rx))
			errs = append(errs, otlpx.I(clamp(n.Errout), dev, tx), otlpx.I(clamp(n.Errin), dev, rx))
			drops = append(drops, otlpx.I(clamp(n.Dropout), dev, tx), otlpx.I(clamp(n.Dropin), dev, rx))
		}
		if len(bytes) > 0 {
			add(otlpx.Counter("system.network.io", "By", now, c.bootTime, bytes...),
				otlpx.Counter("system.network.errors", "{error}", now, c.bootTime, errs...),
				otlpx.Counter("system.network.dropped", "{packet}", now, c.bootTime, drops...))
		}
	}

	if up, err := host.UptimeWithContext(ctx); err == nil {
		add(otlpx.Gauge("system.uptime", "s", now, otlpx.F(float64(up))))
	}
	return out
}

// netCounters reads per-interface counters. In a container, /proc/net is the
// container's own network namespace, so read the host's via PID 1 instead.
func (c *Collector) netCounters(ctx context.Context) ([]net.IOCountersStat, error) {
	if c.cfg.RootPath != "" && runtime.GOOS == "linux" {
		// gopsutil reads <HOST_PROC>/net/dev, so aim HOST_PROC at /proc/1.
		ctx = context.WithValue(ctx, common.EnvKey, common.EnvMap{
			common.HostProcEnvKey: filepath.Join(c.cfg.RootPath, "proc", "1"),
		})
	}
	return net.IOCountersWithContext(ctx, true)
}

// cpuUtilization returns per-state CPU utilization (0..1) between two samples.
func cpuUtilization(prev, cur cpu.TimesStat) []otlpx.Point {
	total := func(t cpu.TimesStat) float64 {
		// Guest time is already included in user/nice on Linux.
		return t.User + t.System + t.Idle + t.Nice + t.Iowait + t.Irq + t.Softirq + t.Steal
	}
	dt := total(cur) - total(prev)
	if dt <= 0 {
		return nil
	}
	frac := func(a, b float64) float64 { return max(0, min(1, (b-a)/dt)) }
	st := func(s string) *commonpb.KeyValue { return otlpx.Str("cpu.mode", s) }
	return []otlpx.Point{
		otlpx.F(frac(prev.User+prev.Nice, cur.User+cur.Nice), st("user")),
		otlpx.F(frac(prev.System+prev.Irq+prev.Softirq, cur.System+cur.Irq+cur.Softirq), st("system")),
		otlpx.F(frac(prev.Iowait, cur.Iowait), st("iowait")),
		otlpx.F(frac(prev.Steal, cur.Steal), st("steal")),
		otlpx.F(frac(prev.Idle, cur.Idle), st("idle")),
	}
}

var pseudoFS = map[string]bool{
	"autofs": true, "binfmt_misc": true, "bpf": true, "cgroup": true, "cgroup2": true, "configfs": true,
	"debugfs": true, "devpts": true, "devtmpfs": true, "fusectl": true, "hugetlbfs": true, "mqueue": true,
	"nsfs": true, "overlay": true, "proc": true, "pstore": true, "rpc_pipefs": true, "securityfs": true,
	"squashfs": true, "sysfs": true, "tmpfs": true, "tracefs": true, "ramfs": true, "nfsd": true,
	"fuse.lxcfs": true, "efivarfs": true,
	// Read-only images are always 100% full; reporting them hides real disks.
	"iso9660": true, "udf": true, "erofs": true,
}

func ignoredFS(fstype, mount string) bool {
	if pseudoFS[fstype] {
		return true
	}
	for _, p := range []string{"/proc", "/sys", "/dev", "/run", "/var/lib/docker/", "/snap/"} {
		if strings.HasPrefix(mount, p) {
			return true
		}
	}
	return false
}

func ignoredDisk(name string) bool {
	for _, p := range []string{"loop", "ram", "zram", "sr", "fd"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func ignoredIface(name string) bool {
	if name == "lo" || strings.HasPrefix(name, "Loopback") {
		return true
	}
	// Per-container virtual interfaces are covered by container metrics.
	for _, p := range []string{"veth", "docker", "br-", "cni", "flannel", "cali", "vxlan", "tunl", "isatap"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func clamp(v uint64) int64 {
	if v > 1<<63-1 {
		return 1<<63 - 1
	}
	return int64(v)
}
