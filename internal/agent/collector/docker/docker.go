package docker

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/shirou/gopsutil/v4/mem"

	"github.com/xyz0kRATOS/nex/internal/agent/integrations"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// Sink receives collected telemetry (the pipeline implements it).
type Sink interface {
	AddLogs(ctx context.Context, rl []*logspb.ResourceLogs) error
	AddMetrics(ctx context.Context, rm []*metricspb.ResourceMetrics) error
}

// Container labels understood by nex.
const (
	LabelService   = "nex.service"   // overrides service.name
	LabelNamespace = "nex.namespace" // overrides service.namespace
	LabelCollect   = "nex.collect"   // "false" excludes the container entirely
	// LabelLogFormat picks the log parser (nginx, postgres, mysql, redis,
	// caddy, or auto for the generic one); by default it follows the image.
	LabelLogFormat = "nex.log.format"
)

var (
	logScope     = &commonpb.InstrumentationScope{Name: "nex-agent/docker-logs"}
	metricsScope = &commonpb.InstrumentationScope{Name: "nex-agent/docker"}
	eventsScope  = &commonpb.InstrumentationScope{Name: "nex-agent/docker-events"}
)

// Collector watches the Docker daemon.
type Collector struct {
	cfg       config.DockerCollector
	sink      Sink
	hostAttrs []*commonpb.KeyValue
	log       *slog.Logger
	ckpt      *checkpoints
	started   time.Time

	cli    *Client
	resync chan struct{}
	// hostMem is the host's total memory; Docker reports it as the limit of
	// containers that have none, which must not count as a real limit.
	hostMem uint64

	mu   sync.Mutex
	ctrs map[string]*container
}

type container struct {
	id        string
	name      string
	resource  *resourcepb.Resource
	startedAt time.Time
	tty       bool
	cpuLimit  float64 // cores; 0 = unlimited
	restarts  int
	cancel    context.CancelFunc
	format    string // logparse format for its logs

	// For scrape discovery.
	labels  map[string]string
	ips     map[string]string
	ports   []int
	hostNet bool

	prevCPU, prevSys uint64
}

// New returns a Docker collector. dataDir holds log checkpoints.
func New(cfg config.DockerCollector, sink Sink, hostAttrs []*commonpb.KeyValue, dataDir string, log *slog.Logger) *Collector {
	return &Collector{
		cfg: cfg, sink: sink, hostAttrs: hostAttrs, log: log,
		ckpt:    newCheckpoints(filepath.Join(dataDir, "docker-logs.json")),
		started: time.Now(),
		resync:  make(chan struct{}, 1),
		ctrs:    map[string]*container{},
	}
}

// Name implements the agent collector interface.
func (c *Collector) Name() string { return "docker" }

// Run watches Docker until ctx is cancelled, reconnecting if the daemon goes away.
func (c *Collector) Run(ctx context.Context) error {
	cli, err := NewClient(c.cfg.Endpoint)
	if err != nil {
		return err
	}
	c.cli = cli
	if vm, err := mem.VirtualMemoryWithContext(ctx); err == nil {
		c.hostMem = vm.Total
	}
	if err := c.ckpt.load(); err != nil {
		c.log.Warn("docker log checkpoints unreadable; starting fresh", "err", err)
	}
	defer func() { _ = c.ckpt.save() }()

	announced := false
	for ctx.Err() == nil {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := cli.Ping(pctx)
		cancel()
		if err != nil {
			if !announced {
				c.log.Info("docker not reachable; will keep retrying", "endpoint", endpointName(c.cfg.Endpoint), "err", err)
				announced = true
			}
			if !sleep(ctx, 15*time.Second) {
				break
			}
			continue
		}
		c.log.Info("docker connected", "endpoint", endpointName(c.cfg.Endpoint))
		announced = false
		err = c.runConnected(ctx)
		c.stopAll()
		if ctx.Err() == nil {
			c.log.Warn("docker connection lost", "err", err)
			sleep(ctx, 2*time.Second)
		}
	}
	c.stopAll()
	return nil
}

func endpointName(e string) string {
	if e == "" {
		return DefaultEndpoint()
	}
	return e
}

func (c *Collector) runConnected(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	evErr := make(chan error, 1)
	go func() { evErr <- c.cli.Events(ctx, func(e Event) { c.handleEvent(ctx, e) }) }()

	if err := c.sync(ctx); err != nil {
		return err
	}
	tick := time.NewTicker(c.cfg.Interval.Std())
	defer tick.Stop()
	save := time.NewTicker(10 * time.Second)
	defer save.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-evErr:
			return err
		case <-c.resync:
			if err := c.sync(ctx); err != nil {
				return err
			}
		case <-tick.C:
			if err := c.sync(ctx); err != nil {
				return err
			}
			c.collectStats(ctx)
		case <-save.C:
			if err := c.ckpt.save(); err != nil {
				c.log.Warn("save docker log checkpoints", "err", err)
			}
		}
	}
}

