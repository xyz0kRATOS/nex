package ingest

import (
	"context"
	"strconv"
	"testing"
	"time"

	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/xyz0kRATOS/nex/internal/otlpx"
	"github.com/xyz0kRATOS/nex/internal/server/quota"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

// benchMetricsReq is 200 gauge points over 20 series (10 points each).
func benchMetricsReq() *colmetricspb.ExportMetricsServiceRequest {
	now := uint64(time.Now().UnixNano())
	var ms []*metricspb.Metric
	for s := range 20 {
		var pts []*metricspb.NumberDataPoint
		for i := range 10 {
			pts = append(pts, &metricspb.NumberDataPoint{
				TimeUnixNano: now + uint64(i)*uint64(time.Millisecond),
				Attributes:   []*commonpb.KeyValue{otlpx.Str("cpu", strconv.Itoa(s)), otlpx.Str("state", "user")},
				Value:        &metricspb.NumberDataPoint_AsDouble{AsDouble: float64(i)},
			})
		}
		ms = append(ms, &metricspb.Metric{Name: "system.cpu.time", Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: pts}}})
	}
	return &colmetricspb.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{
		Resource: rsrc("checkout"), ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: ms}},
	}}}
}

// benchTracesReq is 200 spans: 50 traces of a server span with 3 children.
func benchTracesReq(seed int) *coltracepb.ExportTraceServiceRequest {
	now := uint64(time.Now().UnixNano())
	var spans []*tracepb.Span
	for t := range 50 {
		tid := id(byte(t), 16)
		tid[0], tid[1] = byte(seed), byte(seed>>8)
		root := id(1, 8)
		spans = append(spans, &tracepb.Span{
			TraceId: tid, SpanId: root, Name: "GET /pay", Kind: tracepb.Span_SPAN_KIND_SERVER,
			StartTimeUnixNano: now, EndTimeUnixNano: now + 5e6,
			Attributes: []*commonpb.KeyValue{otlpx.Str("http.route", "/pay"), otlpx.Int("http.response.status_code", 200)},
		})
		for c := range 3 {
			spans = append(spans, &tracepb.Span{
				TraceId: tid, SpanId: id(byte(2+c), 8), ParentSpanId: root, Name: "SELECT",
				Kind: tracepb.Span_SPAN_KIND_CLIENT, StartTimeUnixNano: now + 1e6, EndTimeUnixNano: now + 2e6,
				Attributes: []*commonpb.KeyValue{otlpx.Str("db.system", "postgresql"), otlpx.Str("db.name", "pay")},
			})
		}
	}
	return &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource: rsrc("checkout"), ScopeSpans: []*tracepb.ScopeSpans{{Spans: spans}},
	}}}
}

func BenchmarkConsumeMetrics(b *testing.B) {
	s, in, _, stop := setup(b)
	defer s.Close()
	defer stop()
	ctx := context.Background()
	req := benchMetricsReq()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := in.ConsumeMetrics(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkConsumeTraces(b *testing.B) {
	s, in, _, stop := setup(b)
	defer s.Close()
	defer stop()
	ctx := context.Background()
	req := benchTracesReq(0)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := in.ConsumeTraces(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}

// withLimits applies the default caps and a (non-binding) per-token quota,
// as nex-server does, and returns a context carrying the token.
func withLimits(s *sqlite.Store, in *Ingester) context.Context {
	s.SetLimits(store.Limits{MaxResources: 10_000, MaxSeries: 100_000, MaxSeriesPerMetric: 20_000, ActiveWindow: time.Hour})
	in.Attrs = AttrLimits{MaxAttributes: 128, MaxValueBytes: 4096}
	var r quota.Rates
	r[quota.Logs], r[quota.Spans], r[quota.Points], r[quota.Bytes] = 1e12, 1e12, 1e12, 1e15
	in.Quota = quota.New(r, time.Second)
	return quota.WithToken(context.Background(), quota.Token{ID: 1, Name: "bench"})
}

func BenchmarkConsumeMetricsLimited(b *testing.B) {
	s, in, _, stop := setup(b)
	defer s.Close()
	defer stop()
	ctx := withLimits(s, in)
	req := benchMetricsReq()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := in.ConsumeMetrics(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkConsumeTracesLimited(b *testing.B) {
	s, in, _, stop := setup(b)
	defer s.Close()
	defer stop()
	ctx := withLimits(s, in)
	req := benchTracesReq(0)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := in.ConsumeTraces(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkConsumeTracesSampled: head sampling at 10% (aggregated, mostly not stored).
func BenchmarkConsumeTracesSampled(b *testing.B) {
	s, in, _, stop := setup(b)
	defer s.Close()
	defer stop()
	in.Sampling = Sampling{Enabled: true, Probability: 0.1, KeepErrors: true}
	req := benchTracesReq(0)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := in.ConsumeTraces(context.Background(), req); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSeriesCardinalityFlood: every point is a new series past the cap.
func BenchmarkSeriesCardinalityFlood(b *testing.B) {
	s, in, _, stop := setup(b)
	defer s.Close()
	defer stop()
	s.SetLimits(store.Limits{MaxSeries: 10, ActiveWindow: time.Hour})
	ctx := context.Background()
	now := uint64(time.Now().UnixNano())
	req := benchMetricsReq()
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		for j, m := range req.ResourceMetrics[0].ScopeMetrics[0].Metrics {
			for k, p := range m.GetGauge().DataPoints {
				p.Attributes[0] = otlpx.Str("cpu", strconv.Itoa(i*1000+j*10+k))
				p.TimeUnixNano = now
			}
		}
		if err := in.ConsumeMetrics(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}
