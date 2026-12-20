package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

type sink struct {
	mu      sync.Mutex
	logs    []*logspb.ResourceLogs
	metrics []*metricspb.ResourceMetrics
}

func (s *sink) AddLogs(_ context.Context, rl []*logspb.ResourceLogs) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, rl...)
	return nil
}

func (s *sink) AddMetrics(_ context.Context, rm []*metricspb.ResourceMetrics) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metrics = append(s.metrics, rm...)
	return nil
}

type logRec struct {
	body, service, sev, stream, event string
	trace                             []byte
}

func (s *sink) records() []logRec {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []logRec
	for _, rl := range s.logs {
		for _, sl := range rl.ScopeLogs {
			for _, r := range sl.LogRecords {
				out = append(out, logRec{
					body: r.Body.GetStringValue(), service: otlpx.Get(rl.Resource.Attributes, "service.name"),
					sev: r.SeverityText, stream: otlpx.Get(r.Attributes, "log.iostream"),
					event: otlpx.Get(r.Attributes, "event.name"), trace: r.TraceId,
				})
			}
		}
	}
	return out
}

func (s *sink) metricNames() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]bool{}
	for _, rm := range s.metrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				out[m.Name] = true
			}
		}
	}
	return out
}

func frame(stream byte, s string) []byte {
	b := make([]byte, 8+len(s))
	b[0] = stream
	binary.BigEndian.PutUint32(b[4:], uint32(len(s)))
	copy(b[8:], s)
	return b
}

