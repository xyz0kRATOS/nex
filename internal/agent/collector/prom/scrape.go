package prom

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// Sink receives metrics (the pipeline implements it).
type Sink interface {
	AddMetrics(ctx context.Context, rm []*metricspb.ResourceMetrics) error
}

const (
	acceptHeader = "text/plain;version=0.0.4;q=1,application/openmetrics-text;version=1.0.0;q=0.5,*/*;q=0.1"
	// maxConcurrent bounds simultaneous scrapes, and with it the memory held
	// by response bodies (max_response_bytes each).
	maxConcurrent   = 4
	discoverEvery   = 15 * time.Second
	maxTokenFileLen = 64 << 10
)

var scope = &commonpb.InstrumentationScope{Name: "nex-agent/prometheus"}

// Target is one endpoint to scrape.
type Target struct {
	Key      string // unique identity; a changed key restarts the scrape loop
	URL      string
	Format   string // "" (prometheus) or FormatStubStatus
	Interval time.Duration
	Timeout  time.Duration
	Resource *resourcepb.Resource

	token     string
	tokenFile string
	client    *http.Client
}

// Container is a running Docker container, as seen by discovery.
type Container struct {
	ID       string
	Name     string
	Labels   map[string]string
	IPs      map[string]string // network name -> IP address
	Ports    []int             // exposed TCP ports
	HostNet  bool              // network_mode: host
	Resource *resourcepb.Resource
}

// Discoverer lists running containers.
type Discoverer func() []Container

// Docker labels that opt a container into scraping.
const (
	LabelScrape         = "nex.scrape"          // "true" to scrape
	LabelScrapePort     = "nex.scrape.port"     // default: the only exposed port
	LabelScrapePath     = "nex.scrape.path"     // default /metrics
	LabelScrapeScheme   = "nex.scrape.scheme"   // http (default) or https
	LabelScrapeInterval = "nex.scrape.interval" // default: agent.collectors.prometheus.interval
	LabelScrapeNetwork  = "nex.scrape.network"  // which network's IP to use when there are several
	LabelScrapeFormat   = "nex.scrape.format"   // prometheus (default) or nginx_stub_status
)

// Collector scrapes static and discovered targets.
type Collector struct {
	cfg       config.PrometheusCollector
	static    []*Target
	discover  Discoverer
	sink      Sink
	hostAttrs []*commonpb.KeyValue
	log       *slog.Logger
	userAgent string
	client    *http.Client // shared by targets without custom TLS
	sem       chan struct{}

	mu      sync.Mutex
	running map[string]context.CancelFunc
	wg      sync.WaitGroup
}

// New builds a collector for the configured targets plus extra ones (from
// integration presets). discover may be nil.
func New(cfg config.PrometheusCollector, extra []config.ScrapeTarget, sink Sink, hostAttrs []*commonpb.KeyValue,
	discover Discoverer, userAgent string, log *slog.Logger,
) (*Collector, error) {
	c := &Collector{
		cfg: cfg, discover: discover, sink: sink, hostAttrs: hostAttrs, log: log, userAgent: userAgent,
		client:  &http.Client{Transport: newTransport(nil)},
		sem:     make(chan struct{}, maxConcurrent),
		running: map[string]context.CancelFunc{},
	}
	seen := map[string]bool{}
	for _, st := range append(slices.Clone(cfg.Targets), extra...) {
		t, err := c.staticTarget(st)
		if err != nil {
			return nil, fmt.Errorf("scrape target %s: %w", st.URL, err)
		}
		if seen[t.Key] {
			continue
		}
		seen[t.Key] = true
		c.static = append(c.static, t)
	}
	return c, nil
}

// Name implements the agent collector interface.
func (c *Collector) Name() string { return "prometheus" }

// Targets returns the number of static targets.
func (c *Collector) Targets() int { return len(c.static) }

func newTransport(tc *tls.Config) *http.Transport {
	return &http.Transport{
		// Scrapes go straight to the target: a proxy from the environment is
		// almost never meant for in-host or in-cluster endpoints.
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:     tc,
		TLSHandshakeTimeout: 5 * time.Second,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     90 * time.Second,
	}
}