// sync reconciles followed containers with the running set.
func (c *Collector) sync(ctx context.Context) error {
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	list, err := c.cli.ListRunning(lctx)
	if err != nil {
		return err
	}
	running := map[string]ContainerSummary{}
	for _, s := range list {
		if s.Labels[LabelCollect] == "false" {
			continue
		}
		running[s.ID] = s
	}

	c.mu.Lock()
	var gone []*container
	for id, ct := range c.ctrs {
		if _, ok := running[id]; !ok {
			gone = append(gone, ct)
			delete(c.ctrs, id)
		}
	}
	var fresh []string
	for id := range running {
		if _, ok := c.ctrs[id]; !ok {
			fresh = append(fresh, id)
		}
	}
	c.mu.Unlock()

	for _, ct := range gone {
		ct.cancel()
	}
	for _, id := range fresh {
		info, err := c.cli.Inspect(lctx, id)
		if err != nil {
			var ae *apiError
			if errors.As(err, &ae) && ae.Status == 404 {
				continue // exited between list and inspect
			}
			return err
		}
		ct := c.newContainer(info)
		fctx, fcancel := context.WithCancel(ctx)
		ct.cancel = fcancel
		c.mu.Lock()
		c.ctrs[id] = ct
		c.mu.Unlock()
		go c.follow(fctx, ct)
	}
	c.ckpt.retain(func(id string) bool { _, ok := running[id]; return ok })
	return nil
}

func (c *Collector) newContainer(info ContainerInfo) *container {
	name := strings.TrimPrefix(info.Name, "/")
	limit := 0.0
	switch {
	case info.HostConfig.NanoCPUs > 0:
		limit = float64(info.HostConfig.NanoCPUs) / 1e9
	case info.HostConfig.CPUQuota > 0 && info.HostConfig.CPUPeriod > 0:
		limit = float64(info.HostConfig.CPUQuota) / float64(info.HostConfig.CPUPeriod)
	}
	ips := map[string]string{}
	for nw, n := range info.NetworkSettings.Networks {
		if n.IPAddress != "" {
			ips[nw] = n.IPAddress
		}
	}
	var ports []int
	for p := range info.Config.ExposedPorts {
		num, proto, _ := strings.Cut(p, "/")
		if n, err := strconv.Atoi(num); err == nil && (proto == "" || proto == "tcp") {
			ports = append(ports, n)
		}
	}
	sort.Ints(ports)
	return &container{
		id: info.ID, name: name,
		resource:  buildResource(info.ID, name, info.Config.Image, info.Config.Labels, c.hostAttrs),
		startedAt: info.State.StartedAt,
		tty:       info.Config.Tty,
		cpuLimit:  limit,
		restarts:  info.RestartCount,
		format:    logFormat(info.Config.Labels[LabelLogFormat], info.Config.Image),
		labels:    info.Config.Labels,
		ips:       ips,
		ports:     ports,
		hostNet:   info.HostConfig.NetworkMode == "host",
	}
}

// logFormat returns the parser for a container: the nex.log.format label if
// valid, else the integration matching its image, else the generic parser.
func logFormat(label, image string) string {
	if label != "" && slices.Contains(config.LogFormats, label) {
		return label
	}
	return integrations.ImageFormat(image)
}

// Discovered is a followed container, for Prometheus scrape discovery.
type Discovered struct {
	ID       string
	Name     string
	Labels   map[string]string
	IPs      map[string]string
	Ports    []int
	HostNet  bool
	Resource *resourcepb.Resource
}

// Containers lists the containers currently followed.
func (c *Collector) Containers() []Discovered {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Discovered, 0, len(c.ctrs))
	for _, ct := range c.ctrs {
		out = append(out, Discovered{
			ID: ct.id, Name: ct.name, Labels: ct.labels, IPs: ct.ips, Ports: ct.ports,
			HostNet: ct.hostNet, Resource: ct.resource,
		})
	}
	return out
}

// buildResource derives OTel resource attributes for a container. The service
// name comes from the nex.service label, then the compose service, then the
// container name.
func buildResource(id, name, image string, labels map[string]string, host []*commonpb.KeyValue) *resourcepb.Resource {
	service := first(labels[LabelService], labels["com.docker.compose.service"], name)
	ns := first(labels[LabelNamespace], labels["com.docker.compose.project"])
	imgName, tag := splitImage(image)
	attrs := []*commonpb.KeyValue{
		otlpx.Str("service.name", service),
		otlpx.Str("container.id", id),
		otlpx.Str("container.name", name),
		otlpx.Str("container.image.name", imgName),
		otlpx.Str("container.runtime", "docker"),
	}
	if tag != "" {
		attrs = append(attrs, otlpx.Str("container.image.tag", tag))
	}
	if ns != "" {
		attrs = append(attrs, otlpx.Str("service.namespace", ns))
	}
	if v := labels["com.docker.compose.service"]; v != "" {
		attrs = append(attrs, otlpx.Str("docker.compose.service", v))
	}
	r := &resourcepb.Resource{Attributes: attrs}
	otlpx.SetMissing(r, host)
	return r
}

