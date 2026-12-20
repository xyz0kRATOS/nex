package rum

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlprecv"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
)

const (
	goodKey = "nexb_good"
	trace   = "0af7651916cd43dd8448eb211c80319c"
	page    = "b7ad6b7169203331"
	child   = "00f067aa0ba902b7"
)

type fakeAuth struct{ tok auth.BrowserToken }

func (f fakeAuth) VerifyBrowserToken(_ context.Context, s string) (auth.BrowserToken, error) {
	if s != goodKey {
		return auth.BrowserToken{}, auth.ErrInvalid
	}
	return f.tok, nil
}

type sink struct {
	mu      sync.Mutex
	traces  []*coltracepb.ExportTraceServiceRequest
	logs    []*collogspb.ExportLogsServiceRequest
	metrics []*colmetricspb.ExportMetricsServiceRequest
	err     error
}

func (s *sink) ConsumeTraces(_ context.Context, r *coltracepb.ExportTraceServiceRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.traces = append(s.traces, r)
	return s.err
}

func (s *sink) ConsumeLogs(_ context.Context, r *collogspb.ExportLogsServiceRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, r)
	return s.err
}

func (s *sink) ConsumeMetrics(_ context.Context, r *colmetricspb.ExportMetricsServiceRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metrics = append(s.metrics, r)
	return s.err
}

func testCfg() config.RUMConfig { return config.Default().Server.RUM }

