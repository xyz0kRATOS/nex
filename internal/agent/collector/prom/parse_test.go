package prom

import (
	"errors"
	"math"
	"strings"
	"testing"
)

const promText = `# HELP http_requests_total Total requests.\nSecond line \\ backslash
# TYPE http_requests_total counter
http_requests_total{method="GET",code="200"} 1027 1395066363000
http_requests_total{method="POST",code="500"} 3
# A plain comment
# HELP rpc_duration_seconds RPC latency.
# TYPE rpc_duration_seconds histogram
rpc_duration_seconds_bucket{le="0.05"} 24054
rpc_duration_seconds_bucket{le="0.1"} 33444
rpc_duration_seconds_bucket{le="+Inf"} 144320
rpc_duration_seconds_sum 53423
rpc_duration_seconds_count 144320
# TYPE go_gc_duration_seconds summary
go_gc_duration_seconds{quantile="0.5"} 0.000107
go_gc_duration_seconds{quantile="1"} NaN
go_gc_duration_seconds_sum 0.0254
go_gc_duration_seconds_count 9
# TYPE temperature gauge
temperature{room="a \"b\" \\ c\nd"} -12.5e-1
untyped_metric 42

weird_spacing	{ a = "1" , }	7
`

func TestParsePrometheus(t *testing.T) {
	fams, err := Parse([]byte(promText), false)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*Family{}
	for _, f := range fams {
		byName[f.Name] = f
	}
	c := byName["http_requests_total"]
	if c == nil || c.Type != Counter || len(c.Samples) != 2 {
		t.Fatalf("counter = %+v", c)
	}
	if c.Help != "Total requests.\nSecond line \\ backslash" {
		t.Errorf("help = %q", c.Help)
	}
	if s := c.Samples[0]; s.Value != 1027 || s.TimestampMs != 1395066363000 || s.Labels[0] != (Label{"method", "GET"}) {
		t.Errorf("sample = %+v", s)
	}
	h := byName["rpc_duration_seconds"]
	if h == nil || h.Type != Histogram || len(h.Samples) != 5 {
		t.Fatalf("histogram = %+v", h)
	}
	if !math.IsInf(h.Samples[2].Value, 0) && h.Samples[2].Labels[0].Value != "+Inf" {
		t.Errorf("+Inf bucket = %+v", h.Samples[2])
	}
	s := byName["go_gc_duration_seconds"]
	if s == nil || s.Type != Summary || len(s.Samples) != 4 || !math.IsNaN(s.Samples[1].Value) {
		t.Fatalf("summary = %+v", s)
	}
	g := byName["temperature"]
	if g == nil || g.Samples[0].Labels[0].Value != "a \"b\" \\ c\nd" || g.Samples[0].Value != -1.25 {
		t.Fatalf("gauge = %+v", g)
	}
	if u := byName["untyped_metric"]; u == nil || u.Type != Untyped || u.Samples[0].Value != 42 {
		t.Fatalf("untyped = %+v", u)
	}
	if w := byName["weird_spacing"]; w == nil || w.Samples[0].Labels[0] != (Label{"a", "1"}) || w.Samples[0].Value != 7 {
		t.Fatalf("spacing = %+v", w)
	}
}

const omText = `# TYPE requests counter
# UNIT requests requests
# HELP requests Requests.
requests_total{path="/"} 5 1700000000.5 # {trace_id="abc"} 1 1700000000.1
requests_created{path="/"} 1699999999
# TYPE build info
build_info{version="1.2"} 1
# TYPE state stateset
state{state="ready"} 1
# TYPE size unknown
size 3
{"my.dotted.metric", "service.name"="x"} 9
# EOF
this is ignored after EOF
`

func TestParseOpenMetrics(t *testing.T) {
	fams, err := Parse([]byte(omText), true)
	if err != nil {
		t.Fatal(err)
	}
	f := fams[0]
	if f.Name != "requests" || f.Type != Counter || f.Unit != "requests" || len(f.Samples) != 2 {
		t.Fatalf("counter = %+v", f)
	}
	if f.Samples[0].TimestampMs != 1700000000500 {
		t.Errorf("OM timestamp = %d", f.Samples[0].TimestampMs)
	}
	names := []string{}
	for _, f := range fams {
		names = append(names, f.Name+":"+string(f.Type))
	}
	want := "requests:counter build:info state:stateset size:untyped my.dotted.metric:untyped"
	if got := strings.Join(names, " "); got != want {
		t.Errorf("families = %s", got)
	}
	last := fams[len(fams)-1]
	if last.Samples[0].Labels[0] != (Label{"service.name", "x"}) {
		t.Errorf("quoted label = %+v", last.Samples[0])
	}
}

func TestParseMalformed(t *testing.T) {
	for _, in := range []string{
		`metric{a="1"`,          // unterminated
		`metric{a="1} 3`,        // unterminated value
		`metric{a=1} 3`,         // unquoted value
		`metric{a="1",a="2"} 3`, // duplicate
		`metric{1a="x"} 3`,      // bad label name
		`metric`,                // no value
		`metric abc`,            // bad value
		`metric 1 2 3`,          // too many fields
		`metric 1 notatime`,     // bad timestamp
		`metric{a="\`,           // bad escape
		`{} 1`,                  // no name
		`# TYPE m bogus`,        // bad type
		`# TYPE`,                // malformed
		"m 1\n# TYPE m gauge",   // TYPE after samples
		`metric{a="1"}3`,        // no space
		`{"n", a="b", "x"} 1`,   // name twice
		`m{"q"} 1`,              // name given twice
		`metric{a="1" b="2"} 1`, // missing comma
		`metric{a "1"} 1`,       // missing =
	} {
		_, err := Parse([]byte(in), false)
		var pe *ParseError
		if !errors.As(err, &pe) {
			t.Errorf("Parse(%q) = %v, want ParseError", in, err)
		}
	}
	if _, err := Parse([]byte("x 1 1.5"), true); err != nil {
		t.Errorf("OpenMetrics float timestamp: %v", err)
	}
	if _, err := Parse([]byte("x 1 1.5"), false); err == nil {
		t.Error("Prometheus text needs integer millisecond timestamps")
	}
	if _, err := Parse([]byte("x 1 NaN"), true); err == nil {
		t.Error("NaN timestamp should fail")
	}
}

func TestParseSpecialValues(t *testing.T) {
	fams, err := Parse([]byte("a +Inf\nb -Inf\nc NaN\nd 1e3\ne Inf\n"), false)
	if err != nil {
		t.Fatal(err)
	}
	v := func(i int) float64 { return fams[i].Samples[0].Value }
	if !math.IsInf(v(0), 1) || !math.IsInf(v(1), -1) || !math.IsNaN(v(2)) || v(3) != 1000 || !math.IsInf(v(4), 1) {
		t.Fatalf("values: %v %v %v %v", v(0), v(1), v(2), v(3))
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(promText), false)
	f.Add([]byte(omText), true)
	f.Fuzz(func(_ *testing.T, data []byte, om bool) { _, _ = Parse(data, om) })
}
