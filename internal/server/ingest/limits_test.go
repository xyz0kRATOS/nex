package ingest

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/xyz0kRATOS/nex/internal/agent/tailsample"
	"github.com/xyz0kRATOS/nex/internal/otlprecv"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
	"github.com/xyz0kRATOS/nex/internal/sampling"
	"github.com/xyz0kRATOS/nex/internal/server/quota"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

func TestSeriesOverflowAndDrop(t *testing.T) {
	s, in, _, stop := setup(t)
	defer s.Close()
	defer stop()
	ctx := context.Background()
	var logBuf strings.Builder
	in.Log = slog.New(slog.NewTextHandler(&logBuf, nil))
	s.SetLimits(store.Limits{MaxSeries: 3, MaxSeriesPerMetric: 2, ActiveWindow: time.Hour})
	now := uint64(time.Now().UnixNano())
	var pts []otlpx.Point
	for i := range 6 {
		pts = append(pts, otlpx.F(float64(i), otlpx.Str("user_id", fmt.Sprint(i))))
	}
	req := &colmetricspb.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{
		Resource: rsrc("api"), ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{
			otlpx.Gauge("requests.by_user", "1", now, pts...),
		}}},
	}}}
	if err := in.ConsumeMetrics(ctx, req); err != nil {
		t.Fatal(err)
	}
	st := in.Stats()
	if st.Points != 6 || st.SeriesOverflow != 4 || st.SeriesDropped != 0 {
		t.Errorf("stats = %+v (want 2 series + 4 points folded into the overflow series)", st)
	}
	if got := strings.Count(logBuf.String(), "metric series cap reached"); got != 1 {
		t.Errorf("warned %d times, want once per minute per metric", got)
	}
	var n int
	_ = s.Meta.QueryRow(`SELECT count(*) FROM metric_series WHERE name = 'requests.by_user' AND labels LIKE '%otel_metric_overflow%'`).Scan(&n)
	if n != 1 {
		t.Errorf("overflow series rows = %d", n)
	}
	// Overflow budget exhausted: points are dropped and counted.
	s.SetLimits(store.Limits{MaxSeries: 1, ActiveWindow: time.Hour})
	for i := range 101 {
		_, _ = s.OverflowSeriesID(ctx, store.Series{Name: fmt.Sprint("filler", i), ResourceID: 99})
	}
	req.ResourceMetrics[0].ScopeMetrics[0].Metrics[0] = otlpx.Gauge("brand.new", "1", now, otlpx.F(1, otlpx.Str("a", "b")))
	if err := in.ConsumeMetrics(ctx, req); err != nil {
		t.Fatal(err)
	}
	if in.Stats().SeriesDropped != 1 {
		t.Errorf("dropped = %d", in.Stats().SeriesDropped)
	}
}

func TestResourceOverflow(t *testing.T) {
	s, in, _, stop := setup(t)
	defer s.Close()
	defer stop()
	ctx := context.Background()
	s.SetLimits(store.Limits{MaxResources: 1, ActiveWindow: time.Hour})
	for i := range 3 {
		r := rsrc("api")
		r.Attributes = append(r.Attributes, otlpx.Str("container.id", fmt.Sprint(i)))
		err := in.ConsumeLogs(ctx, &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
			Resource: r, ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{{TimeUnixNano: uint64(time.Now().UnixNano()), Body: otlpx.StrValue("x")}}}},
		}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := in.Stats().ResourceOverflow; got != 2 {
		t.Errorf("resource overflow = %d", got)
	}
	var n int
	_ = s.Meta.QueryRow(`SELECT count(*) FROM resources`).Scan(&n)
	if n != 2 {
		t.Errorf("resources = %d, want the first one plus api's overflow resource", n)
	}
}

func TestAttributeLimits(t *testing.T) {
	s, in, _, stop := setup(t)
	defer s.Close()
	defer stop()
	in.Attrs = AttrLimits{MaxAttributes: 2, MaxValueBytes: 5}
	m := in.attrMap([]*commonpb.KeyValue{otlpx.Str("a", "héllo world"), otlpx.Str("b", "ok"), otlpx.Str("c", "dropped")})
	if len(m) != 2 || m["a"] != "héll" || m["b"] != "ok" {
		t.Errorf("attrs = %q", m) // "héllo" is 6 bytes: cut before the 2-byte é would split
	}
	st := in.Stats()
	if st.AttrsDropped != 1 || st.AttrsTruncated != 1 {
		t.Errorf("stats = %+v", st)
	}
	if truncateUTF8("abc", 5) != "abc" || truncateUTF8("ééé", 3) != "é" {
		t.Error("truncateUTF8")
	}
}

