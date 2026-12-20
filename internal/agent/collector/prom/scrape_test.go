package prom

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

func metricsByName(ms []*metricspb.Metric) map[string]*metricspb.Metric {
	m := map[string]*metricspb.Metric{}
	for _, x := range ms {
		m[x.Name] = x
	}
	return m
}

func TestConvert(t *testing.T) {
	fams, err := Parse([]byte(promText), false)
	if err != nil {
		t.Fatal(err)
	}
	st := &starts{}
	now := uint64(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	ms := metricsByName(st.Convert(fams, now))

	c := ms["http_requests_total"].GetSum()
	if c == nil || !c.IsMonotonic || c.AggregationTemporality != metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE || len(c.DataPoints) != 2 {
		t.Fatalf("counter = %v", ms["http_requests_total"])
	}
	if p := c.DataPoints[0]; p.TimeUnixNano != 1395066363000*1e6 || p.GetAsDouble() != 1027 || otlpx.Get(p.Attributes, "method") != "GET" {
		t.Errorf("counter point = %v", p)
	}
	if c.DataPoints[1].StartTimeUnixNano != now {
		t.Errorf("start = %d", c.DataPoints[1].StartTimeUnixNano)
	}

	h := ms["rpc_duration_seconds"].GetHistogram()
	if h == nil || len(h.DataPoints) != 1 {
		t.Fatalf("histogram = %v", ms["rpc_duration_seconds"])
	}
	hp := h.DataPoints[0]
	if hp.Count != 144320 || hp.GetSum() != 53423 {
		t.Errorf("count/sum = %d %v", hp.Count, hp.GetSum())
	}
	if len(hp.ExplicitBounds) != 2 || hp.ExplicitBounds[0] != 0.05 || hp.ExplicitBounds[1] != 0.1 {
		t.Errorf("bounds = %v", hp.ExplicitBounds)
	}
	if want := []uint64{24054, 33444 - 24054, 144320 - 33444}; !equalU(hp.BucketCounts, want) {
		t.Errorf("buckets = %v, want %v", hp.BucketCounts, want)
	}

	q := ms["go_gc_duration_seconds"].GetGauge()
	if q == nil || len(q.DataPoints) != 1 || otlpx.Get(q.DataPoints[0].Attributes, "quantile") != "0.5" {
		t.Errorf("summary quantiles (NaN dropped) = %v", ms["go_gc_duration_seconds"])
	}
	if s := ms["go_gc_duration_seconds_count"].GetSum(); s == nil || !s.IsMonotonic || s.DataPoints[0].GetAsDouble() != 9 {
		t.Errorf("summary count = %v", ms["go_gc_duration_seconds_count"])
	}
	if ms["go_gc_duration_seconds_sum"].GetSum() == nil {
		t.Error("summary sum missing")
	}
	if g := ms["temperature"].GetGauge(); g == nil || g.DataPoints[0].GetAsDouble() != -1.25 {
		t.Errorf("gauge = %v", ms["temperature"])
	}
	if ms["untyped_metric"].GetGauge() == nil {
		t.Error("untyped should be a gauge")
	}

	// Second scrape: same start while increasing; a lower value is a reset.
	later := now + uint64(time.Minute)
	fams2, _ := Parse([]byte(strings.Replace(promText, `code="500"} 3`, `code="500"} 1`, 1)), false)
	ms2 := metricsByName(st.Convert(fams2, later))
	pts := ms2["http_requests_total"].GetSum().DataPoints
	if pts[0].StartTimeUnixNano != 1395066363000*1e6 { // its own timestamp on first sight
		t.Errorf("unchanged series start moved: %d", pts[0].StartTimeUnixNano)
	}
	if pts[1].StartTimeUnixNano != later {
		t.Errorf("reset not detected: start %d", pts[1].StartTimeUnixNano)
	}
}

func TestConvertOpenMetricsAndEdgeCases(t *testing.T) {
	fams, err := Parse([]byte(omText+``), true)
	if err != nil {
		t.Fatal(err)
	}
	ms := metricsByName((&starts{}).Convert(fams, 1))
	if ms["requests_total"].GetSum() == nil || len(ms["requests_total"].GetSum().DataPoints) != 1 {
		t.Errorf("OM counter (created dropped) = %v", ms["requests_total"])
	}
	if ms["build_info"].GetGauge() == nil || ms["state"].GetGauge() == nil {
		t.Errorf("info/stateset = %v", ms)
	}

	// Histogram without +Inf or _count, out-of-order and non-monotonic buckets,
	// plus a labelled series and NaN sum.
	in := `# TYPE h histogram
h_bucket{x="a",le="1"} 5
h_bucket{x="a",le="0.5"} 2
h_bucket{x="a",le="2"} 4
h_sum{x="a"} NaN
h_bucket{x="b",le="+Inf"} 3
h_count{x="b"} 3
h_created{x="b"} 1
`
	fams, err = Parse([]byte(in), false)
	if err != nil {
		t.Fatal(err)
	}
	h := metricsByName((&starts{}).Convert(fams, 1))["h"].GetHistogram()
	if len(h.DataPoints) != 2 {
		t.Fatalf("points = %v", h.DataPoints)
	}
	a := h.DataPoints[0]
	if a.Count != 5 || a.Sum != nil || !equalU(a.BucketCounts, []uint64{2, 3, 0, 0}) {
		t.Errorf("a = count %d sum %v buckets %v bounds %v", a.Count, a.Sum, a.BucketCounts, a.ExplicitBounds)
	}
	b := h.DataPoints[1]
	if b.Count != 3 || len(b.ExplicitBounds) != 0 || !equalU(b.BucketCounts, []uint64{3}) {
		t.Errorf("b = %v", b)
	}
}

func equalU(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type sink struct {
	mu sync.Mutex
	rm []*metricspb.ResourceMetrics
}

func (s *sink) AddMetrics(_ context.Context, rm []*metricspb.ResourceMetrics) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rm = append(s.rm, rm...)
	return nil
}

func (s *sink) all() []*metricspb.ResourceMetrics {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*metricspb.ResourceMetrics(nil), s.rm...)
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func testCfg() config.PrometheusCollector {
	c := config.Default().Agent.Collectors.Prometheus
	c.Interval = config.Duration(time.Hour)
	return c
}

func TestScrapeOnce(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var gotAuth, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotAccept = r.Header.Get("Authorization"), r.Header.Get("Accept")
		switch r.URL.Path {
		case "/metrics":
			_, _ = io.WriteString(w, promText)
		case "/om":
			w.Header().Set("Content-Type", "application/openmetrics-text; version=1.0.0")
			_, _ = io.WriteString(w, omText)
		case "/big":
			_, _ = io.WriteString(w, strings.Repeat("a 1\n", 2000))
		case "/bad":
			_, _ = io.WriteString(w, "garbage{")
		case "/stub":
			_, _ = io.WriteString(w, "Active connections: 3 \nserver accepts handled requests\n 10 10 25 \nReading: 0 Writing: 1 Waiting: 2 \n")
		default:
			http.Error(w, "nope", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	s := &sink{}
	cfg := testCfg()
	cfg.MaxResponseBytes = 4096
	cfg.SampleLimit = 100
	cfg.Targets = []config.ScrapeTarget{{URL: srv.URL + "/metrics", Service: "api", BearerTokenFile: tokenFile, Labels: map[string]string{"env": "test"}}}
	c, err := New(cfg, []config.ScrapeTarget{
		{URL: srv.URL + "/metrics", Service: "api", BearerTokenFile: tokenFile, Labels: map[string]string{"env": "test"}}, // duplicate
		{URL: srv.URL + "/stub", Format: FormatStubStatus, Service: "nginx"},
	}, s, []*commonpb.KeyValue{otlpx.Str("host.name", "h1")}, nil, "nex-agent/test", quiet())
	if err != nil {
		t.Fatal(err)
	}
	if c.Targets() != 2 {
		t.Fatalf("targets = %d (duplicate not removed?)", c.Targets())
	}
	tg := c.static[0]
	if !c.scrapeOnce(context.Background(), tg, &starts{}, true) {
		t.Fatal("scrape failed")
	}
	if gotAuth != "Bearer s3cret" || !strings.Contains(gotAccept, "text/plain") {
		t.Errorf("headers: auth=%q accept=%q", gotAuth, gotAccept)
	}
	rm := s.all()[0]
	attrs := rm.Resource.Attributes
	if otlpx.Get(attrs, "service.name") != "api" || otlpx.Get(attrs, "env") != "test" || otlpx.Get(attrs, "host.name") != "h1" ||
		otlpx.Get(attrs, "service.instance.id") != strings.TrimPrefix(srv.URL, "http://") {
		t.Errorf("resource = %v", attrs)
	}
	ms := metricsByName(rm.ScopeMetrics[0].Metrics)
	if ms["up"].GetGauge().DataPoints[0].GetAsDouble() != 1 || ms["http_requests_total"] == nil || ms["scrape_duration_seconds"] == nil {
		t.Errorf("metrics = %v", ms)
	}
	if n := ms["scrape_samples_scraped"].GetGauge().DataPoints[0].GetAsDouble(); n != 14 {
		t.Errorf("samples = %v", n)
	}

	// Failures report up=0 and no other metrics.
	for _, path := range []string{"/missing", "/big", "/bad"} {
		bad := *tg
		bad.URL = srv.URL + path
		bad.tokenFile = ""
		if c.scrapeOnce(context.Background(), &bad, &starts{}, true) {
			t.Errorf("%s: expected failure", path)
		}
		last := s.all()[len(s.all())-1]
		lm := metricsByName(last.ScopeMetrics[0].Metrics)
		if len(lm) != 3 || lm["up"].GetGauge().DataPoints[0].GetAsDouble() != 0 {
			t.Errorf("%s: metrics on failure = %v", path, lm)
		}
	}
	// Sample limit.
	c.cfg.SampleLimit = 5
	if c.scrapeOnce(context.Background(), tg, &starts{}, false) {
		t.Error("sample limit not enforced")
	}
	c.cfg.SampleLimit = 100

	// OpenMetrics content type selects second timestamps.
	om := *tg
	om.URL = srv.URL + "/om"
	if !c.scrapeOnce(context.Background(), &om, &starts{}, true) {
		t.Fatal("om scrape failed")
	}
	last := s.all()[len(s.all())-1]
	req := metricsByName(last.ScopeMetrics[0].Metrics)["requests_total"]
	if req.GetSum().DataPoints[0].TimeUnixNano != 1700000000500*1e6 {
		t.Errorf("om ts = %d", req.GetSum().DataPoints[0].TimeUnixNano)
	}

	// nginx stub_status.
	if !c.scrapeOnce(context.Background(), c.static[1], &starts{}, true) {
		t.Fatal("stub scrape failed")
	}
	last = s.all()[len(s.all())-1]
	sm := metricsByName(last.ScopeMetrics[0].Metrics)
	if sm["nginx.requests"].GetSum().DataPoints[0].GetAsInt() != 25 || len(sm["nginx.connections_current"].GetSum().DataPoints) != 4 {
		t.Errorf("stub metrics = %v", sm)
	}

	// Missing token file fails the scrape without leaking anything.
	nt := *tg
	nt.tokenFile = filepath.Join(t.TempDir(), "missing")
	if c.scrapeOnce(context.Background(), &nt, &starts{}, true) {
		t.Error("missing token file should fail")
	}
}

func TestStubStatusMalformed(t *testing.T) {
	for _, in := range []string{
		"hello",
		"Active connections: x\n",
		"Active connections: 1\nserver accepts handled requests\n 1 2\nReading: 0 Writing: 1 Waiting: 2\n",
		"Active connections: 1\nserver accepts handled requests\n 1 2 3\nReading: 0 Writing: x Waiting: 2\n",
		"Active connections: 1\nserver accepts handled requests\n 1 2 3\nReading: 0\n",
		"Active connections: 1\nserver accepts handled requests\n a b c\n",
	} {
		if _, _, err := parseStubStatus(in, 1, func(float64) uint64 { return 0 }); err == nil {
			t.Errorf("parseStubStatus(%q) should fail", in)
		}
	}
}

func TestContainerTarget(t *testing.T) {
	res := &resourcepb.Resource{}
	base := Container{ID: "abc", Labels: map[string]string{LabelScrape: "true"}, IPs: map[string]string{"b": "172.18.0.3", "a": "172.17.0.2"}, Ports: []int{8080}, Resource: res}
	tg, ok := ContainerTarget(base, 30*time.Second, 10*time.Second)
	if !ok || tg.URL != "http://172.17.0.2:8080/metrics" || tg.Interval != 30*time.Second || tg.Resource != res {
		t.Fatalf("default = %+v %v", tg, ok)
	}
	c := base
	c.Labels = map[string]string{
		LabelScrape: "TRUE", LabelScrapePort: "9100", LabelScrapePath: "custom", LabelScrapeScheme: "https",
		LabelScrapeNetwork: "b", LabelScrapeInterval: "5s", LabelScrapeFormat: FormatStubStatus,
	}
	tg, ok = ContainerTarget(c, 30*time.Second, 10*time.Second)
	if !ok || tg.URL != "https://172.18.0.3:9100/custom" || tg.Interval != 5*time.Second || tg.Timeout != 5*time.Second || tg.Format != FormatStubStatus {
		t.Fatalf("labels = %+v %v", tg, ok)
	}
	c = base
	c.HostNet, c.IPs = true, nil
	if tg, ok := ContainerTarget(c, time.Minute, time.Second); !ok || tg.URL != "http://127.0.0.1:8080/metrics" {
		t.Errorf("host network = %+v", tg)
	}
	for name, bad := range map[string]Container{
		"not opted in": {Labels: map[string]string{}, Ports: []int{1}, IPs: map[string]string{"a": "1.2.3.4"}},
		"no port":      {Labels: map[string]string{LabelScrape: "true"}, Ports: []int{1, 2}, IPs: map[string]string{"a": "1.2.3.4"}},
		"bad port":     {Labels: map[string]string{LabelScrape: "true", LabelScrapePort: "99999"}, IPs: map[string]string{"a": "1.2.3.4"}},
		"no ip":        {Labels: map[string]string{LabelScrape: "true", LabelScrapePort: "80"}},
		"bad network":  {Labels: map[string]string{LabelScrape: "true", LabelScrapePort: "80", LabelScrapeNetwork: "x"}, IPs: map[string]string{"a": "1.2.3.4"}},
	} {
		if _, ok := ContainerTarget(bad, time.Minute, time.Second); ok {
			t.Errorf("%s: should not produce a target", name)
		}
	}
}

func TestRunWithDiscovery(t *testing.T) {
	var hits sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Store(r.URL.Path, true)
		_, _ = io.WriteString(w, "x 1\n")
	}))
	defer srv.Close()
	_, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	p, _ := strconv.Atoi(port)
	s := &sink{}
	cfg := testCfg()
	cfg.Interval = config.Duration(time.Second)
	cfg.Targets = []config.ScrapeTarget{{URL: srv.URL + "/static"}}
	disc := func() []Container {
		return []Container{{
			ID: "c1", Labels: map[string]string{LabelScrape: "true", LabelScrapePath: "/discovered"},
			HostNet: true, Ports: []int{p}, Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{otlpx.Str("service.name", "ctr")}},
		}}
	}
	c, err := New(cfg, nil, s, nil, disc, "ua", quiet())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = c.Run(ctx); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_, a := hits.Load("/static")
		_, b := hits.Load("/discovered")
		if a && b {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if _, ok := hits.Load("/discovered"); !ok {
		t.Error("discovered target not scraped")
	}
	if _, ok := hits.Load("/static"); !ok {
		t.Error("static target not scraped")
	}
}