func splitImage(image string) (name, tag string) {
	if i := strings.Index(image, "@"); i >= 0 {
		image = image[:i]
	}
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		return image[:i], image[i+1:]
	}
	return image, ""
}

func first(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func (c *Collector) stopAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, ct := range c.ctrs {
		ct.cancel()
		delete(c.ctrs, id)
	}
}

func (c *Collector) container(id string) *container {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ctrs[id]
}

// ------------------------------------------------------------------ stats ---

func (c *Collector) collectStats(ctx context.Context) {
	c.mu.Lock()
	ctrs := make([]*container, 0, len(c.ctrs))
	for _, ct := range c.ctrs {
		ctrs = append(ctrs, ct)
	}
	c.mu.Unlock()
	if len(ctrs) == 0 {
		return
	}

	results := make([]*metricspb.ResourceMetrics, len(ctrs))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, ct := range ctrs {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			st, err := c.cli.Stats(sctx, ct.id)
			if err != nil {
				c.log.Debug("container stats", "container", ct.name, "err", err)
				return
			}
			results[i] = &metricspb.ResourceMetrics{
				Resource:     ct.resource,
				ScopeMetrics: []*metricspb.ScopeMetrics{{Scope: metricsScope, Metrics: containerMetrics(ct, st, time.Now(), c.hostMem)}},
			}
		})
	}
	wg.Wait()
	out := results[:0]
	for _, r := range results {
		if r != nil {
			out = append(out, r)
		}
	}
	if len(out) > 0 {
		if err := c.sink.AddMetrics(ctx, out); err != nil && ctx.Err() == nil {
			c.log.Warn("container metrics dropped", "err", err)
		}
	}
}

// containerMetrics converts one stats sample; CPU utilization needs the
// previous sample stored on ct.
func containerMetrics(ct *container, s Stats, now time.Time, hostMem uint64) []*metricspb.Metric {
	ts := uint64(now.UnixNano())
	start := uint64(0)
	if !ct.startedAt.IsZero() {
		start = uint64(ct.startedAt.UnixNano())
	}
	var out []*metricspb.Metric

	total, sys := s.CPUStats.CPUUsage.TotalUsage, s.CPUStats.SystemUsage
	out = append(out, otlpx.Counter("container.cpu.time", "s", ts, start, otlpx.F(float64(total)/1e9)))
	if ct.prevSys > 0 && sys > ct.prevSys && total >= ct.prevCPU {
		online := float64(s.CPUStats.OnlineCPUs)
		if online == 0 {
			online = 1
		}
		cores := float64(total-ct.prevCPU) / float64(sys-ct.prevSys) * online
		limit := online
		if ct.cpuLimit > 0 && ct.cpuLimit < online {
			limit = ct.cpuLimit
		}
		out = append(out,
			otlpx.Gauge("container.cpu.usage", "{cpu}", ts, otlpx.F(cores)),
			otlpx.Gauge("container.cpu.utilization", "1", ts, otlpx.F(min(cores/limit, 1))),
		)
	}
	ct.prevCPU, ct.prevSys = total, sys

	m := s.MemoryStats
	inactive := m.Stats["inactive_file"] // cgroup v2
	if inactive == 0 {
		inactive = m.Stats["total_inactive_file"] // cgroup v1
	}
	used := m.Usage
	if inactive < used {
		used -= inactive
	}
	out = append(out, otlpx.UpDown("container.memory.usage", "By", ts, otlpx.I(clamp(used))))
	// Docker reports the host's (or VM's) memory as the limit when none is set.
	hasLimit := m.Limit > 0 && m.Limit < 1<<62 && (hostMem == 0 || m.Limit < hostMem*95/100)
	if hasLimit {
		out = append(out,
			otlpx.UpDown("container.memory.limit", "By", ts, otlpx.I(clamp(m.Limit))),
			otlpx.Gauge("container.memory.utilization", "1", ts, otlpx.F(float64(used)/float64(m.Limit))),
		)
	}

	if len(s.Networks) > 0 {
		var bytes, errs []otlpx.Point
		for name, n := range s.Networks {
			ifc := otlpx.Str("network.interface.name", name)
			tx, rx := otlpx.Str("network.io.direction", "transmit"), otlpx.Str("network.io.direction", "receive")
			bytes = append(bytes, otlpx.I(clamp(n.TxBytes), ifc, tx), otlpx.I(clamp(n.RxBytes), ifc, rx))
			errs = append(errs, otlpx.I(clamp(n.TxErrors+n.TxDropped), ifc, tx), otlpx.I(clamp(n.RxErrors+n.RxDropped), ifc, rx))
		}
		out = append(out,
			otlpx.Counter("container.network.io", "By", ts, start, bytes...),
			otlpx.Counter("container.network.errors", "{error}", ts, start, errs...))
	}

	var rd, wr uint64
	for _, e := range s.BlkioStats.IOServiceBytesRecursive {
		switch strings.ToLower(e.Op) {
		case "read":
			rd += e.Value
		case "write":
			wr += e.Value
		}
	}
	out = append(out, otlpx.Counter("container.disk.io", "By", ts, start,
		otlpx.I(clamp(rd), otlpx.Str("disk.io.direction", "read")),
		otlpx.I(clamp(wr), otlpx.Str("disk.io.direction", "write"))))

	if !ct.startedAt.IsZero() {
		out = append(out, otlpx.Gauge("container.uptime", "s", ts, otlpx.F(now.Sub(ct.startedAt).Seconds())))
	}
	out = append(out, otlpx.UpDown("container.restarts", "{restart}", ts, otlpx.I(int64(ct.restarts))))
	return out
}

