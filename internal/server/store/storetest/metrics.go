package storetest

import (
	"errors"
	"math"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

func testSpanQueries(t *testing.T, s store.TelemetryStore) {
	rid := resource(t, s, "shop-web", "h", "", map[string]string{"telemetry.sdk.name": "nex-rum"})
	start := base().Add(22 * time.Hour)
	b := &store.Batch{}
	browsers := []string{"Firefox", "Chrome", "Chrome", ""}
	for i := range 8 { // 8 page views over 4 hours, crossing midnight
		st := start.Add(time.Duration(i) * 30 * time.Minute).UnixNano()
		attrs := `{"os.name":"Linux","device.type":"desktop"}`
		if br := browsers[i%4]; br != "" {
			attrs = `{"browser.name":"` + br + `","os.name":"Linux","device.type":"desktop"}`
		}
		b.Spans = append(b.Spans, store.SpanRow{
			TraceID: tid(i), SpanID: []byte("page0000"), Service: "shop-web", Name: "/p/:id", Kind: 1, Start: st,
			Dur: int64(i+1) * int64(time.Millisecond), ResourceID: rid, Attrs: attrs,
		})
		if i%2 == 0 { // backend span joined the page's trace
			b.Spans = append(b.Spans, store.SpanRow{TraceID: tid(i), SpanID: []byte("back0000"), ParentSpanID: []byte("page0000"), Service: "api", Name: "GET", Kind: 2, Start: st + 1, Dur: 1, ResourceID: rid})
		}
	}
	// Not page views: another kind, another service.
	b.Spans = append(b.Spans, store.SpanRow{TraceID: tid(20), SpanID: []byte("fetch000"), Service: "shop-web", Name: "GET /api", Kind: 3, Start: start.UnixNano(), Dur: 1e9, ResourceID: rid})
	write(t, s, b)
	from, to := start, start.Add(4*time.Hour)

	q := store.SpanQuery{Service: "shop-web", Kind: 1, From: from, To: to, Keys: []string{"browser.name", "os.name"}, AttrKey: "browser.name", Limit: 3}
	counts := map[[2]string]int64{}
	must(t, s.SpanAttrCounts(ctx(), q, func(v []string, n int64) { counts[[2]string{v[0], v[1]}] += n }))
	want := map[[2]string]int64{{"Firefox", "Linux"}: 2, {"Chrome", "Linux"}: 4, {"", "Linux"}: 2}
	if len(counts) != len(want) {
		t.Errorf("attr counts = %v", counts)
	}
	for k, n := range want {
		if counts[k] != n {
			t.Errorf("attr counts = %v, want %v", counts, want)
			break
		}
	}

	slow, err := s.SlowestSpans(ctx(), q)
	must(t, err)
	sort.Slice(slow, func(i, j int) bool { return slow[i].Dur > slow[j].Dur })
	if len(slow) < 3 {
		t.Fatalf("slowest = %d, want at least the limit", len(slow))
	}
	for i, wantDur := range []int64{8, 7, 6} {
		if slow[i].Dur != wantDur*int64(time.Millisecond) {
			t.Fatalf("slowest[%d] = %+v", i, slow[i])
		}
	}
	// i=7: Chrome (7%4=3 -> ""), not linked; i=6: Chrome, linked.
	if s7, s6 := slow[0], slow[1]; s7.Attr != "" || s7.Linked || s6.Attr != "Chrome" || !s6.Linked || s6.Name != "/p/:id" ||
		s6.Start != start.Add(3*time.Hour).UnixNano() || string(s6.TraceID) != string(tid(6)) {
		t.Errorf("slowest = %+v, %+v", s7, s6)
	}
}

func testMetricSeries(t *testing.T, s store.TelemetryStore) {
	r1 := resource(t, s, "api", "h1", "c1", nil)
	r2 := resource(t, s, "web", "h2", "", nil)
	id := func(sr store.Series) int64 {
		t.Helper()
		v, err := s.SeriesID(ctx(), sr)
		must(t, err)
		return v
	}
	a := id(store.Series{Name: "http.requests", Type: store.MetricSum, Temporality: 2, Monotonic: true, Unit: "1", ResourceID: r1, Service: "api", Labels: map[string]string{"route": "/a"}})
	if again := id(store.Series{Name: "http.requests", Type: store.MetricSum, Temporality: 2, Monotonic: true, Unit: "1", ResourceID: r1, Service: "api", Labels: map[string]string{"route": "/a"}}); again != a {
		t.Fatal("series id not stable")
	}
	b := id(store.Series{Name: "http.requests", Type: store.MetricSum, Temporality: 2, Monotonic: true, Unit: "1", ResourceID: r2, Service: "web", Labels: map[string]string{"route": "/a"}})
	c := id(store.Series{Name: "cpu", Type: store.MetricGauge, Unit: "%", ResourceID: r2, Service: "web"})
	d := id(store.Series{Name: "cpu", Type: store.MetricGauge, Unit: "1", ResourceID: r1, Service: "api"})
	if a == b || b == c || c == d {
		t.Fatal("distinct series share an id")
	}

	got, err := s.FindSeries(ctx(), store.SeriesFilter{Names: []string{"http.requests", "cpu"}})
	must(t, err)
	if len(got) != 4 || !slices.IsSortedFunc(got, func(x, y store.SeriesInfo) int { return int(x.ID - y.ID) }) {
		t.Fatalf("FindSeries = %+v", got)
	}
	for _, si := range got {
		if si.Labels == nil {
			t.Errorf("series %d: nil labels", si.ID)
		}
		if si.ID == a && (si.Name != "http.requests" || si.Type != store.MetricSum || si.Temporality != 2 || !si.Monotonic ||
			si.Unit != "1" || si.ResourceID != r1 || si.Service != "api" || si.Labels["route"] != "/a") {
			t.Errorf("series a = %+v", si)
		}
	}
	got, err = s.FindSeries(ctx(), store.SeriesFilter{Names: []string{"cpu"}, Service: "web"})
	must(t, err)
	if len(got) != 1 || got[0].ID != c {
		t.Errorf("FindSeries(cpu, web) = %+v", got)
	}
	must(t, s.FlushMeta(ctx()))
	got, err = s.FindSeries(ctx(), store.SeriesFilter{Names: []string{"cpu"}, SeenSince: time.Now().Add(time.Hour).UnixNano()})
	must(t, err)
	if len(got) != 0 {
		t.Errorf("SeenSince in the future = %+v", got)
	}

	names, err := s.MetricNames(ctx(), "")
	must(t, err)
	// cpu has two units: one row each.
	if len(names) != 3 || names[0].Name != "cpu" || names[2].Name != "http.requests" || names[2].Type != store.MetricSum {
		t.Fatalf("MetricNames = %+v", names)
	}
	svcs := slices.Clone(names[2].Services)
	slices.Sort(svcs)
	if !slices.Equal(svcs, []string{"api", "web"}) {
		t.Errorf("http.requests services = %v", svcs)
	}
	names, err = s.MetricNames(ctx(), "web")
	must(t, err)
	if len(names) != 2 {
		t.Errorf("MetricNames(web) = %+v", names)
	}
	cat, err := s.MetricCatalog(ctx())
	must(t, err)
	// One row per (name, type); unit is the maximum ("1" > "%" bytewise).
	if len(cat) != 2 || cat[0].Name != "cpu" || cat[0].Type != store.MetricGauge || cat[0].Unit != "1" || cat[0].Monotonic ||
		cat[1].Name != "http.requests" || !cat[1].Monotonic {
		t.Errorf("MetricCatalog = %+v", cat)
	}
}

func testPoints(t *testing.T, s store.TelemetryStore) {
	day := base()
	b := &store.Batch{}
	// Series 1 and 2: a point per hour for 48h.
	for h := range 48 {
		ts := day.Add(time.Duration(h) * time.Hour).UnixMilli()
		b.Points = append(b.Points, store.PointRow{SeriesID: 1, TS: ts, Value: float64(h)}, store.PointRow{SeriesID: 2, TS: ts, Value: -float64(h)})
	}
	write(t, s, b)
	// Rewriting a point replaces it.
	write(t, s, &store.Batch{Points: []store.PointRow{{SeriesID: 1, TS: day.Add(5 * time.Hour).UnixMilli(), Value: 500}}})

	from, to := day.Add(2*time.Hour).UnixMilli(), day.Add(30*time.Hour).UnixMilli()
	var rows []store.PointRow
	must(t, s.ScanPoints(ctx(), store.PointQuery{SeriesIDs: []int64{1}, From: from, To: to, Ordered: true}, func(p store.PointRow) error {
		rows = append(rows, p)
		return nil
	}))
	assertAscendingPerPeriod(t, rows)
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].TS < rows[j].TS })
	if len(rows) != 28 || rows[0].TS != from || rows[27].TS != to-3_600_000 {
		t.Fatalf("points [2h, 30h) = %d, first %+v", len(rows), rows[0])
	}
	if rows[3].Value != 500 {
		t.Errorf("rewritten point = %v", rows[3].Value)
	}

	n := 0
	must(t, s.ScanPoints(ctx(), store.PointQuery{SeriesIDs: []int64{1, 2}, From: from, To: to}, func(store.PointRow) error { n++; return nil }))
	if n != 56 {
		t.Errorf("two series = %d", n)
	}
	// The callback's error stops the scan.
	calls := 0
	err := s.ScanPoints(ctx(), store.PointQuery{SeriesIDs: []int64{1}, From: from, To: to}, func(store.PointRow) error { calls++; return errStop })
	if !errors.Is(err, errStop) || calls != 1 {
		t.Errorf("stop: err %v after %d calls", err, calls)
	}
}

