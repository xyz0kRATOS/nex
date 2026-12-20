// Package storetest is the conformance suite for store.TelemetryStore
// backends: a standard set of write-then-query scenarios every backend must
// pass. Run it from the backend's tests:
//
//	func TestConformance(t *testing.T) {
//		storetest.Run(t, func(t *testing.T) store.TelemetryStore { ... open an empty store ... })
//	}
//
// The scenarios test the contract documented on the interface, not any one
// backend's layout: they write through BatchWriter.Write (and the Writer
// once), then read back through the readers. Data spans several UTC days
// so time-partitioned backends are exercised across partition boundaries.
package storetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// Opener returns a new, empty store; the suite closes it.
type Opener func(t *testing.T) store.TelemetryStore

// Run runs every scenario against stores from open.
func Run(t *testing.T, open Opener) {
	scenarios := []struct {
		name string
		fn   func(*testing.T, store.TelemetryStore)
	}{
		{"Dimensions", testDimensions},
		{"CardinalityLimits", testCardinality},
		{"Services", testServices},
		{"Writer", testWriter},
		{"LogSearch", testLogSearch},
		{"LogFilters", testLogFilters},
		{"LogCounts", testLogCounts},
		{"Fingerprints", testFingerprints},
		{"Traces", testTraces},
		{"SpanQueries", testSpanQueries},
		{"MetricSeries", testMetricSeries},
		{"Points", testPoints},
		{"Histograms", testHistograms},
		{"MergeRollups", testMergeRollups},
		{"PutRollups", testPutRollups},
		{"ErrorCounts", testErrorCounts},
		{"Events", testEvents},
		{"Maintenance", testMaintenance},
		{"Retention", testRetention},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			s := open(t)
			t.Cleanup(func() { _ = s.Close() })
			sc.fn(t, s)
		})
	}
}

// base is midnight UTC some days ago, so test data crosses day (and, for
// some backends, partition) boundaries and stays within any retention.
func base() time.Time {
	return time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -3)
}

func ctx() context.Context { return context.Background() }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, s store.TelemetryStore, b *store.Batch) {
	t.Helper()
	must(t, s.Write(ctx(), b))
}

func resource(t *testing.T, s store.TelemetryStore, svc, host, container string, attrs map[string]string) int64 {
	t.Helper()
	a := map[string]string{"service.name": svc, "host.name": host}
	for k, v := range attrs {
		a[k] = v
	}
	id, err := s.ResourceID(ctx(), store.Resource{Service: svc, Host: host, ContainerName: container, Attrs: a})
	must(t, err)
	return id
}

func ptr(s string) *string { return &s }

// ------------------------------------------------------------ dimensions ---

func testDimensions(t *testing.T, s store.TelemetryStore) {
	r1 := resource(t, s, "api", "web-1", "api-7f9", nil)
	if again := resource(t, s, "api", "web-1", "api-7f9", nil); again != r1 {
		t.Fatalf("resource id not stable: %d vs %d", r1, again)
	}
	r2 := resource(t, s, "pay", "web-2", "pay-1", map[string]string{"telemetry.sdk.name": "nex-rum"})
	r3 := resource(t, s, "db", "DB-host", "", nil)
	if r1 == r2 || r2 == r3 {
		t.Fatal("distinct resources share an id")
	}

	got, err := s.Resources(ctx(), []int64{r1, r2, 999_999})
	must(t, err)
	if len(got) != 2 || got[r1].Service != "api" || got[r1].Host != "web-1" || got[r1].ContainerName != "api-7f9" || got[r2].Service != "pay" {
		t.Fatalf("Resources = %+v", got)
	}

	ids := func(hosts, containers []string) []int64 {
		t.Helper()
		out, err := s.ResourceIDs(ctx(), hosts, containers)
		must(t, err)
		slices.Sort(out)
		return out
	}
	if g := ids([]string{"web-*"}, nil); !slices.Equal(g, sorted(r1, r2)) {
		t.Errorf("host glob = %v", g)
	}
	if g := ids([]string{"web-2"}, nil); !slices.Equal(g, []int64{r2}) {
		t.Errorf("host exact = %v", g)
	}
	if g := ids([]string{"db-*"}, nil); !slices.Equal(g, []int64{r3}) {
		t.Errorf("host glob must be ASCII case-insensitive, got %v", g)
	}
	if g := ids([]string{"db-host"}, nil); len(g) != 0 {
		t.Errorf("exact host match must be case-sensitive, got %v", g)
	}
	if g := ids([]string{"web-*"}, []string{"pay*"}); !slices.Equal(g, []int64{r2}) {
		t.Errorf("host AND container = %v", g)
	}
	if g := ids(nil, []string{"nope"}); len(g) != 0 {
		t.Errorf("no match = %v", g)
	}

	svcs, err := s.ServicesWithResourceAttr(ctx(), "telemetry.sdk.name", "nex-rum")
	must(t, err)
	if !slices.Equal(svcs, []string{"pay"}) {
		t.Errorf("ServicesWithResourceAttr = %v", svcs)
	}
	if svcs, _ := s.ServicesWithResourceAttr(ctx(), "telemetry.sdk.name", "other"); len(svcs) != 0 {
		t.Errorf("ServicesWithResourceAttr(other) = %v", svcs)
	}
}

