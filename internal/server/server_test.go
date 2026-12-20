package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/xyz0kRATOS/nex/internal/agent/exporter"
	"github.com/xyz0kRATOS/nex/internal/agent/pipeline"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

type testServer struct {
	cfg         config.Config
	base        string
	ingestToken string
	client      *http.Client // logged in as admin
	stop        func() error
}

const adminPassword = "integration-test-password"

func startServer(t *testing.T) *testServer {
	t.Helper()
	return startServerWith(t, nil)
}

// startServerWith starts a server after letting mod adjust the config.
func startServerWith(t *testing.T, mod func(*config.Config)) *testServer {
	t.Helper()
	flushInterval = 100 * time.Millisecond
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Server.HTTP.Listen = freeAddr(t)
	cfg.Server.OTLP.GRPCListen = freeAddr(t)
	cfg.Server.DataDir = filepath.Join(dir, "data")
	cfg.Server.Auth.BootstrapAdminPassword = adminPassword
	cfg.Server.Auth.AgentTokenFile = filepath.Join(dir, "shared", "agent-token")
	if mod != nil {
		mod(&cfg)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, config.Loaded{Config: cfg}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	ts := &testServer{cfg: cfg, base: "http://" + cfg.Server.HTTP.Listen}
	stopped := false
	ts.stop = func() error {
		if stopped {
			return nil
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(20 * time.Second):
			t.Fatal("server did not stop")
			return nil
		}
	}
	t.Cleanup(func() { _ = ts.stop() }) // release files even if the test fails
	waitFor(t, "server healthy", func() bool {
		resp, err := http.Get(ts.base + "/readyz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	// The token file may be written just after /readyz turns OK.
	waitFor(t, "agent token file", func() bool {
		fi, err := os.Stat(cfg.Server.Auth.AgentTokenFile)
		return err == nil && fi.Size() > 0
	})
	b, err := os.ReadFile(cfg.Server.Auth.AgentTokenFile)
	if err != nil {
		t.Fatalf("agent token not provisioned: %v", err)
	}
	ts.ingestToken = strings.TrimSpace(string(b))

	jar, _ := cookiejar.New(nil)
	ts.client = &http.Client{Jar: jar, Timeout: 30 * time.Second}
	resp, err := ts.client.Post(ts.base+"/api/v1/auth/login", "application/json",
		strings.NewReader(`{"email":"admin@localhost","password":"`+adminPassword+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	return ts
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second) // generous: -race on a loaded CI runner is slow
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (ts *testServer) get(t *testing.T, path string, v any) int {
	t.Helper()
	resp, err := ts.client.Get(ts.base + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if v != nil {
		_ = json.NewDecoder(resp.Body).Decode(v)
	}
	return resp.StatusCode
}

func rsrc(svc string) *resourcepb.Resource {
	return &resourcepb.Resource{Attributes: []*commonpb.KeyValue{otlpx.Str("service.name", svc), otlpx.Str("host.name", "web-1")}}
}

func TestServerEndToEnd(t *testing.T) {
	ts := startServer(t)
	ctx := context.Background()
	now := time.Now()
	ns := func(d time.Duration) uint64 { return uint64(now.Add(d).UnixNano()) }
	traceID := bytes.Repeat([]byte{0xab}, 16)
	sid := func(b byte) []byte { return []byte{0, 0, 0, 0, 0, 0, 0, b} }

	// --- unauthenticated ingest is rejected
	bad, _ := exporter.New(config.AgentServer{Endpoint: ts.cfg.Server.OTLP.GRPCListen, Token: "nexi_wrong", Insecure: true}, "test")
	defer bad.Close()
	if err := bad.Export(ctx, pipeline.Logs, mustMarshal(t, &collogspb.ExportLogsServiceRequest{})); err == nil ||
		!strings.Contains(err.Error(), "Unauthenticated") {
		t.Fatalf("bad token: %v", err)
	}

	// --- ingest over gRPC with the provisioned token (the agent's exporter)
	exp, _ := exporter.New(config.AgentServer{Endpoint: ts.cfg.Server.OTLP.GRPCListen, Token: ts.ingestToken, Insecure: true}, "test")
	defer exp.Close()
	send := func(sig pipeline.Signal, m proto.Message) {
		t.Helper()
		if err := exp.Export(ctx, sig, mustMarshal(t, m)); err != nil {
			t.Fatalf("export %v: %v", sig, err)
		}
	}
	send(pipeline.Traces, &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{
		{Resource: rsrc("checkout"), ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
			{
				TraceId: traceID, SpanId: sid(1), Name: "POST /checkout", Kind: tracepb.Span_SPAN_KIND_SERVER,
				StartTimeUnixNano: ns(-time.Second), EndTimeUnixNano: ns(-time.Second + 300*time.Millisecond),
				Status: &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR},
			},
			{
				TraceId: traceID, SpanId: sid(2), ParentSpanId: sid(1), Name: "POST /charge", Kind: tracepb.Span_SPAN_KIND_CLIENT,
				StartTimeUnixNano: ns(-time.Second + 10*time.Millisecond), EndTimeUnixNano: ns(-time.Second + 290*time.Millisecond),
				Status: &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR},
			},
		}}}},
		{Resource: rsrc("payments"), ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
			{
				TraceId: traceID, SpanId: sid(3), ParentSpanId: sid(2), Name: "POST /charge", Kind: tracepb.Span_SPAN_KIND_SERVER,
				StartTimeUnixNano: ns(-time.Second + 20*time.Millisecond), EndTimeUnixNano: ns(-time.Second + 280*time.Millisecond),
				Status: &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "gateway timeout"},
			},
		}}}},
	}})
	send(pipeline.Logs, &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		Resource: rsrc("payments"),
		ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{
			{
				TimeUnixNano: ns(-900 * time.Millisecond), SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, SeverityText: "ERROR",
				Body: otlpx.StrValue("upstream gateway timeout after 250ms"), TraceId: traceID, SpanId: sid(3),
				Attributes: []*commonpb.KeyValue{otlpx.Str("http.route", "/charge")},
			},
			{TimeUnixNano: ns(-800 * time.Millisecond), SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_INFO, Body: otlpx.StrValue("healthy")},
		}}},
	}}})
	gauge := func(v float64, at time.Duration) *metricspb.Metric {
		return otlpx.Gauge("container.cpu.utilization", "1", ns(at), otlpx.F(v))
	}
	send(pipeline.Metrics, &colmetricspb.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{
		Resource:     rsrc("payments"),
		ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{gauge(0.4, -20*time.Second), gauge(0.9, -2*time.Second)}}},
	}}})

	// --- ingest over OTLP/HTTP JSON
	body := `{"resourceLogs":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"frontend"}}]},
	  "scopeLogs":[{"logRecords":[{"severityNumber":13,"body":{"stringValue":"slow render 812ms"}}]}]}]}`
	req, _ := http.NewRequest(http.MethodPost, ts.base+"/v1/logs", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("OTLP/HTTP without token: %v %v", err, resp)
	}
	req, _ = http.NewRequest(http.MethodPost, ts.base+"/v1/logs", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+ts.ingestToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("OTLP/HTTP: %v %v", err, resp)
	}
	resp.Body.Close()

	// --- query: services with RED after the aggregator flush
	var services struct {
		Services []struct {
			Name   string
			Calls  int
			Errors int
		}
	}
	waitFor(t, "services with RED", func() bool {
		ts.get(t, "/api/v1/services?from=now-1h", &services)
		for _, s := range services.Services {
			if s.Name == "checkout" && s.Calls == 1 && s.Errors == 1 {
				return true
			}
		}
		return false
	})
	if len(services.Services) != 3 {
		t.Errorf("services = %+v", services.Services)
	}

	// --- log search
	var logs struct {
		Logs []struct {
			Body, Service, Severity string
			TraceID                 string `json:"trace_id"`
		}
	}
	q := url.QueryEscape(`service:payments level:>=warn "gateway timeout" attr.http.route:/charge`)
	waitFor(t, "log search", func() bool {
		ts.get(t, "/api/v1/logs?from=now-1h&q="+q, &logs)
		return len(logs.Logs) == 1
	})
	if logs.Logs[0].TraceID != hex.EncodeToString(traceID) {
		t.Errorf("log trace id = %q", logs.Logs[0].TraceID)
	}
	ts.get(t, "/api/v1/logs?from=now-1h&q="+url.QueryEscape("-healthy"), &logs)
	for _, l := range logs.Logs {
		if l.Body == "healthy" {
			t.Error("negated word not excluded")
		}
	}
	if code := ts.get(t, "/api/v1/logs?q="+url.QueryEscape("level:loud"), nil); code != http.StatusBadRequest {
		t.Errorf("bad query status %d", code)
	}

	// --- trace detail with linked logs
	var tr struct {
		Spans []struct{ Service, Name, Status string }
		Logs  []struct{ Body string }
	}
	// Spans and logs commit in separate writer batches: wait until both are visible.
	var trCode int
	waitFor(t, "trace with spans and linked log", func() bool {
		tr.Spans, tr.Logs = nil, nil
		trCode = ts.get(t, "/api/v1/traces/"+hex.EncodeToString(traceID), &tr)
		return trCode == http.StatusOK && len(tr.Spans) == 3 && len(tr.Logs) == 1
	})
	var withAnalysis struct {
		Analysis struct {
			ErrorOrigins []string `json:"error_origins"`
			CriticalPath []struct {
				SpanID string `json:"span_id"`
			} `json:"critical_path"`
			DurationMs float64 `json:"duration_ms"`
		}
	}
	ts.get(t, "/api/v1/traces/"+hex.EncodeToString(traceID), &withAnalysis)
	// payments' server span failed and has no failing children: that's where the error started.
	if o := withAnalysis.Analysis.ErrorOrigins; len(o) != 1 || o[0] != hex.EncodeToString(sid(3)) {
		t.Errorf("error origins = %v", o)
	}
	if len(withAnalysis.Analysis.CriticalPath) == 0 || withAnalysis.Analysis.DurationMs != 300 {
		t.Errorf("analysis = %+v", withAnalysis.Analysis)
	}
	var origins struct {
		SampledTraces int `json:"sampled_traces"`
		Origins       []struct {
			Service, Operation string
			Downstream         bool
			Traces             int
		}
	}
	waitFor(t, "error origins", func() bool {
		ts.get(t, "/api/v1/services/checkout/error-origins?from=now-1h", &origins)
		return origins.SampledTraces == 1
	})
	if len(origins.Origins) != 1 || origins.Origins[0].Service != "payments" || !origins.Origins[0].Downstream {
		t.Errorf("checkout's failures should be attributed downstream to payments: %+v", origins)
	}

	var traces struct {
		Traces []struct {
			RootService string `json:"root_service"`
			Errors      int
		}
	}
	ts.get(t, "/api/v1/traces?from=now-1h&errors=true&service=payments", &traces)
	if len(traces.Traces) != 1 || traces.Traces[0].RootService != "checkout" {
		t.Errorf("trace search = %+v", traces.Traces)
	}

	// --- edges and metrics
	var edges struct {
		Edges []struct{ Parent, Child string }
	}
	waitFor(t, "edge checkout->payments", func() bool {
		ts.get(t, "/api/v1/edges?from=now-1h", &edges)
		return len(edges.Edges) == 1 && edges.Edges[0].Parent == "checkout" && edges.Edges[0].Child == "payments"
	})
	var health struct {
		Services []struct {
			Service, Status string
			Score           float64
			Components      []struct{ Name string }
		}
	}
	statusOf := map[string]string{}
	components := map[string]int{}
	// Metrics may reach the 1-minute rollups one aggregate flush after the
	// request stats, so wait until payments has all three components.
	waitFor(t, "health with all components", func() bool {
		ts.get(t, "/api/v1/health", &health)
		for _, h := range health.Services {
			statusOf[h.Service], components[h.Service] = h.Status, len(h.Components)
		}
		return components["payments"] == 3
	})
	// checkout failed its only request and calls a failing service. payments
	// failed too; its exact score depends on whether the 40% and 90% CPU
	// samples land in the same minute bucket, but it is never healthy.
	// frontend sent only logs: no basis for a score.
	if statusOf["checkout"] != "critical" || statusOf["payments"] == "healthy" || statusOf["frontend"] != "unknown" {
		t.Errorf("health = %+v", health.Services)
	}

	var edgeRED struct {
		Points []struct{ Calls, Errors int }
	}
	ts.get(t, "/api/v1/edges/red?parent=checkout&child=payments&from=now-1h", &edgeRED)
	if len(edgeRED.Points) != 1 || edgeRED.Points[0].Calls != 1 || edgeRED.Points[0].Errors != 1 {
		t.Errorf("edge RED = %+v", edgeRED)
	}
	if code := ts.get(t, "/api/v1/edges/red?parent=checkout", nil); code != http.StatusBadRequest {
		t.Errorf("edge RED without child: %d", code)
	}
	ts.get(t, "/api/v1/traces?from=now-1h&sort=duration", &traces)
	if len(traces.Traces) != 1 {
		t.Errorf("slowest-first search = %+v", traces.Traces)
	}

	var m struct {
		Resolution string
		Series     []struct {
			Labels map[string]string
			Points [][2]float64
		}
	}
	// Points reach the store asynchronously; wait until both have landed.
	waitFor(t, "metric points", func() bool {
		m.Series = nil
		ts.get(t, "/api/v1/metrics/query?name=container.cpu.utilization&from=now-5m&step=10s&agg=max&host=web-*", &m)
		return len(m.Series) == 1 && len(m.Series[0].Points) == 2
	})
	if m.Resolution != "raw" || len(m.Series) != 1 || len(m.Series[0].Points) != 2 || m.Series[0].Labels["service"] != "payments" {
		t.Errorf("metric query = %+v", m)
	}

	// --- deploy event with the ingest token
	req, _ = http.NewRequest(http.MethodPost, ts.base+"/api/v1/events", strings.NewReader(`{"kind":"deploy","service":"payments","title":"v1.4.2"}`))
	req.Header.Set("Authorization", "Bearer "+ts.ingestToken)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("post event: %v %v", err, resp)
	}
	var evs struct {
		Events []struct{ Kind, Title string }
	}
	ts.get(t, "/api/v1/events?from=now-1h", &evs)
	if len(evs.Events) != 1 || evs.Events[0].Title != "v1.4.2" {
		t.Errorf("events = %+v", evs.Events)
	}

	// --- incidents (detection needs hours of history; here only the API shape)
	var incs struct {
		Incidents []any `json:"incidents"`
		Open      int   `json:"open"`
	}
	if code := ts.get(t, "/api/v1/incidents?status=open", &incs); code != http.StatusOK || incs.Incidents == nil {
		t.Errorf("incidents: %d %+v", code, incs)
	}
	if code := ts.get(t, "/api/v1/incidents?status=bogus", nil); code != http.StatusBadRequest {
		t.Errorf("bad status filter: %d", code)
	}
	if code := ts.get(t, "/api/v1/incidents/12345", nil); code != http.StatusNotFound {
		t.Errorf("unknown incident: %d", code)
	}

	// --- live tail
	tailReq, _ := http.NewRequest(http.MethodGet, ts.base+"/api/v1/logs/tail?q="+url.QueryEscape("service:frontend"), nil)
	tailCtx, cancelTail := context.WithTimeout(ctx, 10*time.Second)
	defer cancelTail()
	tailResp, err := ts.client.Do(tailReq.WithContext(tailCtx))
	if err != nil {
		t.Fatal(err)
	}
	defer tailResp.Body.Close()
	got := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(tailResp.Body)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "data: ") && strings.Contains(sc.Text(), "tail me") {
				got <- sc.Text()
				return
			}
		}
	}()
	time.Sleep(100 * time.Millisecond) // subscription registered
	for _, svc := range []string{"other", "frontend"} {
		send(pipeline.Logs, &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
			Resource:  rsrc(svc),
			ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{{TimeUnixNano: uint64(time.Now().UnixNano()), Body: otlpx.StrValue("tail me " + svc)}}}},
		}}})
	}
	select {
	case line := <-got:
		if !strings.Contains(line, `"service":"frontend"`) {
			t.Errorf("tail delivered %s", line)
		}
	case <-tailCtx.Done():
		t.Fatal("live tail delivered nothing")
	}

	// --- API auth
	anon, err := http.Get(ts.base + "/api/v1/services")
	if err != nil || anon.StatusCode != http.StatusUnauthorized {
		t.Errorf("anonymous API: %v %v", err, anon)
	}
	var status map[string]any
	if code := ts.get(t, "/api/v1/status", &status); code != http.StatusOK || status["writer"] == nil {
		t.Errorf("status %d %v", code, status)
	}

	cancelTail()
	if err := ts.stop(); err != nil {
		t.Fatalf("Run returned %v", err)
	}
}

