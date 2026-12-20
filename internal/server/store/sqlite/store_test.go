package sqlite

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func runWriter(t *testing.T, s *Store) (*store.Writer, func()) {
	t.Helper()
	w := store.NewWriter(s, slog.New(slog.NewTextHandler(io.Discard, nil)))
	w.FlushEvery = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	return w, func() { cancel(); <-done }
}

func TestWritePartitionsAndQuery(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	rid, err := s.ResourceID(ctx, store.Resource{Service: "api", Attrs: map[string]string{"service.name": "api"}})
	if err != nil {
		t.Fatal(err)
	}
	rid2, _ := s.ResourceID(ctx, store.Resource{Service: "api", Attrs: map[string]string{"service.name": "api"}})
	if rid != rid2 {
		t.Fatalf("resource id not stable: %d vs %d", rid, rid2)
	}

	day1 := time.Date(2026, 11, 30, 23, 59, 0, 0, time.UTC)
	day2 := day1.Add(2 * time.Minute)
	w, stop := runWriter(t, s)
	trace := []byte("0123456789abcdef")
	err = w.Submit(ctx, &store.Batch{
		Logs: []store.LogRow{
			{TS: day1.UnixNano(), Observed: day1.UnixNano(), ResourceID: rid, Service: "api", Sev: 17, SevText: "ERROR", Body: "payment gateway timeout after 30s", FP: 1, TraceID: trace},
			{TS: day2.UnixNano(), Observed: day2.UnixNano(), ResourceID: rid, Service: "api", Sev: 9, SevText: "INFO", Body: "request served", FP: 2},
		},
		Spans: []store.SpanRow{
			{TraceID: trace, SpanID: []byte("span0001"), Service: "api", Name: "GET /pay", Kind: 2, Start: day1.UnixNano(), Dur: 5e6, ResourceID: rid},
			{TraceID: trace, SpanID: []byte("span0002"), ParentSpanID: []byte("span0001"), Service: "payments", Name: "charge", Kind: 2, Start: day1.UnixNano() + 1e6, Dur: 3e6, Status: 2, ResourceID: rid},
		},
		Traces: []store.TraceRow{{TraceID: trace, Start: day1.UnixNano(), End: day1.UnixNano() + 5e6, RootService: "api", RootName: "GET /pay", Spans: 1}},
		Points: []store.PointRow{{SeriesID: 1, TS: day1.UnixMilli(), Value: 0.5}, {SeriesID: 1, TS: day2.UnixMilli(), Value: 0.7}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// A second summary for the same trace (spans from another service arriving later).
	_ = w.Submit(ctx, &store.Batch{Traces: []store.TraceRow{{TraceID: trace, Start: day1.UnixNano() + 1e6, End: day1.UnixNano() + 9e6, Spans: 1, Errors: 1}}})
	stop()

	if n := len(s.Logs.Keys(day1.Add(-time.Hour), day2.Add(time.Hour))); n != 2 {
		t.Fatalf("log partitions = %d, want 2 (day boundary)", n)
	}
	h, err := s.Logs.Acquire(ctx, s.Logs.KeyFor(day1), false)
	if err != nil || h == nil {
		t.Fatalf("acquire: %v", err)
	}
	var body string
	if err := h.DB.QueryRowContext(ctx, `SELECT l.body FROM logs_fts f JOIN logs l ON l.id = f.rowid WHERE logs_fts MATCH 'gateway timeout'`).Scan(&body); err != nil {
		t.Fatalf("fts: %v", err)
	}
	h.Release()

	sh, _ := s.Spans.Acquire(ctx, s.Spans.KeyFor(day1), false)
	var spans, errs int
	var root string
	var end int64
	if err := sh.DB.QueryRowContext(ctx, `SELECT spans, errors, root_service, end FROM traces WHERE trace_id = ?`, trace).Scan(&spans, &errs, &root, &end); err != nil {
		t.Fatal(err)
	}
	sh.Release()
	if spans != 2 || errs != 1 || root != "api" || end != day1.UnixNano()+9e6 {
		t.Fatalf("trace merge: spans=%d errors=%d root=%q end=%d", spans, errs, root, end)
	}
	if st := w.Stats(); st.RowsWritten != 6 || st.FailedBatches != 0 {
		t.Fatalf("writer stats %+v", st)
	}
}

func TestDropAndReopen(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().AddDate(0, 0, -10)
	for _, ts := range []time.Time{old, time.Now()} {
		h, err := s.Logs.Acquire(ctx, s.Logs.KeyFor(ts), true)
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
	}
	_ = s.Close()

	s, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n := len(s.Logs.All()); n != 2 {
		t.Fatalf("partitions after reopen = %d", n)
	}
	dropped, err := s.Logs.Drop(time.Now().AddDate(0, 0, -7))
	if err != nil || len(dropped) != 1 {
		t.Fatalf("dropped %v, %v", dropped, err)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "logs", "*"))
	for _, m := range matches {
		if filepath.Base(m) == "logs-"+old.UTC().Format("20060102")+".db" {
			t.Fatalf("old partition file still present: %v", matches)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "meta.db")); err != nil {
		t.Fatal(err)
	}
}

func TestSeriesIDAndFlushMeta(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	a, _ := s.SeriesID(ctx, store.Series{Name: "cpu", Type: store.MetricGauge, ResourceID: 1, Labels: map[string]string{"mode": "user"}})
	b, _ := s.SeriesID(ctx, store.Series{Name: "cpu", Type: store.MetricGauge, ResourceID: 1, Labels: map[string]string{"mode": "system"}})
	c, _ := s.SeriesID(ctx, store.Series{Name: "cpu", Type: store.MetricGauge, ResourceID: 2, Labels: map[string]string{"mode": "user"}})
	a2, _ := s.SeriesID(ctx, store.Series{Name: "cpu", Type: store.MetricGauge, ResourceID: 1, Labels: map[string]string{"mode": "user"}})
	if a == b || a == c || a != a2 {
		t.Fatalf("series ids: %d %d %d %d", a, b, c, a2)
	}
	s.TouchService("checkout", "shop", 100)
	if err := s.FlushMeta(ctx); err != nil {
		t.Fatal(err)
	}
	var ns string
	if err := s.Meta.QueryRowContext(ctx, "SELECT namespace FROM services WHERE name='checkout'").Scan(&ns); err != nil || ns != "shop" {
		t.Fatalf("service row: %q %v", ns, err)
	}
}
