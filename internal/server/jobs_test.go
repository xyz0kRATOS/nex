package server

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/audit"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/ingest"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

func TestHourlyRollupAndRetention(t *testing.T) {
	ctx := context.Background()
	s, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	agg := ingest.NewAggregator(s)
	j := &jobs{s: s, agg: agg, au: auth.New(s.Meta), ret: config.Default().Server.Retention, log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	now := time.Now().UTC()
	hour := now.Add(-3 * time.Hour).Truncate(time.Hour)
	// 3 minutes of data in that hour: 10 requests each, latencies 10..30ms.
	for m := range 3 {
		start := hour.Add(time.Duration(m) * time.Minute)
		for i := range 10 {
			agg.Span(&store.SpanRow{Service: "api", Name: "GET /", Kind: 2, Start: start.UnixNano(), Dur: int64(10+m*10) * 1e6, SpanID: []byte{byte(m), byte(i), 0, 0, 0, 0, 0, 1}}, i == 0)
		}
		agg.Point(7, start.UnixMilli(), float64(m+1))
		agg.Error("api", 42, 17, start.UnixNano())
	}
	if err := agg.Flush(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := j.rollupHours(ctx, now); err != nil {
		t.Fatal(err)
	}

	h, err := s.Roll1h.Acquire(ctx, s.Roll1h.KeyFor(hour), false)
	if err != nil || h == nil {
		t.Fatalf("1h partition missing: %v", err)
	}
	var calls, errs int
	var blob []byte
	if err := h.DB.QueryRowContext(ctx, "SELECT calls, errors, sketch FROM service_red WHERE ts = ?", hour.Unix()).Scan(&calls, &errs, &blob); err != nil {
		t.Fatal(err)
	}
	if calls != 30 || errs != 3 {
		t.Errorf("hourly RED calls=%d errors=%d", calls, errs)
	}
	if p := sketch.Decode(blob).Quantile(0.99); p < 29 || p > 31 {
		t.Errorf("hourly p99 = %v, want ~30", p)
	}
	var mn, mx, last float64
	var n int
	if err := h.DB.QueryRowContext(ctx, "SELECT min, max, last, count FROM metric_rollup WHERE series_id = 7").Scan(&mn, &mx, &last, &n); err != nil {
		t.Fatal(err)
	}
	var errCount int
	if err := h.DB.QueryRowContext(ctx, "SELECT count FROM error_counts WHERE service='api' AND fp=42 AND ts=?", hour.Unix()).Scan(&errCount); err != nil || errCount != 3 {
		t.Errorf("hourly error count = %d (%v)", errCount, err)
	}
	h.Release()
	if mn != 1 || mx != 3 || last != 3 || n != 3 {
		t.Errorf("hourly metric min=%v max=%v last=%v count=%d", mn, mx, last, n)
	}
	// Progress is stored: a second run does not redo work.
	v, _ := s.KV(ctx, rollupKey)
	if v == "" {
		t.Error("rollup progress not stored")
	}

	// Retention: an old logs partition is dropped, today's is kept.
	for _, at := range []time.Time{now.AddDate(0, 0, -30), now} {
		hh, _ := s.Logs.Acquire(ctx, s.Logs.KeyFor(at), true)
		hh.Release()
	}
	j.retention(ctx, now)
	if keys := s.Logs.All(); len(keys) != 1 || !keys[0].Start().Equal(s.Logs.KeyFor(now).Start()) {
		t.Errorf("logs partitions after retention: %v", keys)
	}
}

func TestAuditRetention(t *testing.T) {
	ctx := context.Background()
	s, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	log := audit.New(s.Meta)
	now := time.Now()
	day := 24 * time.Hour
	for _, age := range []time.Duration{500 * day, 366 * day, 364 * day, time.Hour} {
		if err := log.Record(ctx, audit.Entry{TS: now.Add(-age), ActorKind: audit.ActorSystem, Action: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	keep := config.Default().Server.Audit.Retention.Std()
	j := &jobs{
		s: s, au: auth.New(s.Meta), ret: config.Default().Server.Retention,
		log: slog.New(slog.NewTextHandler(io.Discard, nil)), audit: log, auditKeep: keep,
	}
	j.retention(ctx, now)
	p, err := log.List(ctx, audit.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Entries) != 2 {
		t.Fatalf("%d entries after retention, want 2", len(p.Entries))
	}
	for _, e := range p.Entries {
		if now.Sub(e.TS) > keep {
			t.Errorf("entry from %v survived", e.TS)
		}
	}
	// Without an audit log configured, retention still runs.
	(&jobs{s: s, au: auth.New(s.Meta), ret: config.Default().Server.Retention, log: j.log}).retention(ctx, now)
}
