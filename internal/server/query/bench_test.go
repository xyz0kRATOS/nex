package query_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/ingest"
	"github.com/xyz0kRATOS/nex/internal/server/query"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

// Query benchmarks over a store holding two days of synthetic telemetry
// (20 services): logs with FTS, spans/traces, raw points and the 1-minute
// rollups built by the aggregator. Run with
//
//	go test -run '^$' -bench . -benchmem ./internal/server/query
var (
	benchOnce sync.Once
	benchEng  *query.Engine
	benchNow  time.Time
	benchErr  error
	benchDir  string
)

func TestMain(m *testing.M) {
	code := m.Run()
	if benchDir != "" {
		_ = os.RemoveAll(benchDir)
	}
	os.Exit(code)
}

func benchEngine(b *testing.B) (*query.Engine, time.Time) {
	b.Helper()
	benchOnce.Do(func() { benchErr = buildBenchStore() })
	if benchErr != nil {
		b.Fatal(benchErr)
	}
	return benchEng, benchNow
}

var benchBodies = []string{
	"request served in %dms",
	"payment gateway timeout after %ds",
	"user %d logged in",
	"cache miss for key session:%d",
	"connection reset by peer (attempt %d)",
	"order %d shipped",
	"slow query took %dms",
	"retrying upstream call %d",
}

func buildBenchStore() error {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "nex-querybench-")
	if err != nil {
		return err
	}
	benchDir = dir
	s, err := sqlite.Open(ctx, dir)
	if err != nil {
		return err
	}
	w := store.NewWriter(s, slog.New(slog.NewTextHandler(io.Discard, nil)))
	w.FlushEvery = 50 * time.Millisecond
	wctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { w.Run(wctx); close(done) }()
	defer func() { stop(); <-done }()
	agg := ingest.NewAggregator(s)

	now := time.Now().Truncate(time.Minute)
	benchNow = now
	const services = 20
	rids := make([]int64, services)
	sids := make([]int64, services)
	for i := range services {
		svc := fmt.Sprintf("svc-%02d", i)
		rids[i], err = s.ResourceID(ctx, store.Resource{Service: svc, Host: "host-" + strconv.Itoa(i%4), Attrs: map[string]string{"service.name": svc, "host.name": "host-" + strconv.Itoa(i%4)}})
		if err != nil {
			return err
		}
		sids[i], err = s.SeriesID(ctx, store.Series{Name: "container.cpu.utilization", Type: store.MetricGauge, ResourceID: rids[i], Service: svc, Labels: map[string]string{"cpu": "0"}})
		if err != nil {
			return err
		}
		s.TouchService(svc, "", now.UnixNano())
	}
	// 48h back, one "tick" every 10 seconds: 17280 ticks.
	start := now.Add(-48 * time.Hour)
	n := 0
	for ts := start; ts.Before(now); ts = ts.Add(10 * time.Second) {
		b := &store.Batch{}
		for i := range services {
			svc := fmt.Sprintf("svc-%02d", i)
			t := ts.Add(time.Duration(i) * 100 * time.Millisecond).UnixNano()
			// 1 log per service per tick, 25% warn+.
			sev := int32(9)
			fp := int64(0)
			if n%4 == 0 {
				sev, fp = 17, int64(1000+n%8)
				agg.Error(svc, fp, sev, t)
			}
			b.Logs = append(b.Logs, store.LogRow{
				TS: t, Observed: t, ResourceID: rids[i], Service: svc, Sev: sev, SevText: "INFO",
				Body: fmt.Sprintf(benchBodies[n%len(benchBodies)], n), FP: fp, Attrs: `{"http.route":"/r` + strconv.Itoa(n%5) + `"}`,
			})
			// A trace every 3rd tick: server span + client span to the next service.
			if n%3 == 0 {
				tid := []byte(fmt.Sprintf("%016d", n*100+i))
				st := int32(0)
				if n%30 == 0 {
					st = 2
				}
				srv := store.SpanRow{TraceID: tid, SpanID: []byte(fmt.Sprintf("s%07d", i)), Service: svc, Name: "GET /op" + strconv.Itoa(n%3), Kind: 2, Start: t, Dur: int64(5+n%50) * 1e6, Status: st, ResourceID: rids[i]}
				cl := store.SpanRow{TraceID: tid, SpanID: []byte(fmt.Sprintf("c%07d", i)), ParentSpanID: srv.SpanID, Service: svc, Name: "call", Kind: 3, Start: t + 1e6, Dur: 2e6, Peer: "postgresql", ResourceID: rids[i]}
				b.Spans = append(b.Spans, srv, cl)
				b.Traces = append(b.Traces, store.TraceRow{TraceID: tid, Start: t, End: t + srv.Dur, RootService: svc, RootName: srv.Name, Spans: 2, Errors: int(st / 2)})
				agg.Span(&srv, st == 2)
				agg.Span(&cl, false)
			}
			b.Points = append(b.Points, store.PointRow{SeriesID: sids[i], TS: t / 1e6, Value: float64(n%100) / 100})
			agg.Point(sids[i], t/1e6, float64(n%100)/100)
		}
		if err := w.Submit(ctx, b); err != nil {
			return err
		}
		n++
		if n%360 == 0 {
			if err := agg.Flush(ctx, false); err != nil {
				return err
			}
		}
	}
	if err := agg.Flush(ctx, true); err != nil {
		return err
	}
	benchEng = query.NewEngine(s)
	return nil
}

