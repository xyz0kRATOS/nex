package rum

import (
	"encoding/hex"
	"fmt"
	"strings"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// SDKName marks browser data (resource attribute telemetry.sdk.name), which
// is how the dashboard finds browser services.
const SDKName = "nex-rum"

// Metric names for Core Web Vitals and other page timings. Values are
// milliseconds, except CLS (unitless).
const (
	MetricLCP  = "browser.web_vital.lcp"
	MetricINP  = "browser.web_vital.inp"
	MetricCLS  = "browser.web_vital.cls"
	MetricFCP  = "browser.web_vital.fcp"
	MetricTTFB = "browser.web_vital.ttfb"
)

// Span kinds (OTLP).
const (
	kindInternal = tracepb.Span_SPAN_KIND_INTERNAL
	kindClient   = tracepb.Span_SPAN_KIND_CLIENT
)

// batch is a beacon converted to OTLP requests.
type batch struct {
	traces  *coltracepb.ExportTraceServiceRequest
	logs    *collogspb.ExportLogsServiceRequest
	metrics *colmetricspb.ExportMetricsServiceRequest
	kept    int // events converted
	dropped int // events rejected by validation
}

// converter turns validated beacon events into OTLP data for one service.
type converter struct {
	service string
	session string
	agent   agent
	route   func(string) string // normalizes and caps a route
	host    func(string) bool   // whether a fetch host may name a service map node
	offset  float64             // server clock - client clock, ms
	sentAt  float64             // client clock, ms
	nowMs   float64

	spans  []*tracepb.Span
	logs   []*logspb.LogRecord
	points map[string][]*metricspb.NumberDataPoint
	drop   int
}

// maxClientAge is how old (by the client's clock) an event may be when sent.
const maxClientAge = 60 * 60 * 1000.0

// ts maps an event's client timestamp to server unix nanos; ok is false for
// events too old or in the future relative to their own beacon.
func (c *converter) ts(clientMs float64) (uint64, bool) {
	if clientMs == 0 {
		clientMs = c.sentAt
	}
	if clientMs > c.sentAt+60_000 || clientMs < c.sentAt-maxClientAge || clientMs <= 0 {
		return 0, false
	}
	ms := clientMs + c.offset
	if ms <= 0 || ms > c.nowMs+60_000 {
		return 0, false
	}
	return uint64(ms * 1e6), true
}

func (c *converter) common(route string) []*commonpb.KeyValue {
	kv := []*commonpb.KeyValue{
		str("url.path", route),
		str("browser.name", c.agent.Browser),
		str("os.name", c.agent.OS),
		str("device.type", c.agent.Device),
	}
	if c.agent.Version != "" {
		kv = append(kv, str("browser.version", c.agent.Version))
	}
	if c.session != "" {
		kv = append(kv, str("session.id", c.session))
	}
	return kv
}

func (c *converter) add(e *event) {
	switch e.Type {
	case "page":
		c.page(e)
	case "fetch":
		c.fetch(e)
	case "error":
		c.error(e)
	case "vitals":
		c.vitals(e)
	default:
		c.drop++
	}
}

func (c *converter) page(e *event) {
	start, ok := c.ts(e.TS)
	if !ok || !validHex(e.Trace, 32) || !validHex(e.Span, 16) {
		c.drop++
		return
	}
	route := c.route(e.Route)
	dur := clampNum(e.Dur, 0, maxDurMs)
	errs := int64(clampNum(e.Errors, 0, 1000))
	attrs := append(c.common(route),
		str("browser.navigation.type", normalizeNav(e.Nav)),
		num("browser.ttfb_ms", clampNum(e.TTFB, 0, maxDurMs)),
		num("browser.dom_content_loaded_ms", clampNum(e.DCL, 0, maxDurMs)),
		num("browser.load_ms", clampNum(e.Load, 0, maxDurMs)),
		integer("browser.js_errors", errs),
	)
	sp := &tracepb.Span{
		TraceId: mustHex(e.Trace), SpanId: mustHex(e.Span), Name: route, Kind: kindInternal,
		StartTimeUnixNano: start, EndTimeUnixNano: start + uint64(dur*1e6), Attributes: attrs,
	}
	if errs > 0 {
		sp.Status = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: fmt.Sprintf("%d JavaScript error(s) during the page load", errs)}
	}
	c.spans = append(c.spans, sp)
	if e.TTFB > 0 && e.Nav != "route_change" {
		c.point(MetricTTFB, route, start, clampNum(e.TTFB, 0, maxVitalMs))
	}
}

func (c *converter) fetch(e *event) {
	start, ok := c.ts(e.TS)
	// A fetch must belong to a page view: without a parent it would be a
	// root span and count as a page load.
	if !ok || !validHex(e.Trace, 32) || !validHex(e.Span, 16) || !validHex(e.Parent, 16) {
		c.drop++
		return
	}
	method := normalizeMethod(e.Method)
	u, host := normalizeFetchURL(e.URL)
	status := int64(clampNum(e.Status, 0, 999))
	attrs := []*commonpb.KeyValue{
		str("http.request.method", method),
		str("url.full", u),
		str("browser.route", c.route(e.Route)),
	}
	// server.address names the callee on the service map when it isn't
	// instrumented, so only a capped number of hosts per token get one.
	if host = clampStr(host, 100, false); host != "" && (c.host == nil || c.host(host)) {
		attrs = append(attrs, str("server.address", host))
	}
	if status > 0 {
		attrs = append(attrs, integer("http.response.status_code", status))
	}
	if c.session != "" {
		attrs = append(attrs, str("session.id", c.session))
	}
	dur := clampNum(e.Dur, 0, maxDurMs)
	sp := &tracepb.Span{
		TraceId: mustHex(e.Trace), SpanId: mustHex(e.Span), ParentSpanId: mustHex(e.Parent),
		Name: method + " " + u, Kind: kindClient,
		StartTimeUnixNano: start, EndTimeUnixNano: start + uint64(dur*1e6), Attributes: attrs,
	}
	if status == 0 {
		sp.Status = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "network error or request blocked"}
	}
	c.spans = append(c.spans, sp)
}

