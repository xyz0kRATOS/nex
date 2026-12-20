package promapi

import (
	"context"
	"math"
	"strings"
	"testing"
)

// memQuerier serves fixed series.
type memQuerier struct{ series []*rawSeries }

func (m *memQuerier) selectSeries(_ context.Context, p selectParams) ([]*rawSeries, error) {
	var out []*rawSeries
	for _, s := range m.series {
		if !s.lbls.matches(p.matchers) {
			continue
		}
		r := &rawSeries{lbls: s.lbls}
		for _, x := range s.samples {
			if x.t >= p.from && x.t <= p.to {
				r.samples = append(r.samples, x)
			}
		}
		if len(r.samples) > 0 {
			out = append(out, r)
		}
	}
	return out, nil
}

func ls(kv ...string) labels {
	m := map[string]string{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return labelsFromMap(m)
}

// series builds samples every stepS seconds from t=0 with the given values.
func series(l labels, stepS int64, vals ...float64) *rawSeries {
	r := &rawSeries{lbls: l}
	for i, v := range vals {
		r.samples = append(r.samples, sample{t: int64(i) * stepS * 1000, v: v, min: v, max: v})
	}
	return r
}

func evalAt(t *testing.T, q *memQuerier, query string, startS, endS, stepS int64) any {
	t.Helper()
	v, err := tryEval(q, query, startS, endS, stepS)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return v
}

func tryEval(q *memQuerier, query string, startS, endS, stepS int64) (any, error) {
	e, err := parseQuery(query)
	if err != nil {
		return nil, err
	}
	ev := &evaluator{
		ctx: context.Background(), q: q, start: startS * 1000, end: endS * 1000, step: stepS * 1000,
		lookback: defaultLookback, maxSeries: 1000, maxSamples: 1_000_000,
	}
	if ev.step == 0 {
		ev.step = 1
		ev.n = 1
	} else {
		ev.n = int((ev.end-ev.start)/ev.step) + 1
	}
	return ev.eval(e)
}

func vec(t *testing.T, v any) map[string][]float64 {
	t.Helper()
	vv, ok := v.(vectorVal)
	if !ok {
		t.Fatalf("not a vector: %T", v)
	}
	out := map[string][]float64{}
	for _, s := range vv {
		var vals []float64
		for i := range s.vals {
			if s.has[i] {
				vals = append(vals, s.vals[i])
			} else {
				vals = append(vals, math.NaN())
			}
		}
		out[string(must(s.lbls.MarshalJSON()))] = vals
	}
	return out
}

func must(b []byte, _ error) []byte { return b }

func near(a, b float64) bool {
	if math.IsNaN(a) || math.IsNaN(b) {
		return math.IsNaN(a) && math.IsNaN(b)
	}
	return math.Abs(a-b) < 1e-9*math.Max(1, math.Abs(b))
}

func TestRateAcrossCounterReset(t *testing.T) {
	// A counter scraped every 10s: +10 per scrape, resetting to 0 after 50.
	q := &memQuerier{series: []*rawSeries{series(ls(nameLabel, "c", "job", "a"), 10, 0, 10, 20, 30, 40, 50, 5, 15, 25)}}
	got := vec(t, evalAt(t, q, "increase(c[80s])", 80, 80, 0))
	// raw increase: 50 + (25 - 0) = 75 over 80s sampled; window (0,80] holds
	// samples 10..80 = 8 samples, 70s sampled, so 10,20,..,50,5,15,25:
	// 40 + 25 = 65; extrapolated to the 80s window start (~10s) -> 65*80/70.
	want := 65.0 * 80 / 70
	if v := got[`{"job":"a"}`]; len(v) != 1 || !near(v[0], want) {
		t.Fatalf("increase = %v, want %v", got, want)
	}
	got = vec(t, evalAt(t, q, "rate(c[80s])", 80, 80, 0))
	if v := got[`{"job":"a"}`][0]; !near(v, want/80) {
		t.Fatalf("rate = %v, want %v", v, want/80)
	}
	got = vec(t, evalAt(t, q, "irate(c[30s])", 60, 60, 0))
	if v := got[`{"job":"a"}`][0]; !near(v, 0.5) { // reset: 5 over 10s
		t.Fatalf("irate after reset = %v", v)
	}
	got = vec(t, evalAt(t, q, "resets(c[90s])", 80, 80, 0))
	if v := got[`{"job":"a"}`][0]; v != 1 {
		t.Fatalf("resets = %v", v)
	}
	got = vec(t, evalAt(t, q, "delta(c[20s])", 20, 20, 0))
	if v := got[`{"job":"a"}`][0]; !near(v, 20) {
		t.Fatalf("delta = %v", v)
	}
}

func TestRangeQuerySteps(t *testing.T) {
	q := &memQuerier{series: []*rawSeries{series(ls(nameLabel, "g", "i", "1"), 10, 1, 2, 3, 4, 5, 6)}}
	got := vec(t, evalAt(t, q, "g", 0, 60, 20))
	v := got[`{"__name__":"g","i":"1"}`]
	// steps 0,20,40,60: latest sample <= t (value 6 at t=50 for t=60)
	if len(v) != 4 || v[0] != 1 || v[1] != 3 || v[2] != 5 || v[3] != 6 {
		t.Fatalf("selector steps = %v", v)
	}
	// Lookback: nothing newer than 5 minutes is absent.
	got = vec(t, evalAt(t, q, "g", 400, 400, 0))
	if len(got) != 0 {
		t.Fatalf("stale sample returned: %v", got)
	}
	got = vec(t, evalAt(t, q, "g offset 20s", 60, 60, 0))
	if v := got[`{"__name__":"g","i":"1"}`]; v[0] != 5 {
		t.Fatalf("offset = %v", v)
	}
	for fn, want := range map[string]float64{
		"avg_over_time": 4.5, "min_over_time": 3, "max_over_time": 6, "sum_over_time": 18,
		"count_over_time": 4, "last_over_time": 6, "present_over_time": 1, "changes": 3,
	} {
		got := vec(t, evalAt(t, q, fn+"(g[40s])", 50, 50, 0))
		for _, v := range got {
			if v[0] != want {
				t.Errorf("%s = %v, want %v", fn, v[0], want)
			}
		}
	}
	if s := evalAt(t, q, "time()", 0, 20, 10).(scalarVal); s[2] != 20 {
		t.Fatalf("time() = %v", s)
	}
	if s := evalAt(t, q, "scalar(g)", 10, 10, 0).(scalarVal); s[0] != 2 {
		t.Fatalf("scalar() = %v", s)
	}
	got = vec(t, evalAt(t, q, "vector(3)", 0, 0, 0))
	if got["{}"][0] != 3 {
		t.Fatalf("vector() = %v", got)
	}
}

func TestHistogramQuantile(t *testing.T) {
	b := func(le string, v float64) *rawSeries {
		return series(ls(nameLabel, "h_bucket", "le", le, "svc", "a"), 10, v)
	}
	q := &memQuerier{series: []*rawSeries{b("0.1", 50), b("0.5", 80), b("1", 95), b("+Inf", 100)}}
	got := vec(t, evalAt(t, q, "histogram_quantile(0.9, h_bucket)", 0, 0, 0))
	// rank 90 falls in (0.5, 1]: 0.5 + 0.5*(10/15)
	if v := got[`{"svc":"a"}`]; len(v) != 1 || !near(v[0], 0.5+0.5*10/15) {
		t.Fatalf("p90 = %v", got)
	}
	got = vec(t, evalAt(t, q, "histogram_quantile(0.25, h_bucket)", 0, 0, 0))
	if v := got[`{"svc":"a"}`][0]; !near(v, 0.05) {
		t.Fatalf("p25 = %v", v)
	}
	got = vec(t, evalAt(t, q, "histogram_quantile(0.999, h_bucket)", 0, 0, 0))
	if v := got[`{"svc":"a"}`][0]; v != 1 {
		t.Fatalf("p99.9 = %v (highest finite bound)", v)
	}
	if bucketQuantile(0.5, []bucket{{1, 10}}) == bucketQuantile(0.5, []bucket{{1, 10}}) {
		t.Fatal("missing +Inf bucket must give NaN")
	}
	if !math.IsInf(bucketQuantile(2, []bucket{{1, 1}, {math.Inf(1), 2}}), 1) {
		t.Fatal("q > 1")
	}
}

func TestAggregation(t *testing.T) {
	q := &memQuerier{series: []*rawSeries{
		series(ls(nameLabel, "m", "job", "a", "inst", "1"), 10, 1),
		series(ls(nameLabel, "m", "job", "a", "inst", "2"), 10, 3),
		series(ls(nameLabel, "m", "job", "b", "inst", "1"), 10, 10),
	}}
	cases := map[string]map[string]float64{
		"sum(m)":                      {`{}`: 14},
		"sum by (job) (m)":            {`{"job":"a"}`: 4, `{"job":"b"}`: 10},
		"avg without (inst) (m)":      {`{"job":"a"}`: 2, `{"job":"b"}`: 10},
		"max by (inst) (m)":           {`{"inst":"1"}`: 10, `{"inst":"2"}`: 3},
		"min(m)":                      {`{}`: 1},
		"count by (job) (m)":          {`{"job":"a"}`: 2, `{"job":"b"}`: 1},
		"group(m)":                    {`{}`: 1},
		"stddev by (job) (m)":         {`{"job":"a"}`: 1, `{"job":"b"}`: 0},
		"quantile(0.5, m)":            {`{}`: 3},
		"topk(1, m)":                  {`{"__name__":"m","inst":"1","job":"b"}`: 10},
		"bottomk by (job) (1, m)":     {`{"__name__":"m","inst":"1","job":"a"}`: 1, `{"__name__":"m","inst":"1","job":"b"}`: 10},
		"sum by (job) (m) > 5":        {`{"job":"b"}`: 10},
		"sum by (job) (m) > bool 5":   {`{"job":"a"}`: 0, `{"job":"b"}`: 1},
		"m * 2 + 1":                   {`{"inst":"1","job":"a"}`: 3, `{"inst":"2","job":"a"}`: 7, `{"inst":"1","job":"b"}`: 21},
		"10 - m{job=\"b\"}":           {`{"inst":"1","job":"b"}`: 0},
		"1 < m":                       {`{"__name__":"m","inst":"2","job":"a"}`: 3, `{"__name__":"m","inst":"1","job":"b"}`: 10},
		"abs(-m{job=\"b\"})":          {`{"inst":"1","job":"b"}`: 10},
		"clamp_max(m, 2)":             {`{"inst":"1","job":"a"}`: 1, `{"inst":"2","job":"a"}`: 2, `{"inst":"1","job":"b"}`: 2},
		"clamp_min(m{inst=\"2\"}, 5)": {`{"inst":"2","job":"a"}`: 5},
		"round(m / 4, 0.5)":           {`{"inst":"1","job":"a"}`: 0.5, `{"inst":"2","job":"a"}`: 1, `{"inst":"1","job":"b"}`: 2.5},
	}
	for query, want := range cases {
		got := vec(t, evalAt(t, q, query, 0, 0, 0))
		if len(got) != len(want) {
			t.Errorf("%s: got %v, want %v", query, got, want)
			continue
		}
		for k, w := range want {
			if v, ok := got[k]; !ok || !near(v[0], w) {
				t.Errorf("%s: %s = %v, want %v (all: %v)", query, k, v, w, got)
			}
		}
	}
	if s := evalAt(t, q, "2 * 3 + 1", 0, 0, 0).(scalarVal); s[0] != 7 {
		t.Fatal("scalar arithmetic")
	}
	if s := evalAt(t, q, "2 > bool 1", 0, 0, 0).(scalarVal); s[0] != 1 {
		t.Fatal("scalar comparison")
	}
}

func TestBinaryMatching(t *testing.T) {
	q := &memQuerier{series: []*rawSeries{
		series(ls(nameLabel, "errors", "job", "a", "code", "500"), 10, 5),
		series(ls(nameLabel, "errors", "job", "b", "code", "500"), 10, 1),
		series(ls(nameLabel, "total", "job", "a"), 10, 50),
		series(ls(nameLabel, "total", "job", "b"), 10, 20),
		series(ls(nameLabel, "total", "job", "c"), 10, 7),
		series(ls(nameLabel, "dup", "job", "a", "x", "1"), 10, 1),
		series(ls(nameLabel, "dup", "job", "a", "x", "2"), 10, 1),
		series(ls(nameLabel, "other", "job", "a"), 10, 1),
	}}
	cases := map[string]map[string]float64{
		"errors / ignoring(code) total": {`{"job":"a"}`: 0.1, `{"job":"b"}`: 0.05},
		"errors / on(job) total":        {`{"job":"a"}`: 0.1, `{"job":"b"}`: 0.05},
		"errors / total":                {}, // label sets differ: no match
		"total and on(job) errors":      {`{"__name__":"total","job":"a"}`: 50, `{"__name__":"total","job":"b"}`: 20},
		"total unless on(job) errors":   {`{"__name__":"total","job":"c"}`: 7},
		"total{job=\"a\"} or total":     {`{"__name__":"total","job":"a"}`: 50, `{"__name__":"total","job":"b"}`: 20, `{"__name__":"total","job":"c"}`: 7},
		// one-to-one matching with on() keeps only the on() labels
		"total > on(job) (total * 0 + 10)": {`{"job":"a"}`: 50, `{"job":"b"}`: 20},
		"total > (total * 0 + 10)":         {`{"__name__":"total","job":"a"}`: 50, `{"__name__":"total","job":"b"}`: 20},
	}
	for query, want := range cases {
		got := vec(t, evalAt(t, q, query, 0, 0, 0))
		if len(got) != len(want) {
			t.Errorf("%s: got %v, want %v", query, got, want)
			continue
		}
		for k, w := range want {
			if v, ok := got[k]; !ok || !near(v[0], w) {
				t.Errorf("%s: %s = %v, want %v (all: %v)", query, k, v, w, got)
			}
		}
	}
	// many-to-many is rejected
	if _, err := tryEval(q, "total / on(job) dup", 0, 0, 0); err == nil || !strings.Contains(err.Error(), "many-to-many") {
		t.Errorf("many-to-many: %v", err)
	}
	if _, err := tryEval(q, "dup / on(job) total", 0, 0, 0); err == nil || !strings.Contains(err.Error(), "many-to-one") {
		t.Errorf("many-to-one: %v", err)
	}
	// dropping the name from two same-labelled series collides
	if _, err := tryEval(q, "abs({__name__=~\"total|other\", job=\"a\"})", 0, 0, 0); err == nil || !isLimit(err) {
		t.Errorf("duplicate labelset: %v", err)
	}
}

func TestLimits(t *testing.T) {
	var ss []*rawSeries
	for i := range 20 {
		ss = append(ss, series(ls(nameLabel, "m", "i", string(rune('a'+i))), 10, 1, 2, 3))
	}
	q := &memQuerier{series: ss}
	e, _ := parseQuery("sum(m)")
	ev := &evaluator{
		ctx: context.Background(), q: q, start: 0, end: 20000, step: 10000, n: 3,
		lookback: defaultLookback, maxSeries: 10, maxSamples: 1_000_000,
	}
	if _, err := ev.eval(e); err == nil || !isLimit(err) {
		t.Fatalf("series limit: %v", err)
	}
	ev = &evaluator{
		ctx: context.Background(), q: q, start: 0, end: 20000, step: 10000, n: 3,
		lookback: defaultLookback, maxSeries: 100, maxSamples: 50,
	}
	if _, err := ev.eval(e); err == nil || !isLimit(err) {
		t.Fatalf("sample limit: %v", err)
	}
	// Cancelled up front: a 1ns timeout only expires once its timer
	// goroutine runs, which a loaded machine can delay past a short sleep.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ev = &evaluator{ctx: ctx, q: q, n: 1, step: 1, lookback: defaultLookback, maxSeries: 100, maxSamples: 1000}
	if _, err := ev.eval(e); err == nil {
		t.Fatal("expired context not reported")
	}
}

func TestNameMapping(t *testing.T) {
	for in, want := range map[string]string{
		"http.server.duration":   "http_server_duration",
		"system.cpu.utilization": "system_cpu_utilization",
		"log.errors":             "log_errors",
		"already_ok:total":       "already_ok:total",
		"9lives":                 "_9lives",
		"a-b/c":                  "a_b_c",
		"":                       "_",
	} {
		if got := promName(in); got != want {
			t.Errorf("promName(%q) = %q, want %q", in, got, want)
		}
	}
	if promLabel("k8s.pod:name") != "k8s_pod_name" {
		t.Error("label colon")
	}
	e := &entry{prom: "http_server_duration", otel: []string{"http.server.duration"}, kind: kindPlain}
	for q, want := range map[string]bool{
		`http_server_duration`:          true,
		`{"http.server.duration"}`:      true,
		`{__name__=~"http_server_.*"}`:  true,
		`{__name__=~"http\\.server.*"}`: true,
		`other`:                         false,
	} {
		vs, err := parseSelector(q)
		if err != nil {
			t.Fatal(err)
		}
		if got := e.matchesName(vs.matchers); got != want {
			t.Errorf("%s matches = %v", q, got)
		}
	}
}