func sorted(ids ...int64) []int64 {
	slices.Sort(ids)
	return ids
}

func testCardinality(t *testing.T, s store.TelemetryStore) {
	s.SetLimits(store.Limits{MaxResources: 2, MaxSeries: 3, MaxSeriesPerMetric: 2, ActiveWindow: time.Hour})
	rid := resource(t, s, "svc", "h", "", map[string]string{"i": "0"})
	resource(t, s, "svc", "h", "", map[string]string{"i": "1"})
	if _, err := s.ResourceID(ctx(), store.Resource{Service: "svc", Attrs: map[string]string{"i": "2"}}); !errors.Is(err, store.ErrCardinality) {
		t.Fatalf("third resource: err = %v, want ErrCardinality", err)
	}
	ov, err := s.OverflowResourceID(ctx(), "svc")
	must(t, err)
	if ov == rid || ov == 0 {
		t.Fatalf("overflow resource = %d", ov)
	}

	ser := func(name, v string) store.Series {
		return store.Series{Name: name, Type: store.MetricGauge, ResourceID: rid, Service: "svc", Labels: map[string]string{"k": v}}
	}
	for _, sr := range []store.Series{ser("a", "1"), ser("a", "2"), ser("b", "1")} {
		if _, err := s.SeriesID(ctx(), sr); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SeriesID(ctx(), ser("a", "3")); !errors.Is(err, store.ErrCardinality) {
		t.Fatalf("per-metric cap: err = %v", err)
	}
	if _, err := s.SeriesID(ctx(), ser("c", "1")); !errors.Is(err, store.ErrCardinality) {
		t.Fatalf("total cap: err = %v", err)
	}
	if _, err := s.OverflowSeriesID(ctx(), ser("a", "3")); err != nil {
		t.Fatalf("overflow series: %v", err)
	}
	c := s.Cardinality(10)
	if c.Series.Active != 3 || c.Series.Rejected != 2 || c.Resources.Active != 2 || c.Resources.Rejected != 1 {
		t.Fatalf("cardinality = %+v", c)
	}
	if len(c.Top) == 0 || c.Top[0].Name != "a" || c.Top[0].Series != 2 || c.Top[0].Rejected != 1 {
		t.Fatalf("top = %+v", c.Top)
	}
	must(t, s.FlushMeta(ctx()))
}

func testServices(t *testing.T, s store.TelemetryStore) {
	t0 := base().UnixNano()
	s.TouchService("checkout", "shop", t0)
	s.TouchService("checkout", "", t0+10)
	s.TouchService("api", "", t0+5)
	s.TouchService("", "", t0) // ignored
	got := s.ServiceList()
	if len(got) != 2 || got[0].Name != "api" || got[1].Name != "checkout" {
		t.Fatalf("ServiceList = %+v", got)
	}
	if c := got[1]; c.Namespace != "shop" || c.First != t0 || c.Last != t0+10 {
		t.Fatalf("checkout = %+v", c)
	}
	must(t, s.FlushMeta(ctx()))
	if got := s.ServiceList(); len(got) != 2 {
		t.Fatalf("after flush = %+v", got)
	}
}

// ----------------------------------------------------------------- write ---

func testWriter(t *testing.T, s store.TelemetryStore) {
	w := store.NewWriter(s, slog.New(slog.NewTextHandler(io.Discard, nil)))
	w.FlushEvery = 5 * time.Millisecond
	var committed int
	w.OnCommit = func(b *store.Batch) { committed += len(b.Logs) }
	c, cancel := context.WithCancel(ctx())
	done := make(chan struct{})
	go func() { w.Run(c); close(done) }()
	rid := resource(t, s, "api", "h", "", nil)
	at := base().Add(12 * time.Hour)
	for i := range 10 {
		ts := at.Add(time.Duration(i) * time.Second).UnixNano()
		must(t, w.Submit(ctx(), &store.Batch{Logs: []store.LogRow{{TS: ts, Observed: ts, ResourceID: rid, Service: "api", Sev: 9, SevText: "INFO", Body: fmt.Sprintf("line %d", i)}}}))
	}
	must(t, w.Submit(ctx(), &store.Batch{})) // empty: ignored
	cancel()
	<-done // drains the queue
	if st := w.Stats(); st.RowsWritten != 10 || st.FailedBatches != 0 || committed != 10 {
		t.Fatalf("writer stats %+v, committed %d", st, committed)
	}
	n, err := s.CountLogs(ctx(), store.LogFilter{}, at, at.Add(time.Minute))
	must(t, err)
	if n != 10 {
		t.Fatalf("count = %d", n)
	}
}

// ------------------------------------------------------------------ logs ---

type logFixture struct {
	rids  [3]int64
	trace []byte
	start time.Time
}

// writeLogs stores 48 records, one every 30 minutes from base()+12h (so
// they span two UTC days), cycling over services, severities and bodies.
func writeLogs(t *testing.T, s store.TelemetryStore) logFixture {
	f := logFixture{start: base().Add(12 * time.Hour), trace: bytes.Repeat([]byte{7}, 16)}
	f.rids[0] = resource(t, s, "checkout", "web-1", "checkout-1", nil)
	f.rids[1] = resource(t, s, "payments", "web-2", "payments-1", nil)
	f.rids[2] = resource(t, s, "pay-gw", "db-1", "gw-1", nil)
	svcs := []string{"checkout", "payments", "pay-gw"}
	bodies := []string{"payment declined by bank", "request served", "connection timeout after 30s", "Payment Declined: card expired"}
	b := &store.Batch{}
	for i := range 48 {
		ts := f.start.Add(time.Duration(i) * 30 * time.Minute).UnixNano()
		r := store.LogRow{
			TS: ts, Observed: ts, ResourceID: f.rids[i%3], Service: svcs[i%3], Sev: []int32{9, 13, 17, 21}[i%4],
			SevText: []string{"INFO", "WARN", "ERROR", "FATAL"}[i%4], Body: bodies[i%4],
			Attrs: fmt.Sprintf(`{"http.route":"/r%d","env":"%s"}`, i%2, []string{"prod", "dev", "prod"}[i%3]),
		}
		if i%4 >= 2 {
			r.FP = int64(100 + i%4)
		}
		if i == 5 {
			r.TraceID, r.SpanID = f.trace, []byte("span0001")
		}
		b.Logs = append(b.Logs, r)
	}
	// Two records with the same timestamp: pagination must not lose either.
	dup := f.start.Add(47*30*time.Minute + time.Minute).UnixNano()
	b.Logs = append(b.Logs,
		store.LogRow{TS: dup, Observed: dup, ResourceID: f.rids[0], Service: "checkout", Sev: 9, SevText: "INFO", Body: "same ts a"},
		store.LogRow{TS: dup, Observed: dup, ResourceID: f.rids[0], Service: "checkout", Sev: 9, SevText: "INFO", Body: "same ts b"})
	write(t, s, b)
	return f
}

func testLogSearch(t *testing.T, s store.TelemetryStore) {
	f := writeLogs(t, s)
	from, to := f.start.Add(-time.Hour), f.start.Add(48*time.Hour)

	// Page through everything 7 at a time: newest first, nothing lost or repeated.
	var all []store.LogRow
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 20 {
			t.Fatal("pagination does not terminate")
		}
		p, err := s.SearchLogs(ctx(), store.LogSearch{From: from, To: to, Limit: 7, Cursor: cursor})
		must(t, err)
		if len(p.Logs) > 7 {
			t.Fatalf("page of %d > limit", len(p.Logs))
		}
		all = append(all, p.Logs...)
		if p.Next == "" {
			break
		}
		cursor = p.Next
	}
	if len(all) != 50 {
		t.Fatalf("paged %d records, want 50", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i].TS > all[i-1].TS {
			t.Fatalf("not newest first at %d", i)
		}
	}
	if a, b := all[0].Body, all[1].Body; a != "same ts b" || b != "same ts a" {
		t.Errorf("same-ts records: %q, %q (want the later written first)", a, b)
	}
	// Full round trip of one record.
	var withTrace store.LogRow
	for _, r := range all {
		if r.TraceID != nil {
			withTrace = r
		}
	}
	want := f.start.Add(5 * 30 * time.Minute).UnixNano()
	if withTrace.TS != want || withTrace.Observed != want || !bytes.Equal(withTrace.TraceID, f.trace) || string(withTrace.SpanID) != "span0001" ||
		withTrace.Service != "pay-gw" || withTrace.ResourceID != f.rids[2] || withTrace.Sev != 13 ||
		withTrace.SevText != "WARN" || withTrace.Body != "request served" || withTrace.FP != 0 || withTrace.Attrs == "" {
		t.Errorf("round trip = %+v", withTrace)
	}
	// The window is half-open and a range with no data is empty.
	p, err := s.SearchLogs(ctx(), store.LogSearch{From: f.start, To: f.start.Add(30 * time.Minute), Limit: 100})
	must(t, err)
	if len(p.Logs) != 1 || p.Next != "" {
		t.Errorf("[start, start+30m) = %d records, next %q", len(p.Logs), p.Next)
	}
	p, err = s.SearchLogs(ctx(), store.LogSearch{From: to, To: to.Add(time.Hour), Limit: 100})
	must(t, err)
	if len(p.Logs) != 0 {
		t.Errorf("empty range returned %d", len(p.Logs))
	}
	if _, err := s.SearchLogs(ctx(), store.LogSearch{From: from, To: to, Limit: 5, Cursor: "garbage"}); err == nil {
		t.Error("invalid cursor must fail")
	}
}