func TestDataSurvivesRestart(t *testing.T) {
	ts := startServer(t)
	exp, _ := exporter.New(config.AgentServer{Endpoint: ts.cfg.Server.OTLP.GRPCListen, Token: ts.ingestToken, Insecure: true}, "test")
	err := exp.Export(context.Background(), pipeline.Logs, mustMarshal(t, &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		Resource:  rsrc("api"),
		ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{{TimeUnixNano: uint64(time.Now().UnixNano()), Body: otlpx.StrValue("persist me")}}}},
	}}}))
	exp.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.stop(); err != nil { // shutdown drains the writer
		t.Fatal(err)
	}

	cfg := ts.cfg
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, config.Loaded{Config: cfg}, slog.New(slog.NewTextHandler(io.Discard, nil))) }()
	defer func() { cancel(); <-done }()
	base := "http://" + cfg.Server.HTTP.Listen
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	waitFor(t, "restart", func() bool {
		resp, err := c.Post(base+"/api/v1/auth/login", "application/json", strings.NewReader(fmt.Sprintf(`{"email":"admin@localhost","password":%q}`, adminPassword)))
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	resp, err := c.Get(base + "/api/v1/logs?from=now-1h&q=persist")
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Logs []struct{ Body string } }
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if len(out.Logs) != 1 {
		t.Fatalf("log lost across restart: %+v", out)
	}
}

func mustMarshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