func TestNewRejectsBadTLS(t *testing.T) {
	cfg := testCfg()
	cfg.Targets = []config.ScrapeTarget{{URL: "https://x:1/metrics", TLS: config.ScrapeTLS{CAFile: filepath.Join(t.TempDir(), "nope.pem")}}}
	if _, err := New(cfg, nil, &sink{}, nil, nil, "ua", quiet()); err == nil {
		t.Error("missing CA file should fail")
	}
	empty := filepath.Join(t.TempDir(), "empty.pem")
	_ = os.WriteFile(empty, []byte("not a cert"), 0o600)
	cfg.Targets[0].TLS = config.ScrapeTLS{CAFile: empty}
	if _, err := New(cfg, nil, &sink{}, nil, nil, "ua", quiet()); err == nil {
		t.Error("CA file without certificates should fail")
	}
	cfg.Targets[0].TLS = config.ScrapeTLS{CertFile: empty, KeyFile: empty}
	if _, err := New(cfg, nil, &sink{}, nil, nil, "ua", quiet()); err == nil {
		t.Error("bad client cert should fail")
	}
	cfg.Targets[0].TLS = config.ScrapeTLS{InsecureSkipVerify: true, ServerName: "x"}
	if _, err := New(cfg, nil, &sink{}, nil, nil, "ua", quiet()); err != nil {
		t.Error(err)
	}
}