func testLogFilters(t *testing.T, s store.TelemetryStore) {
	f := writeLogs(t, s)
	from, to := f.start.Add(-time.Hour), f.start.Add(48*time.Hour)
	count := func(lf store.LogFilter) int {
		t.Helper()
		p, err := s.SearchLogs(ctx(), store.LogSearch{Filter: lf, From: from, To: to, Limit: 1000})
		must(t, err)
		n, err := s.CountLogs(ctx(), lf, from, to)
		must(t, err)
		if int(n) != len(p.Logs) {
			t.Errorf("filter %+v: CountLogs %d != SearchLogs %d", lf, n, len(p.Logs))
		}
		return len(p.Logs)
	}
	cases := []struct {
		name string
		f    store.LogFilter
		want int
	}{
		{"all", store.LogFilter{}, 50},
		{"word, case-insensitive", store.LogFilter{Words: []string{"DECLINED"}}, 24},
		{"phrase", store.LogFilter{Words: []string{"payment declined"}}, 24},
		{"two words", store.LogFilter{Words: []string{"payment", "expired"}}, 12},
		{"word and not word", store.LogFilter{Words: []string{"declined"}, NotWords: []string{"expired"}}, 12},
		{"only not word", store.LogFilter{NotWords: []string{"TIMEOUT"}}, 38},
		{"service exact", store.LogFilter{Services: []string{"payments"}}, 16},
		{"service glob", store.LogFilter{Services: []string{"pay*"}}, 32},
		{"not service", store.LogFilter{NotServices: []string{"pay*"}}, 18},
		{"min sev", store.LogFilter{MinSev: 17}, 24},
		{"sev range", store.LogFilter{MinSev: 13, MaxSev: 17}, 24},
		{"trace id", store.LogFilter{TraceID: f.trace}, 1},
		{"span id", store.LogFilter{SpanID: []byte("span0001")}, 1},
		{"fingerprint", store.LogFilter{FP: 102}, 12},
		{"resources", store.LogFilter{ResourceIDs: []int64{f.rids[0], f.rids[2]}}, 34},
		{"empty resource set", store.LogFilter{ResourceIDs: []int64{}}, 0},
		{"attr", store.LogFilter{Attrs: []store.AttrMatch{{Key: "http.route", Value: "/r1"}}}, 24},
		{"attr neg", store.LogFilter{Attrs: []store.AttrMatch{{Key: "env", Value: "prod", Neg: true}}}, 18},
		{"attr missing is neg", store.LogFilter{Attrs: []store.AttrMatch{{Key: "nope", Value: "x", Neg: true}}}, 50},
		{"combined", store.LogFilter{Services: []string{"checkout"}, MinSev: 17, Words: []string{"timeout"}}, 4},
	}
	for _, c := range cases {
		if got := count(c.f); got != c.want {
			t.Errorf("%s: %d records, want %d", c.name, got, c.want)
		}
	}
}