// ----------------------------------------------------------------- events ---

// handleEvent records lifecycle events as log records (event.name =
// container.<action>) and triggers a resync on start/stop.
func (c *Collector) handleEvent(ctx context.Context, e Event) {
	action, detail, _ := strings.Cut(e.Action, ":")
	detail = strings.TrimSpace(detail)
	switch action {
	case "start", "die", "oom", "restart", "kill", "health_status", "stop", "pause", "unpause":
	default:
		return
	}
	attrs := e.Actor.Attributes
	if attrs[LabelCollect] == "false" {
		return
	}

	var res *resourcepb.Resource
	if ct := c.container(e.Actor.ID); ct != nil {
		res = ct.resource
	} else {
		res = buildResource(e.Actor.ID, attrs["name"], attrs["image"], attrs, c.hostAttrs)
	}

	sevText, body := "INFO", "container "+action
	rec := []*commonpb.KeyValue{otlpx.Str("event.name", "container."+action), otlpx.Bool("nex.event", true)}
	switch action {
	case "die":
		code := attrs["exitCode"]
		body = "container exited with code " + code
		if code != "0" {
			sevText = "WARN"
		}
		rec = append(rec, otlpx.Str("container.exit_code", code))
	case "oom":
		sevText, body = "ERROR", "container killed: out of memory"
	case "kill":
		rec = append(rec, otlpx.Str("container.signal", attrs["signal"]))
	case "health_status":
		body = "container health: " + detail
		rec = append(rec, otlpx.Str("container.health", detail))
		if detail == "unhealthy" {
			sevText = "WARN"
		}
	}
	sevNum := logspb.SeverityNumber_SEVERITY_NUMBER_INFO
	switch sevText {
	case "WARN":
		sevNum = logspb.SeverityNumber_SEVERITY_NUMBER_WARN
	case "ERROR":
		sevNum = logspb.SeverityNumber_SEVERITY_NUMBER_ERROR
	}
	ts := time.Unix(0, e.TimeNano)
	if e.TimeNano == 0 {
		ts = time.Now()
	}
	lr := &logspb.LogRecord{
		TimeUnixNano:         uint64(ts.UnixNano()),
		ObservedTimeUnixNano: uint64(time.Now().UnixNano()),
		SeverityNumber:       sevNum, SeverityText: sevText,
		Body:       otlpx.StrValue(body),
		Attributes: rec,
	}
	_ = c.sink.AddLogs(ctx, []*logspb.ResourceLogs{{
		Resource:  res,
		ScopeLogs: []*logspb.ScopeLogs{{Scope: eventsScope, LogRecords: []*logspb.LogRecord{lr}}},
	}})

	if action == "die" {
		// Forget the container so the next sync re-inspects it (fresh restart
		// count, start time) and starts a new log follower if it comes back.
		c.mu.Lock()
		if ct, ok := c.ctrs[e.Actor.ID]; ok {
			ct.cancel()
			delete(c.ctrs, e.Actor.ID)
		}
		c.mu.Unlock()
	}
	switch action {
	case "start", "die", "stop", "restart":
		select {
		case c.resync <- struct{}{}:
		default:
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func clamp(v uint64) int64 {
	if v > 1<<63-1 {
		return 1<<63 - 1
	}
	return int64(v)
}