func TestQuotaRejectsWholeRequest(t *testing.T) {
	s, in, _, stop := setup(t)
	defer s.Close()
	defer stop()
	var r quota.Rates
	r[quota.Logs], r[quota.Spans], r[quota.Points] = 5, 5, 5
	in.Quota = quota.New(r, time.Second)
	ctx := quota.WithToken(context.Background(), quota.Token{ID: 1})
	now := uint64(time.Now().UnixNano())
	logs := &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{Resource: rsrc("a"), ScopeLogs: []*logspb.ScopeLogs{{
		LogRecords: []*logspb.LogRecord{{TimeUnixNano: now, Body: otlpx.StrValue("x")}, {TimeUnixNano: now, Body: otlpx.StrValue("y")}},
	}}}}}
	for range 3 { // 6 records: the third request is admitted into debt
		if err := in.ConsumeLogs(ctx, logs); err != nil {
			t.Fatal(err)
		}
	}
	if err := in.ConsumeLogs(ctx, logs); !errors.Is(err, otlprecv.ErrBusy) {
		t.Fatalf("over quota: %v", err)
	}
	if in.Stats().Logs != 6 {
		t.Errorf("logs = %d: a rejected request must not be partially stored", in.Stats().Logs)
	}
	spans := benchTracesReq(1) // 200 spans
	if err := in.ConsumeTraces(ctx, spans); err != nil {
		t.Fatal(err)
	}
	if err := in.ConsumeTraces(ctx, spans); !errors.Is(err, otlprecv.ErrBusy) {
		t.Fatalf("spans over quota: %v", err)
	}
	m := benchMetricsReq()
	if err := in.ConsumeMetrics(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := in.ConsumeMetrics(ctx, m); !errors.Is(err, otlprecv.ErrBusy) {
		t.Fatalf("points over quota: %v", err)
	}
}

// ---------------------------------------------------- RED accuracy ---

// redWorkload is 300 traces of checkout -> payments -> postgres. Every
// tenth fails in payments; every 25th is slow.
func redWorkload(t0 time.Time) []*coltracepb.ExportTraceServiceRequest {
	ns := func(d time.Duration) uint64 { return uint64(t0.Add(d).UnixNano()) }
	var reqs []*coltracepb.ExportTraceServiceRequest
	for i := range 300 {
		tid := make([]byte, 16)
		binary.BigEndian.PutUint64(tid[8:], uint64(i+1)*0x9e3779b97f4a7c15)
		sid := func(n byte) []byte { b := make([]byte, 8); b[0], b[7] = byte(i), n; b[6] = byte(i >> 8); return b }
		dur := 20 * time.Millisecond
		if i%25 == 0 {
			dur = 1500 * time.Millisecond
		}
		at := time.Duration(i) * 100 * time.Millisecond
		var payStatus *tracepb.Status
		httpCode := int64(200)
		if i%10 == 3 {
			payStatus = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "declined"}
			httpCode = 502
		}
		reqs = append(reqs,
			&coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
				Resource: rsrc("payments"), ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
					{
						TraceId: tid, SpanId: sid(3), ParentSpanId: sid(2), Name: "POST /charge", Kind: tracepb.Span_SPAN_KIND_SERVER,
						StartTimeUnixNano: ns(at + time.Millisecond), EndTimeUnixNano: ns(at + dur - time.Millisecond), Status: payStatus,
					},
					{
						TraceId: tid, SpanId: sid(4), ParentSpanId: sid(3), Name: "SELECT", Kind: tracepb.Span_SPAN_KIND_CLIENT,
						StartTimeUnixNano: ns(at + 2*time.Millisecond), EndTimeUnixNano: ns(at + 5*time.Millisecond),
						Attributes: []*commonpb.KeyValue{otlpx.Str("db.system", "postgresql"), otlpx.Str("db.statement", "SELECT 1")},
					},
				}}},
			}}},
			&coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
				Resource: rsrc("checkout"), ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
					{
						TraceId: tid, SpanId: sid(1), Name: "POST /checkout", Kind: tracepb.Span_SPAN_KIND_SERVER,
						StartTimeUnixNano: ns(at), EndTimeUnixNano: ns(at + dur),
						Attributes: []*commonpb.KeyValue{otlpx.Int("http.response.status_code", httpCode)},
					},
					{
						TraceId: tid, SpanId: sid(2), ParentSpanId: sid(1), Name: "POST payments", Kind: tracepb.Span_SPAN_KIND_CLIENT,
						StartTimeUnixNano: ns(at), EndTimeUnixNano: ns(at + dur), Status: payStatus,
					},
				}}},
			}}},
		)
	}
	return reqs
}

type redTotals struct {
	red, edges map[string][3]float64 // key -> calls, errors, dur_sum
	stored     int
}

func collectRED(t *testing.T, s *sqlite.Store, at time.Time) redTotals {
	t.Helper()
	ctx := context.Background()
	out := redTotals{red: map[string][3]float64{}, edges: map[string][3]float64{}}
	read := func(sql string, into map[string][3]float64) {
		h, err := s.Roll1m.Acquire(ctx, s.Roll1m.KeyFor(at), false)
		if err != nil || h == nil {
			t.Fatalf("rollup partition: %v", err)
		}
		defer h.Release()
		rows, err := h.DB.QueryContext(ctx, sql)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var a, b string
			var v [3]float64
			if err := rows.Scan(&a, &b, &v[0], &v[1], &v[2]); err != nil {
				t.Fatal(err)
			}
			v[2] = float64(int64(v[2]*1000+0.5)) / 1000 // float sums: compare to the microsecond
			into[a+"|"+b] = v
		}
	}
	read("SELECT service, operation, sum(calls), sum(errors), sum(dur_sum) FROM service_red GROUP BY 1, 2", out.red)
	read("SELECT parent, child, sum(calls), sum(errors), sum(dur_sum) FROM service_edges GROUP BY 1, 2", out.edges)
	h, _ := s.Spans.Acquire(ctx, s.Spans.KeyFor(at), false)
	if h != nil {
		_ = h.DB.QueryRowContext(ctx, "SELECT count(*) FROM spans").Scan(&out.stored)
		h.Release()
	}
	return out
}