func (c *converter) error(e *event) {
	ts, ok := c.ts(e.TS)
	if !ok {
		c.drop++
		return
	}
	kind := clampStr(e.Kind, maxTypeLen, false)
	msg := clampStr(e.Msg, maxMessageLen, false)
	body := msg
	switch {
	case kind != "" && msg != "":
		body = kind + ": " + msg
	case kind != "":
		body = kind
	case msg == "":
		body = "Unknown error"
	}
	route := c.route(e.Route)
	attrs := append(c.common(route), str("exception.message", msg))
	if kind != "" {
		attrs = append(attrs, str("exception.type", kind))
	}
	if st := clampStr(e.Stack, maxStackLen, true); st != "" {
		attrs = append(attrs, str("exception.stacktrace", st))
	}
	if f := clampStr(e.File, maxFileLen, false); f != "" {
		if i := strings.IndexAny(f, "?#"); i >= 0 {
			f = f[:i]
		}
		attrs = append(attrs, str("code.filepath", f))
	}
	if l := int64(clampNum(e.Line, 0, 1e7)); l > 0 {
		attrs = append(attrs, integer("code.lineno", l))
	}
	if col := int64(clampNum(e.Col, 0, 1e7)); col > 0 {
		attrs = append(attrs, integer("code.column", col))
	}
	lr := &logspb.LogRecord{
		TimeUnixNano: ts, ObservedTimeUnixNano: uint64(c.nowMs * 1e6),
		SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, SeverityText: "ERROR",
		Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: body}}, Attributes: attrs,
	}
	if validHex(e.Trace, 32) && validHex(e.Span, 16) {
		lr.TraceId, lr.SpanId = mustHex(e.Trace), mustHex(e.Span)
	}
	c.logs = append(c.logs, lr)
}

func (c *converter) vitals(e *event) {
	ts, ok := c.ts(e.TS)
	if !ok {
		c.drop++
		return
	}
	route := c.route(e.Route)
	for _, v := range []struct {
		name string
		val  *float64
		max  float64
	}{
		{MetricLCP, e.LCP, maxVitalMs},
		{MetricINP, e.INP, maxVitalMs},
		{MetricFCP, e.FCP, maxVitalMs},
		{MetricCLS, e.CLS, maxCLS},
	} {
		if v.val != nil {
			c.point(v.name, route, ts, clampNum(*v.val, 0, v.max))
		}
	}
}

func (c *converter) point(name, route string, ts uint64, v float64) {
	if c.points == nil {
		c.points = map[string][]*metricspb.NumberDataPoint{}
	}
	c.points[name] = append(c.points[name], &metricspb.NumberDataPoint{
		TimeUnixNano: ts, Attributes: []*commonpb.KeyValue{str("route", route)},
		Value: &metricspb.NumberDataPoint_AsDouble{AsDouble: v},
	})
}

// build returns the OTLP requests (nil for signals without data).
func (c *converter) build() batch {
	res := &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
		str("service.name", c.service),
		str("telemetry.sdk.name", SDKName),
		str("telemetry.sdk.language", "webjs"),
	}}
	b := batch{dropped: c.drop}
	if len(c.spans) > 0 {
		b.traces = &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: res, ScopeSpans: []*tracepb.ScopeSpans{{Scope: scope(), Spans: c.spans}},
		}}}
	}
	if len(c.logs) > 0 {
		b.logs = &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
			Resource: res, ScopeLogs: []*logspb.ScopeLogs{{Scope: scope(), LogRecords: c.logs}},
		}}}
	}
	if len(c.points) > 0 {
		var ms []*metricspb.Metric
		for _, name := range []string{MetricTTFB, MetricFCP, MetricLCP, MetricINP, MetricCLS} {
			pts := c.points[name]
			if len(pts) == 0 {
				continue
			}
			unit := "ms"
			if name == MetricCLS {
				unit = "1"
			}
			ms = append(ms, &metricspb.Metric{Name: name, Unit: unit, Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: pts}}})
		}
		b.metrics = &colmetricspb.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{
			Resource: res, ScopeMetrics: []*metricspb.ScopeMetrics{{Scope: scope(), Metrics: ms}},
		}}}
	}
	return b
}

func scope() *commonpb.InstrumentationScope {
	return &commonpb.InstrumentationScope{Name: SDKName}
}

func str(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

func integer(k string, v int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v}}}
}

func num(k string, v float64) *commonpb.KeyValue {
	// Whole milliseconds are plenty and keep stored attributes short.
	return integer(k, int64(v+0.5))
}

func mustHex(s string) []byte {
	b, _ := hex.DecodeString(s)
	return b
}