// assertAscendingPerPeriod checks rows ascend within each UTC day (the
// ordering guarantee of Ordered scans).
func assertAscendingPerPeriod(t *testing.T, rows []store.PointRow) {
	t.Helper()
	last := map[int64]int64{}
	for _, r := range rows {
		d := r.TS / 86_400_000
		if p, ok := last[d]; ok && r.TS < p {
			t.Fatalf("rows not ascending within a day")
		}
		last[d] = r.TS
	}
}

func testHistograms(t *testing.T, s store.TelemetryStore) {
	day := base()
	b := &store.Batch{}
	for h := range 30 {
		ts := day.Add(time.Duration(h) * time.Hour).UnixMilli()
		bounds := `[1,5,10]`
		if h >= 24 {
			bounds = `[2,4]` // the bounds changed on day 2
		}
		b.Hists = append(b.Hists, store.HistRow{SeriesID: 7, TS: ts, Count: int64(h), Sum: float64(h) * 2, Bounds: bounds, Counts: `[1,2,3,4]`})
	}
	write(t, s, b)
	var rows []store.HistRow
	must(t, s.ScanHistograms(ctx(), store.PointQuery{SeriesIDs: []int64{7}, From: day.Add(20 * time.Hour).UnixMilli(), To: day.Add(26 * time.Hour).UnixMilli(), Ordered: true},
		func(h store.HistRow) error { rows = append(rows, h); return nil }))
	if len(rows) != 6 {
		t.Fatalf("hist rows = %d", len(rows))
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].TS < rows[j].TS })
	if r := rows[0]; r.SeriesID != 7 || r.Count != 20 || r.Sum != 40 || r.Bounds != `[1,5,10]` || r.Counts != `[1,2,3,4]` {
		t.Errorf("hist row = %+v", r)
	}
	bounds, err := s.HistogramBounds(ctx(), []int64{7, 8}, day.Add(25*time.Hour).UnixMilli(), day.Add(26*time.Hour).UnixMilli())
	must(t, err)
	if len(bounds) != 1 || !slices.Equal(bounds[7], []float64{2, 4}) {
		t.Errorf("bounds = %v", bounds)
	}
}