func BenchmarkLogsText24h(b *testing.B) {
	e, now := benchEngine(b)
	f, _ := query.Parse("gateway timeout")
	for b.Loop() {
		if _, err := e.Logs(context.Background(), query.LogQuery{Filter: f, From: now.Add(-24 * time.Hour), To: now, Limit: 100}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLogsFilter24h(b *testing.B) {
	e, now := benchEngine(b)
	f, _ := query.Parse("service:svc-03 level:>=warn")
	for b.Loop() {
		if _, err := e.Logs(context.Background(), query.LogQuery{Filter: f, From: now.Add(-24 * time.Hour), To: now, Limit: 100}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLogsNewest(b *testing.B) {
	e, now := benchEngine(b)
	for b.Loop() {
		if _, err := e.Logs(context.Background(), query.LogQuery{From: now.Add(-24 * time.Hour), To: now, Limit: 100}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLogCount6h(b *testing.B) {
	e, now := benchEngine(b)
	f, _ := query.Parse("level:>=warn")
	for b.Loop() {
		if _, _, err := e.LogCount(context.Background(), f, now.Add(-6*time.Hour), now, 0); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTracesErrors6h(b *testing.B) {
	e, now := benchEngine(b)
	for b.Loop() {
		if _, err := e.Traces(context.Background(), query.TraceSearch{ErrorsOnly: true, From: now.Add(-6 * time.Hour), To: now, Limit: 50}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTraceDetail(b *testing.B) {
	e, now := benchEngine(b)
	ts, err := e.Traces(context.Background(), query.TraceSearch{From: now.Add(-time.Hour), To: now, Limit: 1})
	if err != nil || len(ts) == 0 {
		b.Fatal("no trace", err)
	}
	id := []byte(ts[0].TraceID)
	raw := make([]byte, len(id)/2)
	for i := range raw {
		v, _ := strconv.ParseUint(string(id[2*i:2*i+2]), 16, 8)
		raw[i] = byte(v)
	}
	for b.Loop() {
		if _, err := e.Trace(context.Background(), raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTopErrors24h(b *testing.B) {
	e, now := benchEngine(b)
	for b.Loop() {
		if _, err := e.TopErrors(context.Background(), now.Add(-24*time.Hour), now, "", 20); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkServices1h(b *testing.B) {
	e, now := benchEngine(b)
	for b.Loop() {
		if _, err := e.Services(context.Background(), now.Add(-time.Hour), now); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRED24h(b *testing.B) {
	e, now := benchEngine(b)
	for b.Loop() {
		if _, err := e.RED(context.Background(), "svc-03", "", now.Add(-24*time.Hour), now, 0); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEdges1h(b *testing.B) {
	e, now := benchEngine(b)
	for b.Loop() {
		if _, err := e.Edges(context.Background(), now.Add(-time.Hour), now); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMetricRaw1h(b *testing.B) {
	e, now := benchEngine(b)
	ret := query.Retention{Raw: 7 * 24 * time.Hour, OneMinute: 30 * 24 * time.Hour}
	for b.Loop() {
		if _, err := e.Metric(context.Background(), query.MetricQuery{Name: "container.cpu.utilization", From: now.Add(-time.Hour), To: now, Step: 15 * time.Second}, ret); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMetric1m24h(b *testing.B) {
	e, now := benchEngine(b)
	ret := query.Retention{Raw: 7 * 24 * time.Hour, OneMinute: 30 * 24 * time.Hour}
	for b.Loop() {
		if _, err := e.Metric(context.Background(), query.MetricQuery{Name: "container.cpu.utilization", From: now.Add(-24 * time.Hour), To: now, GroupBy: []string{"service"}}, ret); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHealth(b *testing.B) {
	e, now := benchEngine(b)
	for b.Loop() {
		if _, err := e.Health(context.Background(), now); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkServiceMinutes1h(b *testing.B) {
	e, now := benchEngine(b)
	for b.Loop() {
		if _, err := e.ServiceMinutes(context.Background(), now.Add(-time.Hour), now); err != nil {
			b.Fatal(err)
		}
	}
}