func newTest(t *testing.T, cfg config.RUMConfig, origins ...string) (*Handler, *sink) {
	t.Helper()
	s := &sink{}
	h := New(fakeAuth{auth.BrowserToken{ID: 7, Service: "shop-web", Origins: origins}}, s, cfg,
		func(r *http.Request) string { return r.Header.Get("X-Test-IP") }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return h, s
}

func post(h http.Handler, origin, body string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(body))
	r.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	r.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func beacon(events ...map[string]any) string {
	now := float64(time.Now().UnixMilli())
	for _, e := range events {
		if _, ok := e["ts"]; !ok {
			e["ts"] = now - 1000
		}
	}
	b, _ := json.Marshal(map[string]any{"key": goodKey, "sent_at": now, "session": "0123456789abcdef", "events": events})
	return string(b)
}

func attr(kvs []*commonpb.KeyValue, k string) string {
	for _, kv := range kvs {
		if kv.Key == k {
			switch v := kv.Value.Value.(type) {
			case *commonpb.AnyValue_StringValue:
				return v.StringValue
			case *commonpb.AnyValue_IntValue:
				return fmt.Sprint(v.IntValue)
			}
		}
	}
	return ""
}

func TestConvertAll(t *testing.T) {
	h, s := newTest(t, testCfg())
	body := beacon(
		map[string]any{
			"t": "page", "trace": trace, "span": page, "route": "/products/12345?ref=mail", "nav": "navigate",
			"dur": 1234.5, "ttfb": 120, "dcl": 800, "load": 1234, "errors": 1,
		},
		map[string]any{
			"t": "fetch", "trace": trace, "span": child, "parent": page, "route": "/products/12345",
			"method": "get", "url": "https://api.shop.test/v1/items/550e8400-e29b-41d4-a716-446655440000?token=secret", "status": 503, "dur": 80,
		},
		map[string]any{"t": "fetch", "trace": trace, "span": "1111111111111111", "parent": page, "method": "BREW", "url": "/api/cart", "status": 0, "dur": 5},
		map[string]any{
			"t": "error", "trace": trace, "span": page, "route": "/products/12345", "kind": "TypeError",
			"msg": "x is undefined\u0000", "stack": "at a (app.js:1:2)\nat b (app.js:3:4)", "file": "https://shop.test/app.js?v=3", "line": 10, "col": 4,
		},
		map[string]any{"t": "vitals", "route": "/products/12345", "lcp": 2400, "inp": 180, "cls": 0.12, "fcp": 900},
		map[string]any{"t": "bogus"},
	)
	w := post(h, "https://shop.test", body)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status %d %s", w.Code, w.Body)
	}
	if w.Header().Get("Access-Control-Allow-Origin") != "https://shop.test" || w.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Errorf("CORS headers %v", w.Header())
	}
	var resp struct{ Accepted, Dropped int }
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Accepted != 5 || resp.Dropped != 1 {
		t.Errorf("response %+v", resp)
	}

	if len(s.traces) != 1 || len(s.logs) != 1 || len(s.metrics) != 1 {
		t.Fatalf("sink got %d/%d/%d requests", len(s.traces), len(s.logs), len(s.metrics))
	}
	rs := s.traces[0].ResourceSpans[0]
	if attr(rs.Resource.Attributes, "service.name") != "shop-web" || attr(rs.Resource.Attributes, "telemetry.sdk.name") != SDKName {
		t.Errorf("resource %v", rs.Resource.Attributes)
	}
	spans := rs.ScopeSpans[0].Spans
	if len(spans) != 3 {
		t.Fatalf("%d spans", len(spans))
	}
	pv := spans[0]
	if pv.Name != "/products/:id" || pv.Kind != tracepb.Span_SPAN_KIND_INTERNAL || len(pv.ParentSpanId) != 0 ||
		pv.EndTimeUnixNano-pv.StartTimeUnixNano != uint64(1234.5*1e6) || pv.Status.GetCode() != tracepb.Status_STATUS_CODE_ERROR {
		t.Errorf("page span %+v", pv)
	}
	for k, want := range map[string]string{
		"url.path": "/products/:id", "browser.name": "Chrome", "browser.version": "131", "os.name": "Windows",
		"device.type": "desktop", "session.id": "0123456789abcdef", "browser.ttfb_ms": "120", "browser.navigation.type": "navigate",
	} {
		if got := attr(pv.Attributes, k); got != want {
			t.Errorf("page %s = %q, want %q", k, got, want)
		}
	}
	f := spans[1]
	if f.Name != "GET https://api.shop.test/v1/items/:id" || f.Kind != tracepb.Span_SPAN_KIND_CLIENT ||
		attr(f.Attributes, "server.address") != "api.shop.test" || attr(f.Attributes, "http.response.status_code") != "503" {
		t.Errorf("fetch span %s %v", f.Name, f.Attributes)
	}
	if strings.Contains(attr(f.Attributes, "url.full"), "secret") {
		t.Error("query string kept")
	}
	if spans[2].Name != "HTTP /api/cart" || spans[2].Status.GetCode() != tracepb.Status_STATUS_CODE_ERROR {
		t.Errorf("network error span %s %v", spans[2].Name, spans[2].Status)
	}

	lr := s.logs[0].ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	if lr.Body.GetStringValue() != "TypeError: x is undefined" || lr.SeverityText != "ERROR" || len(lr.TraceId) != 16 {
		t.Errorf("log %v", lr)
	}
	if attr(lr.Attributes, "code.filepath") != "https://shop.test/app.js" || attr(lr.Attributes, "code.lineno") != "10" ||
		!strings.Contains(attr(lr.Attributes, "exception.stacktrace"), "\n") {
		t.Errorf("log attrs %v", lr.Attributes)
	}

	names := map[string]float64{}
	for _, m := range s.metrics[0].ResourceMetrics[0].ScopeMetrics[0].Metrics {
		p := m.GetGauge().DataPoints[0]
		names[m.Name] = p.GetAsDouble()
		if attr(p.Attributes, "route") != "/products/:id" {
			t.Errorf("%s route %v", m.Name, p.Attributes)
		}
	}
	if names[MetricLCP] != 2400 || names[MetricINP] != 180 || names[MetricCLS] != 0.12 || names[MetricFCP] != 900 || names[MetricTTFB] != 120 {
		t.Errorf("vitals %v", names)
	}
	if st := h.Stats(); st.Beacons != 1 || st.Events != 5 || st.Dropped != 1 {
		t.Errorf("stats %+v", st)
	}
}

