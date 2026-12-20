package ingest

import (
	"context"
	"io"
	"log/slog"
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

	"github.com/xyz0kRATOS/nex/internal/otlpx"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

func rsrc(service string) *resourcepb.Resource {
	return &resourcepb.Resource{Attributes: []*commonpb.KeyValue{otlpx.Str("service.name", service), otlpx.Str("host.name", "h1")}}
}

func setup(t testing.TB) (*sqlite.Store, *Ingester, *Aggregator, func()) {
	t.Helper()
	s, err := sqlite.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := store.NewWriter(s, slog.New(slog.NewTextHandler(io.Discard, nil)))
	w.FlushEvery = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	agg := NewAggregator(s)
	return s, New(s, w, agg), agg, func() { cancel(); <-done }
}

func id(n byte, size int) []byte {
	b := make([]byte, size)
	b[size-1] = n
	return b
}

func TestIngestEndToEnd(t *testing.T) {
	s, in, agg, stopWriter := setup(t)
	defer s.Close()
	ctx := context.Background()
	t0 := time.Now().Add(-2 * time.Minute).Truncate(time.Minute) // minute-aligned: rollup assertions need both points in one minute
	ns := func(d time.Duration) uint64 { return uint64(t0.Add(d).UnixNano()) }
	trace := id(1, 16)

	// checkout (server) -> checkout (client) -> payments (server) -> payments (client to postgres)
	// The payments spans arrive in a separate, earlier request (children finish first).
	err := in.ConsumeTraces(ctx, &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource: rsrc("payments"),
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
			{
				TraceId: trace, SpanId: id(3, 8), ParentSpanId: id(2, 8), Name: "POST /charge", Kind: tracepb.Span_SPAN_KIND_SERVER,
				StartTimeUnixNano: ns(10 * time.Millisecond), EndTimeUnixNano: ns(90 * time.Millisecond),
				Status: &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "card declined"},
			},
			{
				TraceId: trace, SpanId: id(4, 8), ParentSpanId: id(3, 8), Name: "SELECT accounts", Kind: tracepb.Span_SPAN_KIND_CLIENT,
				StartTimeUnixNano: ns(20 * time.Millisecond), EndTimeUnixNano: ns(60 * time.Millisecond),
				Attributes: []*commonpb.KeyValue{otlpx.Str("db.system", "postgresql")},
			},
		}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	err = in.ConsumeTraces(ctx, &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource: rsrc("checkout"),
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
			{
				TraceId: trace, SpanId: id(1, 8), Name: "POST /checkout", Kind: tracepb.Span_SPAN_KIND_SERVER,
				StartTimeUnixNano: ns(0), EndTimeUnixNano: ns(100 * time.Millisecond),
				Attributes: []*commonpb.KeyValue{otlpx.Int("http.response.status_code", 502)},
			},
			{
				TraceId: trace, SpanId: id(2, 8), ParentSpanId: id(1, 8), Name: "POST payments", Kind: tracepb.Span_SPAN_KIND_CLIENT,
				StartTimeUnixNano: ns(5 * time.Millisecond), EndTimeUnixNano: ns(95 * time.Millisecond),
				Status: &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR},
			},
			{TraceId: id(0, 16), SpanId: id(9, 8), Name: "invalid trace id is skipped"},
		}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}

	err = in.ConsumeLogs(ctx, &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		Resource: rsrc("payments"),
		ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{
			{
				TimeUnixNano: ns(50 * time.Millisecond), SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_ERROR,
				Body: otlpx.StrValue("charge 1234 declined for user 42"), TraceId: trace, SpanId: id(3, 8),
			},
			{
				TimeUnixNano: ns(51 * time.Millisecond), SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_ERROR,
				Body: otlpx.StrValue("charge 99 declined for user 7"),
			},
			{TimeUnixNano: ns(52 * time.Millisecond), SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_INFO, Body: otlpx.StrValue("ok")},
			{
				TimeUnixNano: ns(53 * time.Millisecond), SeverityNumber: logspb.SeverityNumber_SEVERITY_NUMBER_ERROR,
				Body:       otlpx.StrValue("container killed: out of memory"),
				Attributes: []*commonpb.KeyValue{otlpx.Str("event.name", "container.oom"), otlpx.Bool("nex.event", true)},
			},
		}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}

	gauge := func(v float64, at time.Duration) *metricspb.Metric {
		return otlpx.Gauge("container.cpu.utilization", "1", ns(at), otlpx.F(v))
	}
	err = in.ConsumeMetrics(ctx, &colmetricspb.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{
		Resource: rsrc("payments"),
		ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{
			gauge(0.5, 0), gauge(0.95, 10*time.Second),
			{Name: "http.server.duration", Unit: "ms", Data: &metricspb.Metric_Histogram{Histogram: &metricspb.Histogram{
				DataPoints: []*metricspb.HistogramDataPoint{{TimeUnixNano: ns(0), Count: 3, Sum: proto64(30), ExplicitBounds: []float64{10, 100}, BucketCounts: []uint64{1, 2, 0}}},
			}}},
		}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	stopWriter()
	if err := agg.Flush(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := in.FlushFingerprints(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.FlushMeta(ctx); err != nil {
		t.Fatal(err)
	}

	q := func(p *sqlite.Partitions, at time.Time, sql string, args []any, dest ...any) {
		t.Helper()
		h, err := p.Acquire(ctx, p.KeyFor(at), false)
		if err != nil || h == nil {
			t.Fatalf("partition missing: %v", err)
		}
		defer h.Release()
		if err := h.DB.QueryRowContext(ctx, sql, args...).Scan(dest...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	var nSpans, spans, errs int
	var root string
	q(s.Spans, t0, "SELECT count(*) FROM spans", nil, &nSpans)
	q(s.Spans, t0, "SELECT spans, errors, root_service FROM traces WHERE trace_id = ?", []any{trace}, &spans, &errs, &root)
	if nSpans != 4 || spans != 4 || errs != 3 || root != "checkout" {
		t.Errorf("spans=%d trace spans=%d errors=%d root=%q (want 4,4,3 [server 502 + 2 error statuses],checkout)", nSpans, spans, errs, root)
	}

	var nLogs, distinctFP, zeroFP int
	q(s.Logs, t0, "SELECT count(*), count(DISTINCT fp) FILTER (WHERE fp <> 0), count(*) FILTER (WHERE fp = 0) FROM logs", nil, &nLogs, &distinctFP, &zeroFP)
	if nLogs != 4 || distinctFP != 2 || zeroFP != 1 {
		t.Errorf("logs=%d distinct error fingerprints=%d unfingerprinted=%d (want 4, 2, 1)", nLogs, distinctFP, zeroFP)
	}
	var fpCount int
	var tmpl string
	if err := s.Meta.QueryRowContext(ctx, "SELECT count, template FROM log_fingerprints WHERE template LIKE 'charge%'").Scan(&fpCount, &tmpl); err != nil || fpCount != 2 {
		t.Errorf("fingerprint count=%d template=%q err=%v", fpCount, tmpl, err)
	}
	var evKind string
	if err := s.Meta.QueryRowContext(ctx, "SELECT kind FROM events").Scan(&evKind); err != nil || evKind != "oom" {
		t.Errorf("event kind=%q err=%v", evKind, err)
	}

	minute := t0.Unix() / 60 * 60
	var calls, redErrs int
	var blob []byte
	q(s.Roll1m, t0, "SELECT calls, errors, sketch FROM service_red WHERE service='checkout' AND operation='POST /checkout' AND ts=?", []any{minute}, &calls, &redErrs, &blob)
	if calls != 1 || redErrs != 1 || sketch.Decode(blob).Quantile(0.5) < 98 {
		t.Errorf("checkout RED calls=%d errors=%d p50=%v", calls, redErrs, sketch.Decode(blob).Quantile(0.5))
	}
	var edgeCalls, edgeErrs int
	q(s.Roll1m, t0, "SELECT calls, errors FROM service_edges WHERE parent='checkout' AND child='payments'", nil, &edgeCalls, &edgeErrs)
	if edgeCalls != 1 || edgeErrs != 1 {
		t.Errorf("checkout->payments edge calls=%d errors=%d", edgeCalls, edgeErrs)
	}
	var dbCalls int
	q(s.Roll1m, t0, "SELECT calls FROM service_edges WHERE parent='payments' AND child='postgresql'", nil, &dbCalls)
	if dbCalls != 1 {
		t.Errorf("payments->postgresql edge (peer fallback) calls=%d", dbCalls)
	}
	var mmax, mlast float64
	var mcount int
	q(s.Roll1m, t0, "SELECT max, last, count FROM metric_rollup LIMIT 1", nil, &mmax, &mlast, &mcount)
	if mmax != 0.95 || mlast != 0.95 || mcount != 2 {
		t.Errorf("metric rollup max=%v last=%v count=%d", mmax, mlast, mcount)
	}
	var nHist int
	q(s.Metrics, t0, "SELECT count(*) FROM hist_points", nil, &nHist)
	if nHist != 1 {
		t.Errorf("hist points = %d", nHist)
	}
	var services int
	_ = s.Meta.QueryRowContext(ctx, "SELECT count(*) FROM services").Scan(&services)
	if services != 2 {
		t.Errorf("services = %d", services)
	}
}

func TestLateDataMerges(t *testing.T) {
	s, _, agg, stop := setup(t)
	defer s.Close()
	stop()
	ctx := context.Background()
	start := time.Now().Add(-time.Hour).UnixNano()
	row := &store.SpanRow{Service: "api", Name: "GET /", Kind: kindServer, Start: start, Dur: 10e6, SpanID: id(1, 8)}
	agg.Span(row, false)
	_ = agg.Flush(ctx, false)
	agg.Span(row, true) // a replayed span for the same minute, after the first flush
	_ = agg.Flush(ctx, false)

	h, _ := s.Roll1m.Acquire(ctx, s.Roll1m.KeyFor(time.Unix(0, start)), false)
	defer h.Release()
	var calls, errs int
	if err := h.DB.QueryRowContext(ctx, "SELECT calls, errors FROM service_red").Scan(&calls, &errs); err != nil || calls != 2 || errs != 1 {
		t.Fatalf("merged calls=%d errors=%d err=%v", calls, errs, err)
	}
}

// Records far in the past or future (or with overflowing timestamps) must be
// dropped: each distinct day would otherwise create a partition file.
func TestOutOfRangeTimestampsDropped(t *testing.T) {
	s, in, _, stop := setup(t)
	defer s.Close()
	defer stop()
	in.Window = Window{Logs: 7 * 24 * time.Hour, Spans: 3 * 24 * time.Hour, Points: 7 * 24 * time.Hour, Future: time.Hour}
	ctx := context.Background()
	now := time.Now()
	ok := uint64(now.Add(-time.Minute).UnixNano())
	bad := []uint64{
		uint64(now.Add(-30 * 24 * time.Hour).UnixNano()), // older than retention
		uint64(now.Add(48 * time.Hour).UnixNano()),       // future
		^uint64(0), // wraps negative as int64
	}

	var logs []*logspb.LogRecord
	var spans []*tracepb.Span
	var pts []*metricspb.NumberDataPoint
	for i, ts := range append([]uint64{ok}, bad...) {
		logs = append(logs, &logspb.LogRecord{TimeUnixNano: ts, Body: otlpx.StrValue("x")})
		spans = append(spans, &tracepb.Span{
			TraceId: id(byte(i+1), 16), SpanId: id(byte(i+1), 8), Name: "op",
			StartTimeUnixNano: ts, EndTimeUnixNano: ts,
		})
		pts = append(pts, &metricspb.NumberDataPoint{TimeUnixNano: ts, Value: &metricspb.NumberDataPoint_AsDouble{AsDouble: 1}})
	}
	if err := in.ConsumeLogs(ctx, &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		Resource: rsrc("api"), ScopeLogs: []*logspb.ScopeLogs{{LogRecords: logs}},
	}}}); err != nil {
		t.Fatal(err)
	}
	if err := in.ConsumeTraces(ctx, &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource: rsrc("api"), ScopeSpans: []*tracepb.ScopeSpans{{Spans: spans}},
	}}}); err != nil {
		t.Fatal(err)
	}
	if err := in.ConsumeMetrics(ctx, &colmetricspb.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{
		Resource: rsrc("api"), ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{{
			Name: "g", Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: pts}},
		}}}},
	}}}); err != nil {
		t.Fatal(err)
	}

	st := in.Stats()
	if st.Logs != 1 || st.Spans != 1 || st.Points != 1 || st.OutOfRange != 9 {
		t.Fatalf("stats = %+v, want one of each kept and 9 dropped", st)
	}
	stop()
	for name, p := range map[string]*sqlite.Partitions{"logs": s.Logs, "spans": s.Spans, "metrics": s.Metrics} {
		if keys := p.All(); len(keys) != 1 {
			t.Errorf("%s partitions = %v, want only today's", name, keys)
		}
	}
}

func proto64(v float64) *float64 { return &v }