// ------------------------------------------------------------- rollups ---

func sk(vals ...float64) *sketch.Sketch {
	s := sketch.New()
	for _, v := range vals {
		s.Add(v)
	}
	return s
}

func testMergeRollups(t *testing.T, s store.TelemetryStore) {
	m0 := base().Add(23*time.Hour + 59*time.Minute).Unix() // last minute of a day
	m1 := m0 + 60                                          // first minute of the next
	first := &store.Rollups{
		RED: []store.REDCell{
			{TS: m0, A: "api", B: "GET /", Calls: 2, Errors: 1, DurSum: 30, Sketch: sk(10, 20)},
			{TS: m1, A: "api", B: "GET /", Calls: 1, DurSum: 5, Sketch: sk(5)},
			{TS: m1, A: "web", B: "GET /x", Calls: 1, DurSum: 1, Sketch: sk(1)},
		},
		Edges:   []store.REDCell{{TS: m0, A: "api", B: "db", Calls: 3, DurSum: 3, Sketch: sk(1, 1, 1)}},
		Metrics: []store.MetricCell{{TS: m0, SeriesID: 9, Min: 1, Max: 5, Sum: 6, Count: 2, Last: 5}},
		Errors:  []store.ErrorCell{{TS: m0, Service: "api", FP: 11, Sev: 13, Count: 2}},
	}
	must(t, s.MergeRollups(ctx(), first))
	// Late data for the same minute adds up.
	must(t, s.MergeRollups(ctx(), &store.Rollups{
		RED:     []store.REDCell{{TS: m0, A: "api", B: "GET /", Calls: 1, Errors: 1, DurSum: 100, Sketch: sk(100)}},
		Edges:   []store.REDCell{{TS: m0, A: "api", B: "db", Calls: 1, Errors: 1, DurSum: 2, Sketch: sk(2)}},
		Metrics: []store.MetricCell{{TS: m0, SeriesID: 9, Min: 0, Max: 3, Sum: 3, Count: 1, Last: 3}},
		Errors:  []store.ErrorCell{{TS: m0, Service: "api", FP: 11, Sev: 17, Count: 1}},
	}))
	must(t, s.MergeRollups(ctx(), &store.Rollups{})) // empty

	scan := func(q store.REDQuery) []store.REDRow {
		t.Helper()
		var out []store.REDRow
		must(t, s.ScanRED(ctx(), q, func(r store.REDRow) error { out = append(out, r); return nil }))
		sort.Slice(out, func(i, j int) bool {
			if out[i].TS != out[j].TS {
				return out[i].TS < out[j].TS
			}
			return out[i].A+out[i].B < out[j].A+out[j].B
		})
		return out
	}
	all := store.REDQuery{Table: store.REDServices, From: m0, To: m1 + 60, WithSketch: true}
	rows := scan(all)
	if len(rows) != 3 {
		t.Fatalf("red rows = %+v", rows)
	}
	r := rows[0]
	if r.TS != m0 || r.A != "api" || r.B != "GET /" || r.Calls != 3 || r.Errors != 2 || r.DurSum != 130 {
		t.Errorf("merged red = %+v", r)
	}
	if got := sketch.Decode(r.Sketch); got.Count() != 3 || math.Abs(got.Quantile(1)-100) > 2 {
		t.Errorf("merged sketch: count %d max %v", got.Count(), got.Quantile(1))
	}
	q := all
	q.A = ptr("api")
	if got := scan(q); len(got) != 2 {
		t.Errorf("A=api: %d rows", len(got))
	}
	q.B = ptr("GET /x")
	if got := scan(q); len(got) != 0 {
		t.Errorf("A=api B=GET /x: %d rows", len(got))
	}
	q = all
	q.A = ptr("")
	if got := scan(q); len(got) != 0 {
		t.Errorf(`A="" must match only an empty key: %d rows`, len(got))
	}
	q = all
	q.From, q.To = m1, m1+60
	if got := scan(q); len(got) != 2 || got[0].TS != m1 {
		t.Errorf("[m1, m1+60): %+v", got)
	}
	q = all
	q.WithSketch = false
	if got := scan(q); got[0].Sketch != nil {
		t.Errorf("sketch without WithSketch")
	}
	edges := scan(store.REDQuery{Table: store.REDEdges, From: m0, To: m1 + 60, WithSketch: true})
	if len(edges) != 1 || edges[0].A != "api" || edges[0].B != "db" || edges[0].Calls != 4 || edges[0].Errors != 1 || edges[0].DurSum != 5 {
		t.Errorf("edges = %+v", edges)
	}
	pairs, err := s.REDPairs(ctx(), all)
	must(t, err)
	if len(pairs) != 2 || pairs[0] != [2]string{"api", "GET /"} || pairs[1] != [2]string{"web", "GET /x"} {
		t.Errorf("pairs = %v", pairs)
	}
	q = all
	q.A = ptr("web")
	if pairs, _ := s.REDPairs(ctx(), q); len(pairs) != 1 {
		t.Errorf("pairs(web) = %v", pairs)
	}

	var mrows []store.MetricRollupRow
	must(t, s.ScanMetricRollups(ctx(), store.MetricRollupQuery{SeriesIDs: []int64{9}, From: m0, To: m1}, func(r store.MetricRollupRow) error {
		mrows = append(mrows, r)
		return nil
	}))
	if len(mrows) != 1 || mrows[0] != (store.MetricRollupRow{SeriesID: 9, TS: m0, Min: 0, Max: 5, Sum: 9, Count: 3, Last: 3}) {
		t.Errorf("merged metric rollup = %+v", mrows)
	}
	var ec []store.ErrorCountRow
	must(t, s.ErrorCounts(ctx(), store.ErrorCountQuery{From: m0, To: m1}, func(r store.ErrorCountRow) error { ec = append(ec, r); return nil }))
	if len(ec) != 1 || ec[0].Count != 3 || ec[0].Sev != 17 || ec[0].TS != m0 || ec[0].LastTS != m0 {
		t.Errorf("merged error counts = %+v", ec)
	}
}