func TestValidationAndClamping(t *testing.T) {
	h, s := newTest(t, testCfg())
	now := float64(time.Now().UnixMilli())
	long := strings.Repeat("é", 5000)
	body := beacon(
		// invalid ids
		map[string]any{"t": "page", "trace": "XYZ", "span": page},
		map[string]any{"t": "page", "trace": strings.Repeat("0", 32), "span": page},
		// fetch without a parent would become a root span (a page load)
		map[string]any{"t": "fetch", "trace": trace, "span": child},
		// too old and in the future (client clock)
		map[string]any{"t": "error", "ts": now - 2*3600*1000, "msg": "old"},
		map[string]any{"t": "error", "ts": now + 3600*1000, "msg": "future"},
		// clamped
		map[string]any{"t": "page", "trace": trace, "span": page, "dur": 1e12, "errors": -5, "nav": "<script>"},
		map[string]any{"t": "error", "kind": long, "msg": long, "stack": long + long, "line": -1},
		map[string]any{"t": "vitals", "lcp": 1e9, "cls": -1},
	)
	w := post(h, "", body)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status %d", w.Code)
	}
	var resp struct{ Accepted, Dropped int }
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Accepted != 3 || resp.Dropped != 5 {
		t.Errorf("response %+v", resp)
	}
	sp := s.traces[0].ResourceSpans[0].ScopeSpans[0].Spans[0]
	if d := sp.EndTimeUnixNano - sp.StartTimeUnixNano; d != uint64(maxDurMs)*1e6 {
		t.Errorf("duration not clamped: %d", d)
	}
	if attr(sp.Attributes, "browser.navigation.type") != "navigate" || sp.Status != nil {
		t.Errorf("page attrs %v status %v", sp.Attributes, sp.Status)
	}
	lr := s.logs[0].ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	if len(attr(lr.Attributes, "exception.message")) > maxMessageLen || len(attr(lr.Attributes, "exception.type")) > maxTypeLen ||
		len(attr(lr.Attributes, "exception.stacktrace")) > maxStackLen || attr(lr.Attributes, "code.lineno") != "" {
		t.Errorf("error fields not clamped")
	}
	for _, m := range s.metrics[0].ResourceMetrics[0].ScopeMetrics[0].Metrics {
		v := m.GetGauge().DataPoints[0].GetAsDouble()
		if (m.Name == MetricLCP && v != maxVitalMs) || (m.Name == MetricCLS && v != 0) {
			t.Errorf("%s = %v", m.Name, v)
		}
	}
}

func TestClockSkew(t *testing.T) {
	h, s := newTest(t, testCfg())
	// The client's clock is two hours behind: its timestamps are shifted.
	skew := 2 * time.Hour
	client := time.Now().Add(-skew)
	b, _ := json.Marshal(map[string]any{"key": goodKey, "sent_at": client.UnixMilli(), "events": []map[string]any{
		{"t": "page", "ts": client.Add(-time.Second).UnixMilli(), "trace": trace, "span": page},
	}})
	if w := post(h, "", string(b)); w.Code != http.StatusAccepted {
		t.Fatal(w.Code)
	}
	start := time.Unix(0, int64(s.traces[0].ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano))
	if d := time.Since(start); d < 500*time.Millisecond || d > 5*time.Second {
		t.Errorf("start not corrected: %v ago", d)
	}
}

func TestAuthOriginAndCORS(t *testing.T) {
	h, _ := newTest(t, testCfg(), "https://shop.test")
	body := beacon(map[string]any{"t": "error", "msg": "x"})

	if w := post(h, "https://shop.test", strings.Replace(body, goodKey, "nexb_bad", 1)); w.Code != http.StatusUnauthorized {
		t.Errorf("bad key: %d", w.Code)
	}
	if w := post(h, "https://shop.test", strings.Replace(body, goodKey, "nexi_ingest", 1)); w.Code != http.StatusUnauthorized {
		t.Errorf("ingest key: %d", w.Code)
	}
	w := post(h, "https://evil.test", body)
	if w.Code != http.StatusForbidden || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("foreign origin: %d %v", w.Code, w.Header())
	}
	if w := post(h, "", body); w.Code != http.StatusForbidden {
		t.Errorf("missing origin with an allowlist: %d", w.Code)
	}
	if w := post(h, "https://shop.test", body); w.Code != http.StatusAccepted {
		t.Errorf("allowed origin: %d %s", w.Code, w.Body)
	}
	// Key in the query string instead of the body.
	r := httptest.NewRequest(http.MethodPost, Path+"?key="+goodKey, strings.NewReader(`{"events":[{"t":"error","msg":"q"}]}`))
	r.Header.Set("Origin", "https://shop.test")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusAccepted {
		t.Errorf("query key: %d %s", rec.Code, rec.Body)
	}

	// Preflight.
	r = httptest.NewRequest(http.MethodOptions, Path, nil)
	r.Header.Set("Origin", "https://shop.test")
	r.Header.Set("Access-Control-Request-Method", "POST")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "https://shop.test" ||
		rec.Header().Get("Access-Control-Allow-Methods") != "POST" || rec.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Errorf("preflight %d %v", rec.Code, rec.Header())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, Path, nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", rec.Code)
	}
}

