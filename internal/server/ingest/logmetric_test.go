package ingest

import (
	"context"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"

	"github.com/xyz0kRATOS/nex/internal/otlpx"
	"github.com/xyz0kRATOS/nex/internal/server/logmetric"
	"github.com/xyz0kRATOS/nex/internal/server/query"
)

func TestLogMetricsFeedRollups(t *testing.T) {
	s, in, agg, stopWriter := setup(t)
	defer s.Close()
	defer stopWriter()
	ctx := context.Background()
	reg := logmetric.NewRegistry(s.Meta, s, agg)
	if err := reg.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if reg.Current() != nil {
		t.Fatal("no definitions should mean no matcher")
	}
	in.LogMetrics = reg
	if _, err := reg.Create(ctx, logmetric.Definition{Name: "declined", Query: `"payment declined"`, GroupByService: true}, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Create(ctx, logmetric.Definition{Name: "route_errors", Query: `level:>=error attr.route:/pay host:h*`}, 1); err != nil {
		t.Fatal(err)
	}

	t0 := time.Now().Add(-3 * time.Minute).Truncate(time.Minute)
	rec := func(svc string, sev logspb.SeverityNumber, body, route string, n int) *logspb.ResourceLogs {
		var lrs []*logspb.LogRecord
		for i := range n {
			lrs = append(lrs, &logspb.LogRecord{
				TimeUnixNano: uint64(t0.Add(time.Duration(i) * time.Second).UnixNano()), SeverityNumber: sev,
				Body: otlpx.StrValue(body), Attributes: []*commonpb.KeyValue{otlpx.Str("route", route)},
			})
		}
		return &logspb.ResourceLogs{Resource: rsrc(svc), ScopeLogs: []*logspb.ScopeLogs{{LogRecords: lrs}}}
	}
	err := in.ConsumeLogs(ctx, &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{
		rec("checkout", logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, "Payment DECLINED for order 1", "/pay", 3),
		rec("billing", logspb.SeverityNumber_SEVERITY_NUMBER_INFO, "payment declined, retrying", "/retry", 2),
		rec("checkout", logspb.SeverityNumber_SEVERITY_NUMBER_INFO, "all good", "/pay", 5),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := agg.Flush(ctx, true); err != nil {
		t.Fatal(err)
	}

	e := query.NewEngine(s)
	ret := query.Retention{Raw: 24 * time.Hour, OneMinute: 30 * 24 * time.Hour}
	q := func(name, groupBy string) map[string]float64 {
		res, err := e.Metric(ctx, query.MetricQuery{
			Name: name, From: t0.Add(-time.Minute), To: t0.Add(5 * time.Minute), Step: time.Second, Agg: "sum",
			GroupBy: []string{groupBy},
		}, ret)
		if err != nil {
			t.Fatal(err)
		}
		if res.Resolution != "1m" {
			t.Errorf("%s: resolution %s, log metrics have no raw points", name, res.Resolution)
		}
		out := map[string]float64{}
		for _, sr := range res.Series {
			for _, p := range sr.Points {
				out[sr.Labels[groupBy]] += p[1]
			}
		}
		return out
	}
	if got := q("log.declined", "service"); got["checkout"] != 3 || got["billing"] != 2 || len(got) != 2 {
		t.Errorf("log.declined by service = %v", got)
	}
	if got := q("log.route_errors", "service"); got[""] != 3 || len(got) != 1 {
		t.Errorf("log.route_errors = %v", got)
	}

	// Deleting every definition switches matching off again.
	defs, _ := reg.List(ctx)
	for _, d := range defs {
		if err := reg.Delete(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
	}
	if reg.Current() != nil {
		t.Error("matcher still active after deleting all definitions")
	}
}

func BenchmarkConsumeLogsNoLogMetrics(b *testing.B) { benchConsumeLogs(b, 0) }

func BenchmarkConsumeLogs5LogMetrics(b *testing.B) { benchConsumeLogs(b, 5) }

func benchConsumeLogs(b *testing.B, defs int) {
	s, in, agg, stop := setup(b)
	defer s.Close()
	defer stop()
	ctx := context.Background()
	reg := logmetric.NewRegistry(s.Meta, s, agg)
	in.LogMetrics = reg
	for i := range defs {
		if _, err := reg.Create(ctx, logmetric.Definition{Name: "m" + string(rune('a'+i)), Query: `"declined" service:checkout`}, 1); err != nil {
			b.Fatal(err)
		}
	}
	var lrs []*logspb.LogRecord
	now := uint64(time.Now().UnixNano())
	for i := range 200 {
		lrs = append(lrs, &logspb.LogRecord{TimeUnixNano: now + uint64(i), SeverityNumber: 9, Body: otlpx.StrValue("request served in 12ms")})
	}
	req := &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{Resource: rsrc("checkout"), ScopeLogs: []*logspb.ScopeLogs{{LogRecords: lrs}}}}}
	b.ResetTimer()
	for range b.N {
		if err := in.ConsumeLogs(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}