func (c *Collector) staticTarget(st config.ScrapeTarget) (*Target, error) {
	u, err := url.Parse(st.URL)
	if err != nil {
		return nil, err
	}
	t := &Target{
		URL:       st.URL,
		Format:    st.Format,
		Interval:  orDefault(st.Interval.Std(), c.cfg.Interval.Std()),
		Timeout:   orDefault(st.Timeout.Std(), c.cfg.Timeout.Std()),
		token:     st.BearerToken,
		tokenFile: st.BearerTokenFile,
		client:    c.client,
	}
	if t.Format == "prometheus" {
		t.Format = ""
	}
	t.Timeout = min(t.Timeout, t.Interval)
	if st.TLS != (config.ScrapeTLS{}) {
		tc, err := tlsConfig(st.TLS)
		if err != nil {
			return nil, err
		}
		t.client = &http.Client{Transport: newTransport(tc)}
	}
	service := st.Service
	if service == "" {
		service = u.Host
	}
	attrs := []*commonpb.KeyValue{
		otlpx.Str("service.name", service),
		otlpx.Str("service.instance.id", u.Host),
	}
	for _, k := range slices.Sorted(maps.Keys(st.Labels)) {
		attrs = append(attrs, otlpx.Str(k, st.Labels[k]))
	}
	t.Resource = &resourcepb.Resource{Attributes: attrs}
	otlpx.SetMissing(t.Resource, c.hostAttrs)
	t.Key = "static:" + st.URL + "|" + service + "|" + t.Format
	return t, nil
}

func orDefault(v, d time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return d
}

func tlsConfig(c config.ScrapeTLS) (*tls.Config, error) {
	tc := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         c.ServerName,
		InsecureSkipVerify: c.InsecureSkipVerify, //nolint:gosec // explicit opt-in per target, documented
	}
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("ca_file: no certificates found")
		}
		tc.RootCAs = pool
	}
	if c.CertFile != "" {
		cert, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("client certificate: %w", err)
		}
		tc.Certificates = []tls.Certificate{cert}
	}
	return tc, nil
}

// ContainerTarget derives a scrape target from a container's nex.scrape.*
// labels. It reports false if the container did not opt in or no address
// can be determined.
func ContainerTarget(ct Container, defInterval, defTimeout time.Duration) (*Target, bool) {
	if !strings.EqualFold(ct.Labels[LabelScrape], "true") {
		return nil, false
	}
	port := ct.Labels[LabelScrapePort]
	if port == "" {
		if len(ct.Ports) != 1 {
			return nil, false
		}
		port = strconv.Itoa(ct.Ports[0])
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return nil, false
	}
	host := ""
	if ct.HostNet {
		host = "127.0.0.1"
	} else if nw := ct.Labels[LabelScrapeNetwork]; nw != "" {
		host = ct.IPs[nw]
	} else {
		for _, nw := range slices.Sorted(maps.Keys(ct.IPs)) {
			if ip := ct.IPs[nw]; ip != "" {
				host = ip
				break
			}
		}
	}
	if host == "" {
		return nil, false
	}
	scheme := strings.ToLower(ct.Labels[LabelScrapeScheme])
	if scheme != "https" {
		scheme = "http"
	}
	path := ct.Labels[LabelScrapePath]
	if path == "" {
		path = "/metrics"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	interval := defInterval
	if d, err := config.ParseDuration(ct.Labels[LabelScrapeInterval]); err == nil && d.Std() >= time.Second {
		interval = d.Std()
	}
	format := ct.Labels[LabelScrapeFormat]
	if format != FormatStubStatus {
		format = ""
	}
	u := (&url.URL{Scheme: scheme, Host: net.JoinHostPort(host, port), Path: path}).String()
	return &Target{
		Key:      "docker:" + ct.ID + "|" + u + "|" + format + "|" + interval.String(),
		URL:      u,
		Format:   format,
		Interval: interval,
		Timeout:  min(defTimeout, interval),
		Resource: ct.Resource,
	}, true
}

// Run scrapes until ctx is cancelled.
func (c *Collector) Run(ctx context.Context) error {
	defer func() {
		c.mu.Lock()
		for _, cancel := range c.running {
			cancel()
		}
		c.mu.Unlock()
		c.wg.Wait()
	}()
	c.reconcile(ctx)
	tick := time.NewTicker(discoverEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			c.reconcile(ctx)
		}
	}
}