func TestBodyLimits(t *testing.T) {
	cfg := testCfg()
	cfg.MaxBodyBytes = 1024
	h, _ := newTest(t, cfg)
	if w := post(h, "", `{"key":"`+goodKey+`","pad":"`+strings.Repeat("x", 2000)+`"}`); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("large body: %d", w.Code)
	}
	if w := post(h, "", `not json`); w.Code != http.StatusBadRequest {
		t.Errorf("bad json: %d", w.Code)
	}
	if w := post(h, "", `{"key":"`+goodKey+`","events":[{"t":"page","dur":"slow"}]}`); w.Code != http.StatusBadRequest {
		t.Errorf("wrong types: %d", w.Code)
	}

	h, s := newTest(t, testCfg())
	events := make([]map[string]any, MaxEvents+20)
	for i := range events {
		events[i] = map[string]any{"t": "error", "msg": "e"}
	}
	w := post(h, "", beacon(events...))
	var resp struct{ Accepted, Dropped int }
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Accepted != MaxEvents || resp.Dropped != 20 || len(s.logs[0].ResourceLogs[0].ScopeLogs[0].LogRecords) != MaxEvents {
		t.Errorf("event cap: %+v", resp)
	}
}

func TestRateLimits(t *testing.T) {
	cfg := testCfg()
	cfg.IPRequestsPerMinute = 1 // burst 10
	h, _ := newTest(t, cfg)
	body := beacon(map[string]any{"t": "error", "msg": "x"})
	codes := map[int]int{}
	for range 15 {
		codes[post(h, "", body, "X-Test-IP", "198.51.100.1").Code]++
	}
	if codes[http.StatusAccepted] != 10 || codes[http.StatusTooManyRequests] != 5 {
		t.Errorf("per-IP: %v", codes)
	}
	if w := post(h, "", body, "X-Test-IP", "198.51.100.2"); w.Code != http.StatusAccepted {
		t.Errorf("other IP limited: %d", w.Code)
	}

	cfg = testCfg()
	cfg.TokenRequestsPerMinute = 1
	h, _ = newTest(t, cfg)
	codes = map[int]int{}
	for i := range 15 {
		codes[post(h, "", body, "X-Test-IP", fmt.Sprintf("203.0.113.%d", i)).Code]++
	}
	if codes[http.StatusAccepted] != 10 || codes[http.StatusTooManyRequests] != 5 {
		t.Errorf("per-token: %v", codes)
	}
}

func TestBucketsBounded(t *testing.T) {
	b := newBuckets(60, 3)
	now := time.Now()
	for i := range 3 {
		if !b.allow(fmt.Sprint(i), now) {
			t.Fatal("refused")
		}
	}
	if b.allow("new", now) {
		t.Error("table full of active keys should refuse new keys")
	}
	// Once the earlier buckets have refilled they are pruned.
	if !b.allow("new", now.Add(time.Minute)) {
		t.Error("idle buckets not pruned")
	}
}

func TestSinkBusy(t *testing.T) {
	h, s := newTest(t, testCfg())
	s.err = otlprecv.ErrBusy
	if w := post(h, "", beacon(map[string]any{"t": "error", "msg": "x"})); w.Code != http.StatusTooManyRequests {
		t.Errorf("busy: %d", w.Code)
	}
	s.err = fmt.Errorf("disk on fire")
	if w := post(h, "", beacon(map[string]any{"t": "error", "msg": "x"})); w.Code != http.StatusInternalServerError {
		t.Errorf("error: %d", w.Code)
	}
}