// fakeDocker serves the handful of Engine API endpoints the collector uses.
func fakeDocker(t *testing.T, started time.Time) *httptest.Server {
	t.Helper()
	ts := started.Add(time.Second).UTC().Format(time.RFC3339Nano)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_ping", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "OK") })
	mux.HandleFunc("GET /containers/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]ContainerSummary{
			{
				ID: "abc123", Names: []string{"/shop-payments-1"}, Image: "shop/payments:1.4", State: "running",
				Labels: map[string]string{"com.docker.compose.service": "payments", "com.docker.compose.project": "shop"},
			},
			{ID: "skipme", Names: []string{"/noisy"}, Labels: map[string]string{LabelCollect: "false"}},
		})
	})
	mux.HandleFunc("GET /containers/abc123/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"Id":"abc123","Name":"/shop-payments-1","RestartCount":2,
			"State":{"Status":"running","StartedAt":%q},
			"Config":{"Image":"shop/payments:1.4","Tty":false,"Labels":{"com.docker.compose.service":"payments","com.docker.compose.project":"shop"}},
			"HostConfig":{"NanoCpus":500000000}}`, started.UTC().Format(time.RFC3339Nano))
	})
	var statsCalls int
	var mu sync.Mutex
	mux.HandleFunc("GET /containers/abc123/stats", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		statsCalls++
		n := uint64(statsCalls)
		mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"cpu_stats":{"cpu_usage":{"total_usage":%d},"system_cpu_usage":%d,"online_cpus":4},
			"memory_stats":{"usage":209715200,"limit":536870912,"stats":{"inactive_file":10485760}},
			"networks":{"eth0":{"rx_bytes":100,"tx_bytes":200}},
			"blkio_stats":{"io_service_bytes_recursive":[{"op":"read","value":10},{"op":"write","value":20}]}}`,
			n*1e9, n*4e9)
	})
	mux.HandleFunc("GET /containers/abc123/logs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("timestamps") != "1" || r.URL.Query().Get("follow") != "1" {
			http.Error(w, "bad query", http.StatusBadRequest)
			return
		}
		var b bytes.Buffer
		b.Write(frame(1, ts+" INFO payment service ready\n"))
		b.Write(frame(2, ts+" ERROR charge failed trace_id=4bf92f3577b34da6a3ce929d0e0e4736\n"))
		// A panic split across frames, with its trace on following lines.
		b.Write(frame(2, ts+" panic: nil map write\n"+ts+" \n"))
		b.Write(frame(2, ts+" goroutine 1 [running]:\n"+ts+" main.main()\n"))
		b.Write(frame(1, ts+` {"level":"warn","msg":"slow downstream","dur_ms":812}`+"\n"))
		_, _ = w.Write(b.Bytes())
		w.(http.Flusher).Flush()
		<-r.Context().Done() // follow=1: keep the stream open
	})
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"Type":"container","Action":"oom","Actor":{"ID":"abc123","Attributes":{"name":"shop-payments-1","image":"shop/payments:1.4","com.docker.compose.service":"payments","com.docker.compose.project":"shop"}},"timeNano":%d}`+"\n", time.Now().UnixNano())
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	return httptest.NewServer(mux)
}

func TestCollectorAgainstFakeDaemon(t *testing.T) {
	started := time.Now().Add(-2 * time.Second) // started after the agent: startup logs are captured
	srv := fakeDocker(t, started)
	defer srv.Close()

	s := &sink{}
	dir := t.TempDir()
	c := New(config.DockerCollector{Enabled: true, Endpoint: "tcp://" + strings.TrimPrefix(srv.URL, "http://"), Interval: config.Duration(50 * time.Millisecond)},
		s, nil, dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.started = started.Add(-time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = c.Run(ctx); close(done) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && (len(s.records()) < 5 || !s.metricNames()["container.cpu.utilization"]) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done

	recs := s.records()
	byBody := map[string]logRec{}
	for _, r := range recs {
		byBody[strings.SplitN(r.body, "\n", 2)[0]] = r
		if r.service != "payments" {
			t.Errorf("record %q has service %q, want payments", r.body, r.service)
		}
	}
	if r := byBody["INFO payment service ready"]; r.sev != "INFO" || r.stream != "stdout" {
		t.Errorf("info line: %+v", r)
	}
	if r := byBody["ERROR charge failed trace_id=4bf92f3577b34da6a3ce929d0e0e4736"]; r.sev != "ERROR" || len(r.trace) != 16 || r.stream != "stderr" {
		t.Errorf("error line: %+v", r)
	}
	if r := byBody["panic: nil map write"]; r.sev != "FATAL" || !strings.Contains(r.body, "main.main()") {
		t.Errorf("panic not joined: %+v", r)
	}
	if r := byBody["slow downstream"]; r.sev != "WARN" {
		t.Errorf("json line: %+v", r)
	}
	if r := byBody["container killed: out of memory"]; r.event != "container.oom" || r.sev != "ERROR" {
		t.Errorf("oom event: %+v", r)
	}
	for _, m := range []string{"container.cpu.utilization", "container.memory.usage", "container.memory.utilization", "container.network.io", "container.disk.io", "container.restarts"} {
		if !s.metricNames()[m] {
			t.Errorf("missing metric %s", m)
		}
	}
	// The checkpoint was persisted on shutdown.
	if b, err := os.ReadFile(dir + "/docker-logs.json"); err != nil || !strings.Contains(string(b), "abc123") {
		t.Errorf("checkpoint not saved: %s %v", b, err)
	}
}

func TestContainerMetricsCPU(t *testing.T) {
	ct := &container{cpuLimit: 0.5}
	var s Stats
	s.CPUStats.OnlineCPUs = 4
	s.CPUStats.CPUUsage.TotalUsage, s.CPUStats.SystemUsage = 1e9, 4e9
	containerMetrics(ct, s, time.Now(), 0) // baseline
	s.CPUStats.CPUUsage.TotalUsage, s.CPUStats.SystemUsage = 1.25e9, 6e9
	// 0.25s of CPU over 2s of all-CPU time on 4 CPUs = 0.5 cores; limit 0.5 => 100%.
	var util, cores float64
	for _, m := range containerMetrics(ct, s, time.Now(), 0) {
		switch m.Name {
		case "container.cpu.utilization":
			util = m.GetGauge().DataPoints[0].GetAsDouble()
		case "container.cpu.usage":
			cores = m.GetGauge().DataPoints[0].GetAsDouble()
		}
	}
	if cores != 0.5 || util != 1 {
		t.Fatalf("cores=%v util=%v", cores, util)
	}
}

func TestMemoryLimitEqualToHostIsNoLimit(t *testing.T) {
	var s Stats
	s.MemoryStats.Usage, s.MemoryStats.Limit = 100<<20, 8<<30
	has := func(hostMem uint64) bool {
		for _, m := range containerMetrics(&container{}, s, time.Now(), hostMem) {
			if m.Name == "container.memory.utilization" {
				return true
			}
		}
		return false
	}
	if has(8 << 30) {
		t.Error("a limit equal to host memory means no limit; utilization must not be reported")
	}
	if !has(16 << 30) {
		t.Error("a real 8 GiB limit on a 16 GiB host must be reported")
	}
}

func TestResourceAndImage(t *testing.T) {
	r := buildResource("id1", "web-1", "ghcr.io/acme/web:2.0@sha256:abc", map[string]string{
		"com.docker.compose.service": "web", "com.docker.compose.project": "acme", LabelService: "frontend",
	}, []*commonpb.KeyValue{otlpx.Str("host.name", "h1"), otlpx.Str("service.name", "ignored")})
	a := r.Attributes
	if otlpx.Get(a, "service.name") != "frontend" || otlpx.Get(a, "service.namespace") != "acme" ||
		otlpx.Get(a, "container.image.name") != "ghcr.io/acme/web" || otlpx.Get(a, "container.image.tag") != "2.0" ||
		otlpx.Get(a, "host.name") != "h1" {
		t.Fatalf("attrs = %v", a)
	}
	if n, tag := splitImage("localhost:5000/app"); n != "localhost:5000/app" || tag != "" {
		t.Fatalf("registry port mistaken for tag: %q %q", n, tag)
	}
}

func TestDemuxPartialLines(t *testing.T) {
	var b bytes.Buffer
	b.Write(frame(1, "2026-12-01T10:00:00Z hel"))
	b.Write(frame(1, "lo\n2026-12-01T10:00:01Z second\r\n"))
	out := make(chan rawLine, 10)
	_ = readMultiplexed(&b, out)
	close(out)
	var got []string
	for l := range out {
		got = append(got, l.text)
	}
	if len(got) != 2 || got[0] != "hello" || got[1] != "second" {
		t.Fatalf("got %q", got)
	}
}

// TestRealDocker runs against a real daemon when NEX_TEST_DOCKER=1.
func TestRealDocker(t *testing.T) {
	if os.Getenv("NEX_TEST_DOCKER") != "1" {
		t.Skip("set NEX_TEST_DOCKER=1 to run against a real Docker daemon")
	}
	name := fmt.Sprintf("nex-test-%d", time.Now().UnixNano())
	out, err := exec.Command("docker", "run", "-d", "--rm", "--name", name, "--label", "nex.service=realtest",
		"alpine:3.20", "sh", "-c", "for i in $(seq 1 1000); do echo \"ERROR tick $i\"; sleep 0.2; done").CombinedOutput()
	if err != nil {
		t.Fatalf("docker run: %v %s", err, out)
	}
	defer func() { _ = exec.Command("docker", "rm", "-f", name).Run() }()

	s := &sink{}
	c := New(config.DockerCollector{Enabled: true, Interval: config.Duration(500 * time.Millisecond)}, s, nil, t.TempDir(),
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = c.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	deadline := time.Now().Add(20 * time.Second)
	t0 := time.Now()
	var logsAt, metricsAt time.Duration
	for time.Now().Before(deadline) {
		found := false
		for _, r := range s.records() {
			if r.service == "realtest" && strings.HasPrefix(r.body, "ERROR tick") && r.sev == "ERROR" {
				found = true
			}
		}
		if found && logsAt == 0 {
			logsAt = time.Since(t0)
		}
		if s.metricNames()["container.cpu.utilization"] && metricsAt == 0 {
			metricsAt = time.Since(t0)
		}
		if logsAt > 0 && metricsAt > 0 {
			t.Logf("first log after %v, first cpu metric after %v", logsAt, metricsAt)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("no logs/metrics from real container; got %d records, metrics %v", len(s.records()), s.metricNames())
}

func TestNewContainerDiscoveryAndFormat(t *testing.T) {
	c := New(config.DockerCollector{}, &sink{}, nil, t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	var info ContainerInfo
	err := json.Unmarshal([]byte(`{"Id":"x1","Name":"/web",
		"Config":{"Image":"nginx:1.27","Labels":{"nex.scrape":"true"},"ExposedPorts":{"80/tcp":{},"53/udp":{},"9113/tcp":{}}},
		"HostConfig":{"NetworkMode":"bridge"},
		"NetworkSettings":{"Networks":{"bridge":{"IPAddress":"172.17.0.5"},"none":{"IPAddress":""}}}}`), &info)
	if err != nil {
		t.Fatal(err)
	}
	ct := c.newContainer(info)
	if ct.format != "nginx" || len(ct.ips) != 1 || ct.ips["bridge"] != "172.17.0.5" || fmt.Sprint(ct.ports) != "[80 9113]" || ct.hostNet {
		t.Fatalf("container = %+v", ct)
	}
	c.ctrs[ct.id] = ct
	d := c.Containers()
	if len(d) != 1 || d[0].ID != "x1" || d[0].Labels["nex.scrape"] != "true" || d[0].Resource != ct.resource {
		t.Fatalf("discovered = %+v", d)
	}

	for _, tc := range []struct{ label, image, want string }{
		{"", "postgres:16", "postgres"},
		{"redis", "acme/app", "redis"},
		{"auto", "nginx", "auto"},
		{"bogus", "mysql:8", "mysql"},
		{"", "acme/app", ""},
	} {
		if got := logFormat(tc.label, tc.image); got != tc.want {
			t.Errorf("logFormat(%q, %q) = %q, want %q", tc.label, tc.image, got, tc.want)
		}
	}
}