func runRED(t *testing.T, t0 time.Time, mode string) redTotals {
	t.Helper()
	s, in, agg, stop := setup(t)
	defer s.Close()
	ctx := context.Background()
	reqs := redWorkload(t0)
	switch mode {
	case "unsampled":
		for _, r := range reqs {
			if err := in.ConsumeTraces(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
	case "server":
		in.Sampling = Sampling{Enabled: true, Probability: 0.1, KeepErrors: true}
		for _, r := range reqs {
			if err := in.ConsumeTraces(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
	case "agent":
		smp := tailsample.New(tailsample.Config{Probability: 0.1, DecisionWait: time.Minute, SlowThreshold: time.Second, MaxSpans: 100_000},
			func(ctx context.Context, rs []*tracepb.ResourceSpans) error {
				return in.ConsumeTraces(ctx, &coltracepb.ExportTraceServiceRequest{ResourceSpans: rs})
			}, nil)
		for _, r := range reqs {
			smp.Offer(ctx, r.ResourceSpans)
		}
		done, cancel := context.WithCancel(ctx)
		cancel()
		smp.Run(done) // decides and flushes everything buffered
		st := smp.Stats()
		if st.KeptError != 30 || st.KeptSlow != 12 || st.KeptSampled+st.Dropped != 258 || st.BufferedSpans != 0 {
			t.Errorf("sampler stats = %+v", st)
		}
	}
	stop()
	if err := agg.Flush(ctx, true); err != nil {
		t.Fatal(err)
	}
	return collectRED(t, s, t0)
}

// TestREDAccurateWithSampling: RED and edge totals are identical whether
// traces are stored in full, head-sampled by the server, or tail-sampled by
// an agent (which sends stubs for dropped spans).
func TestREDAccurateWithSampling(t *testing.T) {
	t0 := time.Now().Add(-5 * time.Minute).Truncate(time.Minute)
	base := runRED(t, t0, "unsampled")
	if base.stored != 1200 || base.red["checkout|POST /checkout"][0] != 300 || base.red["checkout|POST /checkout"][1] != 30 {
		t.Fatalf("baseline: stored=%d red=%v", base.stored, base.red)
	}
	if base.edges["checkout|payments"][0] != 300 || base.edges["checkout|payments"][1] != 30 || base.edges["payments|postgresql"][0] != 300 {
		t.Fatalf("baseline edges: %v", base.edges)
	}
	for _, mode := range []string{"server", "agent"} {
		got := runRED(t, t0, mode)
		if fmt.Sprint(got.red) != fmt.Sprint(base.red) {
			t.Errorf("%s: RED differs\n got: %v\nwant: %v", mode, got.red, base.red)
		}
		if fmt.Sprint(got.edges) != fmt.Sprint(base.edges) {
			t.Errorf("%s: edges differ\n got: %v\nwant: %v", mode, got.edges, base.edges)
		}
		if got.stored >= base.stored/2 || got.stored == 0 {
			t.Errorf("%s: stored %d of %d spans; sampling should store far fewer", mode, got.stored, base.stored)
		}
		t.Logf("%s: stored %d of %d spans with identical RED/edge totals", mode, got.stored, base.stored)
	}
}

// Agent-decided scopes are not head-sampled again by the server.
func TestDecidedScopeSkipsHeadSampling(t *testing.T) {
	s, in, _, stop := setup(t)
	defer s.Close()
	in.Sampling = Sampling{Enabled: true, Probability: 0}
	req := benchTracesReq(7)
	req.ResourceSpans[0].ScopeSpans[0].Scope = sampling.MarkDecided(nil)
	if err := in.ConsumeTraces(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	stop()
	if st := in.Stats(); st.Spans != 200 || st.SampledOut != 0 {
		t.Errorf("stats = %+v", st)
	}
}

func TestStubKeysCoverPeerAndStatus(t *testing.T) {
	// The server derives peer names and HTTP status from these attributes;
	// a stub must keep every key peerOf and spanRow read.
	keys := map[string]bool{}
	for _, k := range sampling.AggregateKeys {
		keys[k] = true
	}
	for _, k := range []string{"peer.service", "db.system", "db.name", "messaging.system", "server.address", "net.peer.name", "http.host", "http.response.status_code", "http.status_code"} {
		if !keys[k] {
			t.Errorf("sampling.AggregateKeys lacks %s", k)
		}
	}
}
