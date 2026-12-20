package storetest

import (
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
)

func testEvents(t *testing.T, s store.TelemetryStore) {
	t0 := base().Add(10 * time.Hour)
	at := func(m int) int64 { return t0.Add(time.Duration(m) * time.Minute).UnixNano() }
	must(t, s.InsertEvents(ctx(), []store.EventRow{
		{TS: at(0), Kind: "deploy", Service: "api", Title: "v1", Attrs: `{"version":"1"}`},
		{TS: at(10), Kind: "die", Service: "web", ResourceID: 3, Title: "web died"},
	}))
	// Events also arrive in writer batches.
	write(t, s, &store.Batch{Events: []store.EventRow{{TS: at(20), Kind: "deploy", Service: "api", Title: "v2"}}})

	list := func(q store.EventQuery) []store.EventRow {
		t.Helper()
		if q.Limit == 0 {
			q.Limit = 100
		}
		rows, err := s.Events(ctx(), q)
		must(t, err)
		return rows
	}
	all := list(store.EventQuery{From: t0, To: t0.Add(20 * time.Minute)}) // inclusive upper bound
	if len(all) != 3 || all[0].Title != "v2" || all[2].Title != "v1" {
		t.Fatalf("events = %+v", all)
	}
	if e := all[2]; e.TS != at(0) || e.Kind != "deploy" || e.Service != "api" || e.Attrs != `{"version":"1"}` {
		t.Errorf("event = %+v", e)
	}
	if e := all[1]; e.ResourceID != 3 || e.Attrs != "" {
		t.Errorf("event = %+v", e)
	}
	if got := list(store.EventQuery{From: t0, To: t0.Add(time.Hour), Service: "api"}); len(got) != 2 {
		t.Errorf("service filter = %d", len(got))
	}
	if got := list(store.EventQuery{From: t0, To: t0.Add(time.Hour), Limit: 1}); len(got) != 1 || got[0].Title != "v2" {
		t.Errorf("limit 1 = %+v", got)
	}
	must(t, s.PruneEvents(ctx(), at(10)))
	if got := list(store.EventQuery{From: t0, To: t0.Add(time.Hour)}); len(got) != 2 {
		t.Errorf("after prune = %d", len(got))
	}
}

func testMaintenance(t *testing.T, s store.TelemetryStore) {
	must(t, s.Ping(ctx()))
	v, err := s.KV(ctx(), "nope")
	if err != nil || v != "" {
		t.Fatalf("missing key = %q, %v", v, err)
	}
	must(t, s.SetKV(ctx(), "k", "1"))
	must(t, s.SetKV(ctx(), "k", "2"))
	if v, _ := s.KV(ctx(), "k"); v != "2" {
		t.Errorf("kv = %q", v)
	}
	if _, ok := s.Oldest(store.KindRollup1m); ok {
		t.Error("Oldest on an empty store")
	}
	m := base().Add(30 * time.Hour).Unix()
	must(t, s.MergeRollups(ctx(), &store.Rollups{RED: []store.REDCell{{TS: m, A: "a", B: "b", Calls: 1, Sketch: sk(1)}}}))
	oldest, ok := s.Oldest(store.KindRollup1m)
	if !ok || oldest.Unix() > m || m-oldest.Unix() > 31*86400 {
		t.Errorf("Oldest = %v, %v (data at %v)", oldest, ok, time.Unix(m, 0).UTC())
	}
	if s.Usage() == nil {
		t.Error("Usage = nil")
	}
}

func testRetention(t *testing.T, s store.TelemetryStore) {
	rid := resource(t, s, "api", "h", "", nil)
	now := time.Now().UTC()
	old, recent := now.AddDate(0, 0, -10), now.Add(-time.Hour)
	oldTrace, newTrace := []byte("old-trace-000000"), []byte("new-trace-000000")
	b := &store.Batch{}
	for i, at := range []time.Time{old, recent} {
		ts := at.UnixNano()
		b.Logs = append(b.Logs, store.LogRow{TS: ts, Observed: ts, ResourceID: rid, Service: "api", Sev: 9, SevText: "INFO", Body: "x"})
		b.Spans = append(b.Spans, store.SpanRow{TraceID: [][]byte{oldTrace, newTrace}[i], SpanID: []byte("s0000000"), Service: "api", Name: "n", Kind: 2, Start: ts, Dur: 1, ResourceID: rid})
		b.Points = append(b.Points, store.PointRow{SeriesID: 1, TS: at.UnixMilli(), Value: 1})
	}
	write(t, s, b)
	cutoff := now.AddDate(0, 0, -5)
	for _, k := range []store.Kind{store.KindLogs, store.KindSpans, store.KindPoints} {
		dropped, err := s.DropExpired(ctx(), k, cutoff)
		must(t, err)
		if len(dropped) == 0 {
			t.Errorf("kind %d: nothing dropped", k)
		}
		for _, d := range dropped {
			if !d.Before(cutoff) {
				t.Errorf("kind %d: dropped period %v not before cutoff %v", k, d, cutoff)
			}
		}
	}
	from, to := now.AddDate(0, 0, -30), now.Add(time.Hour)
	if n, _ := s.CountLogs(ctx(), store.LogFilter{}, from, to); n != 1 {
		t.Errorf("logs after retention = %d, want 1", n)
	}
	n := 0
	must(t, s.ScanPoints(ctx(), store.PointQuery{SeriesIDs: []int64{1}, From: from.UnixMilli(), To: to.UnixMilli()}, func(store.PointRow) error { n++; return nil }))
	if n != 1 {
		t.Errorf("points after retention = %d, want 1", n)
	}
	if spans, _ := s.TraceSpans(ctx(), oldTrace); len(spans) != 0 {
		t.Errorf("old spans survived retention")
	}
	if spans, _ := s.TraceSpans(ctx(), newTrace); len(spans) != 1 {
		t.Errorf("recent spans = %d, want 1", len(spans))
	}
	// Dropping again is a no-op.
	if dropped, err := s.DropExpired(ctx(), store.KindLogs, cutoff); err != nil || len(dropped) != 0 {
		t.Errorf("second drop = %v, %v", dropped, err)
	}
}