func testLogCounts(t *testing.T, s store.TelemetryStore) {
	f := writeLogs(t, s)
	from, to := f.start, f.start.Add(24*time.Hour)
	h, err := s.LogHistogram(ctx(), store.LogFilter{}, from, to, 6*time.Hour)
	must(t, err)
	var total float64
	for b, n := range h {
		if b%int64(6*3600) != 0 {
			t.Errorf("bucket %d not aligned to the step", b)
		}
		total += n
	}
	if total != 50 || h[from.Unix()] != 12 {
		t.Errorf("histogram = %v", h)
	}
	n, err := s.CountLogs(ctx(), store.LogFilter{MinSev: 17}, from, to)
	must(t, err)
	if n != 24 {
		t.Errorf("CountLogs = %d", n)
	}
	h, err = s.LogHistogram(ctx(), store.LogFilter{ResourceIDs: []int64{}}, from, to, time.Hour)
	must(t, err)
	if len(h) != 0 {
		t.Errorf("empty resource set histogram = %v", h)
	}
}

func testFingerprints(t *testing.T, s store.TelemetryStore) {
	t0 := base().UnixNano()
	must(t, s.UpsertFingerprints(ctx(), []store.FingerprintRow{{FP: 42, Service: "api", Template: "timeout after <n>s", Sev: 13, First: t0, Last: t0 + 10, Count: 3}}))
	must(t, s.UpsertFingerprints(ctx(), []store.FingerprintRow{{FP: 42, Service: "api", Template: "other", Sev: 17, First: t0 - 5, Last: t0 + 5, Count: 2}}))
	tmpl, err := s.FingerprintTemplate(ctx(), 42, "api")
	must(t, err)
	if tmpl != "timeout after <n>s" {
		t.Errorf("template = %q", tmpl)
	}
	if tmpl, err := s.FingerprintTemplate(ctx(), 42, "other-service"); err != nil || tmpl != "" {
		t.Errorf("unknown signature = %q, %v", tmpl, err)
	}
	must(t, s.PruneFingerprints(ctx(), t0+11))
	if tmpl, _ := s.FingerprintTemplate(ctx(), 42, "api"); tmpl != "" {
		t.Errorf("pruned signature still present: %q", tmpl)
	}
}