func TestRouteCap(t *testing.T) {
	cfg := testCfg()
	cfg.MaxRoutes = 2
	h, s := newTest(t, cfg)
	var events []map[string]any
	for _, r := range []string{"/a", "/b", "/c", "/a", "/d"} {
		events = append(events, map[string]any{"t": "page", "trace": trace, "span": page, "route": r})
	}
	post(h, "", beacon(events...))
	var got []string
	for _, sp := range s.traces[0].ResourceSpans[0].ScopeSpans[0].Spans {
		got = append(got, sp.Name)
	}
	if strings.Join(got, ",") != "/a,/b,/(other),/a,/(other)" {
		t.Errorf("routes %v", got)
	}
}

func TestNormalizeRoute(t *testing.T) {
	for in, want := range map[string]string{
		"":                                   "/",
		"/":                                  "/",
		"/products/12345":                    "/products/:id",
		"/products/12345/reviews?page=2#top": "/products/:id/reviews",
		"/u/550e8400-e29b-41d4-a716-446655440000": "/u/:id",
		"/c/deadbeef0123":                         "/c/:id",
		"/users/jane@example.com/settings":        "/users/:id/settings",
		"/blog/how-to-ship-faster":                "/blog/how-to-ship-faster",
		"/v2/api":                                 "/v2/api",
		"/t/" + strings.Repeat("a", 50):           "/t/:id",
		"/s/abc123def456ghi789":                   "/s/:id",
		"https://shop.test/a/1":                   "/a/:id",
		"//x//y":                                  "/x/y",
		"/:id/1":                                  "/:id/:id",
	} {
		if got := NormalizeRoute(in); got != want {
			t.Errorf("NormalizeRoute(%q) = %q, want %q", in, got, want)
		}
	}
	deep := strings.Repeat("/a", 40)
	if got := NormalizeRoute(deep); strings.Count(got, "/") != maxSegments+1 {
		t.Errorf("deep route %q", got)
	}
}

func TestParseUA(t *testing.T) {
	for ua, want := range map[string]agent{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36 Edg/131.0.0.0":           {"Edge", "131", "Windows", "desktop"},
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15":                   {"Safari", "18", "macOS", "desktop"},
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1": {"Safari", "18", "iOS", "mobile"},
		"Mozilla/5.0 (X11; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0":                                                                  {"Firefox", "133", "Linux", "desktop"},
		"Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36":                   {"Chrome", "131", "Android", "mobile"},
		"Mozilla/5.0 (Linux; Android 13; SM-X700) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/26.0 Chrome/122.0.0.0 Safari/537.36":      {"Samsung Internet", "26", "Android", "tablet"},
		"Mozilla/5.0 (iPad; CPU OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/131.0 Mobile/15E148 Safari/604.1":           {"Chrome", "131", "iOS", "tablet"},
		"Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36 OPR/115.0":                {"Opera", "115", "ChromeOS", "desktop"},
		"Mozilla/5.0 (Windows NT 6.1; Trident/7.0; rv:11.0) like Gecko":                                                                           {"IE", "", "Windows", "desktop"},
		"curl/8.0": {"Other", "", "Other", "desktop"},
	} {
		if got := parseUA(ua); got != want {
			t.Errorf("parseUA(%q) = %+v, want %+v", ua, got, want)
		}
	}
}

func TestClampStr(t *testing.T) {
	if got := clampStr("a\x00b\nc\td\x1b", 100, false); got != "ab c d" {
		t.Errorf("single line %q", got)
	}
	if got := clampStr("a\nb", 100, true); got != "a\nb" {
		t.Errorf("multiline %q", got)
	}
	if got := clampStr("ééé", 3, false); got != "é" {
		t.Errorf("rune boundary %q", got)
	}
	if got := clampStr("\xff", 10, false); got != "\uFFFD" {
		t.Errorf("invalid utf-8 %q", got)
	}
}

func TestHostCap(t *testing.T) {
	h, s := newTest(t, testCfg())
	var events []map[string]any
	for i := range MaxHosts + 5 {
		events = append(events, map[string]any{"t": "fetch", "trace": trace, "span": child, "parent": page, "url": fmt.Sprintf("https://h%d.test/x", i), "status": 200})
	}
	post(h, "", beacon(events...))
	with := 0
	for _, sp := range s.traces[0].ResourceSpans[0].ScopeSpans[0].Spans {
		if attr(sp.Attributes, "server.address") != "" {
			with++
		}
	}
	if with != MaxHosts {
		t.Errorf("%d spans with server.address, want %d", with, MaxHosts)
	}
}