func testPutRollups(t *testing.T, s store.TelemetryStore) {
	h := base().Add(5 * time.Hour).Unix()
	put := func(calls uint64, count int64) {
		t.Helper()
		must(t, s.PutRollups(ctx(), store.Res1h, &store.Rollups{
			RED:     []store.REDCell{{TS: h, A: "api", B: "op", Calls: calls, DurSum: 1, Sketch: sk(1)}},
			Edges:   []store.REDCell{{TS: h, A: "api", B: "db", Calls: calls, Sketch: sk(1)}},
			Metrics: []store.MetricCell{{TS: h, SeriesID: 3, Min: 1, Max: 2, Sum: 3, Count: count, Last: 2}},
			Errors:  []store.ErrorCell{{TS: h, Service: "api", FP: 5, Sev: 17, Count: count}},
		}))
	}
	put(10, 4)
	put(7, 2) // rebuilt hour: replaces
	var red []store.REDRow
	must(t, s.ScanRED(ctx(), store.REDQuery{Table: store.REDServices, Resolution: store.Res1h, From: h, To: h + 3600}, func(r store.REDRow) error {
		red = append(red, r)
		return nil
	}))
	if len(red) != 1 || red[0].Calls != 7 {
		t.Errorf("1h red = %+v", red)
	}
	// Nothing at 1-minute resolution.
	n := 0
	must(t, s.ScanRED(ctx(), store.REDQuery{Table: store.REDServices, From: h, To: h + 3600}, func(store.REDRow) error { n++; return nil }))
	if n != 0 {
		t.Errorf("1m rows after PutRollups(1h): %d", n)
	}
	var m []store.MetricRollupRow
	must(t, s.ScanMetricRollups(ctx(), store.MetricRollupQuery{Resolution: store.Res1h, AllSeries: true, From: h, To: h + 1}, func(r store.MetricRollupRow) error {
		m = append(m, r)
		return nil
	}))
	if len(m) != 1 || m[0].Count != 2 {
		t.Errorf("1h metric = %+v", m)
	}
	var ec []store.ErrorCountRow
	must(t, s.ErrorCounts(ctx(), store.ErrorCountQuery{Resolution: store.Res1h, From: h, To: h + 1}, func(r store.ErrorCountRow) error {
		ec = append(ec, r)
		return nil
	}))
	if len(ec) != 1 || ec[0].Count != 2 {
		t.Errorf("1h errors = %+v", ec)
	}
}