// ---------------------------------------------------------------- traces ---

func tid(i int) []byte { return []byte(fmt.Sprintf("trace%011d", i)) }

func testTraces(t *testing.T, s store.TelemetryStore) {
	rid := resource(t, s, "api", "h", "", nil)
	start := base().Add(20 * time.Hour)
	b := &store.Batch{}
	// 10 traces, one per hour from base()+20h (crossing midnight at i=4).
	for i := range 10 {
		st := start.Add(time.Duration(i) * time.Hour).UnixNano()
		dur := int64(i+1) * int64(time.Millisecond)
		status := int32(0)
		if i%3 == 0 {
			status = 2
		}
		root := store.SpanRow{TraceID: tid(i), SpanID: []byte("root0000"), Service: "api", Name: fmt.Sprintf("GET /item/%d", i), Kind: 2, Start: st, Dur: dur, Status: status, HTTPStatus: 200, ResourceID: rid, Attrs: `{"http.route":"/item"}`}
		child := store.SpanRow{TraceID: tid(i), SpanID: []byte("child000"), ParentSpanID: root.SpanID, Service: "db", Name: "SELECT", Kind: 3, Start: st + 1000, Dur: dur / 2, Peer: "postgresql", ResourceID: rid, Events: `[{"name":"x"}]`}
		if i == 4 {
			child.HTTPStatus, child.Service = 503, "api"
		}
		b.Spans = append(b.Spans, root, child)
		b.Traces = append(b.Traces, store.TraceRow{TraceID: tid(i), Start: st, End: st + dur, RootService: "api", RootName: root.Name, Spans: 2, Errors: int(status / 2)})
	}
	write(t, s, b)
	// Trace 3 gets a late span the next day: its summary is merged.
	late := start.Add(3*time.Hour + 26*time.Hour).UnixNano()
	write(t, s, &store.Batch{
		Spans:  []store.SpanRow{{TraceID: tid(3), SpanID: []byte("late0000"), ParentSpanID: []byte("root0000"), Service: "worker", Name: "job", Kind: 5, Start: late, Dur: 1000, Status: 2, ResourceID: rid}},
		Traces: []store.TraceRow{{TraceID: tid(3), Start: late, End: late + 1000, Spans: 1, Errors: 1}},
	})
	// The late span is outside [from, to) for most checks.
	from, to := start, start.Add(12*time.Hour)

	search := func(q store.TraceQuery) []store.TraceRow {
		t.Helper()
		if q.From.IsZero() {
			q.From, q.To = from, to
		}
		if q.Limit == 0 {
			q.Limit = 50
		}
		rows, err := s.SearchTraces(ctx(), q)
		must(t, err)
		return rows
	}
	all := search(store.TraceQuery{})
	if len(all) != 10 {
		t.Fatalf("traces = %d, want 10", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i].Start > all[i-1].Start {
			t.Fatalf("not newest first: %d", i)
		}
	}
	for _, r := range all {
		if bytes.Equal(r.TraceID, tid(3)) && (r.Spans != 2 || r.Errors != 1 || r.RootService != "api" || r.RootName != "GET /item/3" ||
			r.Start != start.Add(3*time.Hour).UnixNano() || r.End != r.Start+4*int64(time.Millisecond)) {
			t.Errorf("trace 3 = %+v", r)
		}
	}
	// Over the whole range trace 3 appears once with both summaries'
	// spans and errors. (Which summary's start and root are reported for a
	// trace stored in several periods is backend-defined.)
	wide := search(store.TraceQuery{From: start, To: start.Add(48 * time.Hour)})
	n3 := 0
	for _, r := range wide {
		if bytes.Equal(r.TraceID, tid(3)) {
			n3++
			if r.Spans != 3 || r.Errors != 2 {
				t.Errorf("merged trace 3 = %+v", r)
			}
		}
	}
	if len(wide) != 10 || n3 != 1 {
		t.Errorf("wide search: %d traces, trace 3 %d times", len(wide), n3)
	}
	if got := search(store.TraceQuery{Limit: 3}); len(got) != 3 || !bytes.Equal(got[0].TraceID, tid(9)) {
		t.Errorf("limit 3 = %d, first %s", len(got), got[0].TraceID)
	}
	if got := search(store.TraceQuery{ErrorsOnly: true}); len(got) != 4 {
		t.Errorf("errors only = %d, want 4", len(got))
	}
	if got := search(store.TraceQuery{MinDuration: 8 * time.Millisecond}); len(got) != 3 {
		t.Errorf("min duration = %d, want 3", len(got))
	}
	if got := search(store.TraceQuery{Name: "get /item/1*"}); len(got) != 1 {
		t.Errorf("name glob = %d, want 1", len(got))
	}
	if got := search(store.TraceQuery{RootService: "db"}); len(got) != 0 {
		t.Errorf("root service db = %d", len(got))
	}
	if got := search(store.TraceQuery{Service: "db"}); len(got) != 9 {
		t.Errorf("any span in db = %d, want 9", len(got))
	}
	slow := search(store.TraceQuery{SortByDuration: true, Limit: 2})
	if len(slow) != 2 || !bytes.Equal(slow[0].TraceID, tid(9)) || !bytes.Equal(slow[1].TraceID, tid(8)) {
		t.Errorf("slowest = %+v", slow)
	}

	spans, err := s.TraceSpans(ctx(), tid(3))
	must(t, err)
	if len(spans) != 3 {
		t.Fatalf("trace 3 spans = %d", len(spans))
	}
	var child store.SpanRow
	for _, sp := range spans {
		if string(sp.SpanID) == "child000" {
			child = sp
		}
	}
	if child.Service != "db" || child.Name != "SELECT" || child.Kind != 3 || string(child.ParentSpanID) != "root0000" || child.Peer != "postgresql" ||
		child.Events != `[{"name":"x"}]` || child.Attrs != "" || child.ResourceID != rid || !bytes.Equal(child.TraceID, tid(3)) {
		t.Errorf("child span = %+v", child)
	}
	if none, err := s.TraceSpans(ctx(), tid(99)); err != nil || len(none) != 0 {
		t.Errorf("unknown trace = %v, %v", none, err)
	}

	failing, err := s.FailingTraceIDs(ctx(), "api", from, to, 10)
	must(t, err)
	// root errors: 0, 3, 6, 9; trace 4 has a 503 CLIENT span in api.
	if len(failing) != 5 || !bytes.Equal(failing[0], tid(9)) {
		t.Errorf("failing = %q", failing)
	}
	if f2, _ := s.FailingTraceIDs(ctx(), "api", from, to, 2); len(f2) != 2 {
		t.Errorf("failing max 2 = %d", len(f2))
	}
}