// reconcile starts loops for new targets and stops loops for vanished ones.
func (c *Collector) reconcile(ctx context.Context) {
	want := map[string]*Target{}
	for _, t := range c.static {
		want[t.Key] = t
	}
	if c.discover != nil && c.cfg.DockerDiscovery {
		for _, ct := range c.discover() {
			if t, ok := ContainerTarget(ct, c.cfg.Interval.Std(), c.cfg.Timeout.Std()); ok {
				t.client = c.client
				want[t.Key] = t
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, cancel := range c.running {
		if _, ok := want[key]; !ok {
			cancel()
			delete(c.running, key)
			c.log.Info("stopped scraping", "target", key)
		}
	}
	for key, t := range want {
		if _, ok := c.running[key]; ok {
			continue
		}
		tctx, cancel := context.WithCancel(ctx)
		c.running[key] = cancel
		c.log.Info("scraping", "url", t.URL, "interval", t.Interval, "service", otlpx.Get(t.Resource.GetAttributes(), "service.name"))
		c.wg.Go(func() { c.loop(tctx, t) })
	}
}

// loop scrapes t every interval, offset by a stable per-target delay so
// targets do not all fire at once.
func (c *Collector) loop(ctx context.Context, t *Target) {
	h := fnv.New64a()
	_, _ = h.Write([]byte(t.Key))
	offset := time.Duration(h.Sum64() % uint64(t.Interval)) //nolint:gosec // interval is positive
	if !sleep(ctx, offset) {
		return
	}
	st := &starts{}
	up := true // assume up so the first failure is logged
	tick := time.NewTicker(t.Interval)
	defer tick.Stop()
	for {
		ok := c.scrapeOnce(ctx, t, st, up)
		up = ok
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// scrapeOnce scrapes t, ships its metrics plus up/scrape_* health metrics,
// and reports whether the scrape succeeded.
func (c *Collector) scrapeOnce(ctx context.Context, t *Target, st *starts, wasUp bool) bool {
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return wasUp
	}
	began := time.Now()
	metrics, samples, err := c.scrape(ctx, t, st)
	<-c.sem
	if ctx.Err() != nil {
		return wasUp
	}
	dur := time.Since(began)
	now := uint64(time.Now().UnixNano())
	upVal := 1.0
	if err != nil {
		upVal = 0
		metrics = nil
		if wasUp {
			c.log.Warn("scrape failed", "url", t.URL, "err", err)
		} else {
			c.log.Debug("scrape failed", "url", t.URL, "err", err)
		}
	} else if !wasUp {
		c.log.Info("scrape recovered", "url", t.URL)
	}
	metrics = append(metrics,
		otlpx.Gauge("up", "1", now, otlpx.F(upVal)),
		otlpx.Gauge("scrape_duration_seconds", "s", now, otlpx.F(dur.Seconds())),
		otlpx.Gauge("scrape_samples_scraped", "{sample}", now, otlpx.F(float64(samples))),
	)
	rm := []*metricspb.ResourceMetrics{{
		Resource:     t.Resource,
		ScopeMetrics: []*metricspb.ScopeMetrics{{Scope: scope, Metrics: metrics}},
	}}
	if aerr := c.sink.AddMetrics(ctx, rm); aerr != nil && ctx.Err() == nil {
		c.log.Warn("scraped metrics dropped", "url", t.URL, "err", aerr)
	}
	return err == nil
}

// scrape fetches and converts one target.
func (c *Collector) scrape(ctx context.Context, t *Target, st *starts) ([]*metricspb.Metric, int, error) {
	ctx, cancel := context.WithTimeout(ctx, t.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.URL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", acceptHeader)
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("X-Prometheus-Scrape-Timeout-Seconds", strconv.FormatFloat(t.Timeout.Seconds(), 'f', -1, 64))
	if tok, err := t.bearer(); err != nil {
		return nil, 0, err
	} else if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := t.client
	if client == nil {
		client = c.client
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, 0, fmt.Errorf("server returned HTTP %d", resp.StatusCode)
	}
	limit := int64(c.cfg.MaxResponseBytes)
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, 0, err
	}
	if int64(len(body)) > limit {
		return nil, 0, fmt.Errorf("response larger than max_response_bytes (%s)", c.cfg.MaxResponseBytes)
	}
	now := uint64(time.Now().UnixNano())
	if t.Format == FormatStubStatus {
		next := map[string]seriesStart{}
		ms, n, err := parseStubStatus(string(body), now, func(v float64) uint64 {
			s := st.observe(next, "nginx.requests", v, now)
			st.m = next
			return s
		})
		return ms, n, err
	}
	om := strings.HasPrefix(resp.Header.Get("Content-Type"), "application/openmetrics-text")
	fams, err := Parse(body, om)
	if err != nil {
		return nil, 0, err
	}
	samples := 0
	for _, f := range fams {
		samples += len(f.Samples)
	}
	if samples > c.cfg.SampleLimit {
		return nil, samples, fmt.Errorf("%d samples exceed sample_limit %d", samples, c.cfg.SampleLimit)
	}
	return st.Convert(fams, now), samples, nil
}

// bearer returns the token, re-reading the file on each scrape so rotated
// tokens are picked up. The token is never logged.
func (t *Target) bearer() (string, error) {
	if t.tokenFile == "" {
		return t.token, nil
	}
	f, err := os.Open(t.tokenFile)
	if err != nil {
		return "", fmt.Errorf("bearer_token_file: %w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxTokenFileLen))
	if err != nil {
		return "", fmt.Errorf("bearer_token_file: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