func testErrorCounts(t *testing.T, s store.TelemetryStore) {
	m := base().Add(23 * time.Hour).Unix()
	var cells []store.ErrorCell
	for i := range 120 { // two hours of minutes, crossing midnight
		ts := m + int64(i)*60
		cells = append(cells, store.ErrorCell{TS: ts, Service: "api", FP: 1, Sev: 13 + int32(i%5), Count: 1})
		if i%10 == 0 {
			cells = append(cells, store.ErrorCell{TS: ts, Service: "web", FP: 2, Sev: 17, Count: 3})
		}
	}
	must(t, s.MergeRollups(ctx(), &store.Rollups{Errors: cells}))
	type key struct {
		svc string
		fp  int64
	}
	type tot struct {
		count       int64
		sev         int32
		first, last int64
	}
	totals := func(q store.ErrorCountQuery) map[key]tot {
		t.Helper()
		out := map[key]tot{}
		must(t, s.ErrorCounts(ctx(), q, func(r store.ErrorCountRow) error {
			k := key{r.Service, r.FP}
			c, ok := out[k]
			if !ok {
				c = tot{first: r.TS, last: r.LastTS}
			}
			c.count += r.Count
			c.sev = max(c.sev, r.Sev)
			c.first, c.last = min(c.first, r.TS), max(c.last, r.LastTS)
			out[k] = c
			return nil
		}))
		return out
	}
	for _, grouped := range []bool{false, true} {
		got := totals(store.ErrorCountQuery{From: m, To: m + 7200, Totals: grouped})
		if a := got[key{"api", 1}]; len(got) != 2 || a.count != 120 || a.sev != 17 || a.first != m || a.last != m+119*60 {
			t.Errorf("totals=%v: %+v", grouped, got)
		}
		if w := got[key{"web", 2}]; w.count != 36 {
			t.Errorf("totals=%v web: %+v", grouped, w)
		}
	}
	got := totals(store.ErrorCountQuery{From: m, To: m + 7200, Service: "web", Totals: true})
	if len(got) != 1 {
		t.Errorf("service filter: %+v", got)
	}
}

var errStop = errors.New("stop")
