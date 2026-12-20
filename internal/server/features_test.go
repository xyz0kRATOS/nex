package server

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/xyz0kRATOS/nex/internal/agent/exporter"
	"github.com/xyz0kRATOS/nex/internal/agent/pipeline"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// do sends a JSON request with the admin session and decodes the answer.
func (ts *testServer) do(t *testing.T, method, path, body string, v any) int {
	t.Helper()
	req, _ := http.NewRequest(method, ts.base+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if v != nil {
		_ = json.NewDecoder(resp.Body).Decode(v)
	}
	return resp.StatusCode
}

func TestDataFeatures(t *testing.T) {
	ts := startServer(t)
	ctx := context.Background()

	// --- writes need a session and JSON
	req, _ := http.NewRequest(http.MethodPost, ts.base+"/api/v1/saved-searches", strings.NewReader(`{"name":"x"}`))
	req.Header.Set("Content-Type", "text/plain")
	if resp, err := ts.client.Do(req); err != nil || resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("form-encoded write: %v %v", err, resp)
	}
	req, _ = http.NewRequest(http.MethodPost, ts.base+"/api/v1/saved-searches", strings.NewReader(`{"name":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+ts.ingestToken)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("token write: %v %v", err, resp)
	}

	// --- log metric defined before the logs arrive
	var lm struct {
		ID     int64
		Metric string
	}
	if c := ts.do(t, "POST", "/api/v1/log-metrics", `{"name":"declined","query":"\"payment declined\"","group_by_service":true}`, &lm); c != http.StatusCreated || lm.Metric != "log.declined" {
		t.Fatalf("create log metric: %d %+v", c, lm)
	}
	if c := ts.do(t, "POST", "/api/v1/log-metrics", `{"name":"bad","query":"\"open"}`, nil); c != http.StatusBadRequest {
		t.Errorf("bad log metric: %d", c)
	}

	exp, _ := exporter.New(config.AgentServer{Endpoint: ts.cfg.Server.OTLP.GRPCListen, Token: ts.ingestToken, Insecure: true}, "test")
	defer exp.Close()
	send := func(sig pipeline.Signal, m proto.Message) {
		t.Helper()
		if err := exp.Export(ctx, sig, mustMarshal(t, m)); err != nil {
			t.Fatalf("export %v: %v", sig, err)
		}
	}
	now := time.Now()
	var lrs []*logspb.LogRecord
	for i := range 4 {
		lrs = append(lrs, &logspb.LogRecord{
			TimeUnixNano: uint64(now.Add(-time.Duration(i) * time.Second).UnixNano()), SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_WARN,
			Body: otlpx.StrValue("=HYPERLINK(\"x\") payment declined"),
		})
	}
	send(pipeline.Logs, &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		Resource: rsrc("checkout"), ScopeLogs: []*logspb.ScopeLogs{{LogRecords: lrs}},
	}}})

	// Requests: 100 per minute for the last 30 minutes, 10% failing in the last 10.
	var spans []*tracepb.Span
	start := now.Add(-30 * time.Minute)
	for i := range 3000 {
		at := start.Add(time.Duration(i) * 600 * time.Millisecond)
		sp := &tracepb.Span{
			TraceId: append(make([]byte, 12), byte(i>>24), byte(i>>16), byte(i>>8), byte(i)|1), SpanId: []byte{1, 0, 0, 0, 0, 0, 0, 1},
			Name: "GET /cart", Kind: tracepb.Span_SPAN_KIND_SERVER,
			StartTimeUnixNano: uint64(at.UnixNano()), EndTimeUnixNano: uint64(at.Add(50 * time.Millisecond).UnixNano()),
		}
		if at.After(now.Add(-10*time.Minute)) && i%10 == 0 {
			sp.Status = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR}
		}
		spans = append(spans, sp)
	}
	send(pipeline.Traces, &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource: rsrc("checkout"), ScopeSpans: []*tracepb.ScopeSpans{{Spans: spans}},
	}}})

	// --- log metric reaches the rollups
	var m struct {
		Resolution string
		Series     []struct {
			Labels map[string]string
			Points [][2]float64
		}
	}
	waitFor(t, "log metric points", func() bool {
		ts.get(t, "/api/v1/metrics/query?name=log.declined&from=now-10m&agg=sum&group_by=service", &m)
		total := 0.0
		for _, s := range m.Series {
			for _, p := range s.Points {
				total += p[1]
			}
		}
		return total == 4 && m.Series[0].Labels["service"] == "checkout"
	})
	if m.Resolution != "1m" {
		t.Errorf("log metric resolution %s", m.Resolution)
	}

	// --- log counts
	var lc struct{ Points [][2]float64 }
	waitFor(t, "log count", func() bool {
		ts.get(t, "/api/v1/logs/count?q=declined&from=now-10m&step=1m", &lc)
		n := 0.0
		for _, p := range lc.Points {
			n += p[1]
		}
		return n == 4
	})

	// --- CSV export escapes formula cells
	resp, err := ts.client.Get(ts.base + "/api/v1/logs?format=csv&q=declined&from=now-10m")
	if err != nil {
		t.Fatal(err)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") {
		t.Errorf("content-disposition %q", cd)
	}
	rows, err := csv.NewReader(resp.Body).ReadAll()
	resp.Body.Close()
	if err != nil || len(rows) != 5 || rows[0][3] != "body" || !strings.HasPrefix(rows[1][3], "'=HYPERLINK") {
		t.Fatalf("csv rows = %v (%v)", rows, err)
	}
	resp, _ = ts.client.Get(ts.base + "/api/v1/logs?format=json&q=declined&from=now-10m&limit=2")
	var lj struct{ Logs []map[string]any }
	_ = json.NewDecoder(resp.Body).Decode(&lj)
	resp.Body.Close()
	if len(lj.Logs) != 2 {
		t.Errorf("json export rows = %d", len(lj.Logs))
	}
	if c := ts.get(t, "/api/v1/traces?format=xml", nil); c != http.StatusBadRequest {
		t.Errorf("bad format: %d", c)
	}
	for _, p := range []string{
		"/api/v1/traces?format=csv&from=now-1h",
		"/api/v1/metrics/query?name=log.declined&format=csv&from=now-1h",
		"/api/v1/services/checkout/red?format=csv&from=now-1h",
		"/api/v1/logs/count?q=declined&format=csv&from=now-1h",
	} {
		resp, err := ts.client.Get(ts.base + p)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/csv") || len(b) == 0 {
			t.Errorf("%s: %d %s", p, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
	}

	// --- saved searches and dashboards
	var ss struct{ ID int64 }
	if c := ts.do(t, "POST", "/api/v1/saved-searches", `{"name":"declines","query":"declined","range":"1h","shared":true}`, &ss); c != http.StatusCreated {
		t.Fatalf("save search: %d", c)
	}
	var list struct{ Searches []struct{ Name string } }
	ts.get(t, "/api/v1/saved-searches", &list)
	if len(list.Searches) != 1 || list.Searches[0].Name != "declines" {
		t.Errorf("searches = %+v", list)
	}
	var dash struct {
		ID   int64
		Spec struct{ Panels []struct{ ID string } }
	}
	body := `{"name":"Checkout","spec":{"panels":[{"id":"p1","type":"logs","w":6,"h":2,"logs":{"q":"declined"}}]}}`
	if c := ts.do(t, "POST", "/api/v1/dashboards", body, &dash); c != http.StatusCreated || len(dash.Spec.Panels) != 1 {
		t.Fatalf("create dashboard: %d %+v", c, dash)
	}
	resp, _ = ts.client.Get(ts.base + "/api/v1/dashboards/" + itoa(dash.ID) + "?format=json")
	var exported map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&exported)
	resp.Body.Close()
	if exported["name"] != "Checkout" || exported["spec"] == nil {
		t.Errorf("export = %v", exported)
	}
	if c := ts.do(t, "PUT", "/api/v1/dashboards/"+itoa(dash.ID), `{"name":"Checkout 2","spec":{"panels":[]}}`, &dash); c != http.StatusOK || len(dash.Spec.Panels) != 0 {
		t.Errorf("update dashboard: %d %+v", c, dash)
	}
	var dl struct{ Dashboards []map[string]any }
	ts.get(t, "/api/v1/dashboards", &dl)
	if len(dl.Dashboards) != 1 || dl.Dashboards[0]["name"] != "Checkout 2" {
		t.Errorf("dashboards = %+v", dl)
	}
	if c := ts.do(t, "PUT", "/api/v1/saved-searches/"+itoa(ss.ID), `{"name":"declines","query":"declined level:warn","shared":true}`, nil); c != http.StatusOK {
		t.Errorf("update search: %d", c)
	}
	if c := ts.do(t, "DELETE", "/api/v1/saved-searches/"+itoa(ss.ID), "{}", nil); c != http.StatusNoContent {
		t.Errorf("delete search: %d", c)
	}
	if c := ts.do(t, "DELETE", "/api/v1/saved-searches/x", "{}", nil); c != http.StatusBadRequest {
		t.Errorf("bad id: %d", c)
	}
	if c := ts.do(t, "PUT", "/api/v1/log-metrics/"+itoa(lm.ID), `{"query":"declined service:checkout"}`, nil); c != http.StatusOK {
		t.Errorf("update log metric: %d", c)
	}
	var lms struct {
		LogMetrics []struct{ Query string } `json:"log_metrics"`
	}
	ts.get(t, "/api/v1/log-metrics", &lms)
	if len(lms.LogMetrics) != 1 || lms.LogMetrics[0].Query != "declined service:checkout" {
		t.Errorf("log metrics = %+v", lms)
	}
	if c := ts.do(t, "DELETE", "/api/v1/dashboards/"+itoa(dash.ID), "{}", nil); c != http.StatusNoContent {
		t.Errorf("delete dashboard: %d", c)
	}
	if c := ts.get(t, "/api/v1/dashboards/"+itoa(dash.ID), nil); c != http.StatusNotFound {
		t.Errorf("deleted dashboard: %d", c)
	}

	// --- SLO: 10% errors over the last 10 minutes blows a 99.9% budget
	var created struct{ ID int64 }
	if c := ts.do(t, "POST", "/api/v1/slos", `{"service":"checkout","kind":"availability","target":0.999,"window_days":7}`, &created); c != http.StatusCreated {
		t.Fatalf("create slo: %d", c)
	}
	if c := ts.do(t, "POST", "/api/v1/slos", `{"service":"checkout","kind":"latency","target":0.99,"window_days":7}`, nil); c != http.StatusBadRequest {
		t.Errorf("latency slo without threshold: %d", c)
	}
	var detail struct {
		Name   string
		Status struct {
			SLI             *float64
			Total           float64
			BudgetRemaining float64            `json:"budget_remaining"`
			BurnRates       map[string]float64 `json:"burn_rates"`
			State           string
		}
		Burndown [][2]float64
	}
	waitFor(t, "slo evaluated", func() bool {
		ts.get(t, "/api/v1/slos/"+itoa(created.ID), &detail)
		return detail.Status.Total >= 2900
	})
	if detail.Status.State != "exhausted" || detail.Status.BurnRates["1h"] < 30 || len(detail.Burndown) == 0 {
		t.Errorf("slo = %+v", detail)
	}
	var slos struct{ SLOs []map[string]any }
	ts.get(t, "/api/v1/slos", &slos)
	if len(slos.SLOs) != 1 {
		t.Errorf("slos = %+v", slos)
	}

	// --- deploy regression: errors start right after this deploy
	deployAt := now.Add(-10 * time.Minute).UTC().Format(time.RFC3339Nano)
	if c := ts.do(t, "POST", "/api/v1/events", `{"kind":"deploy","service":"checkout","title":"v2","time":"`+deployAt+`"}`, nil); c != http.StatusCreated {
		t.Fatalf("post deploy: %d", c)
	}
	var deps struct {
		Deploys []struct {
			Verdict string
			Reasons []string
			Before  struct{ Calls int }
			After   struct{ Calls int }
		}
	}
	ts.get(t, "/api/v1/services/checkout/deploys?from=now-1h&window=5m", &deps)
	if len(deps.Deploys) != 1 || deps.Deploys[0].Verdict != "regression" {
		t.Errorf("deploys = %+v", deps)
	}

	if c := ts.do(t, "PUT", "/api/v1/slos/"+itoa(created.ID), `{"service":"checkout","kind":"latency","threshold_ms":500,"target":0.99,"window_days":28}`, nil); c != http.StatusOK {
		t.Errorf("update slo: %d", c)
	}
	ts.get(t, "/api/v1/slos/"+itoa(created.ID), &detail)
	if detail.Status.State != "ok" { // every request took 50ms
		t.Errorf("latency slo = %+v", detail.Status)
	}
	if c := ts.do(t, "DELETE", "/api/v1/slos/"+itoa(created.ID), "{}", nil); c != http.StatusNoContent {
		t.Errorf("delete slo: %d", c)
	}
	if c := ts.do(t, "DELETE", "/api/v1/log-metrics/"+itoa(lm.ID), "{}", nil); c != http.StatusNoContent {
		t.Errorf("delete log metric: %d", c)
	}
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
