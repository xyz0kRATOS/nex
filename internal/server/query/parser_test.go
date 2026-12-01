package query

import (
	"encoding/hex"
	"reflect"
	"testing"
)

func TestParse(t *testing.T) {
	_, err := Parse(`service:checkout svc:pay* level:>=warn "payment declined" timeout -retry -service:noisy trace_id:4BF92F3577B34DA6A3CE929D0E0E4736 attr.http.route:/pay -attr.env:dev host:web-1 error:`)
	if err == nil {
		t.Fatal("empty value after colon should fail")
	}
	f, err := Parse(`service:checkout svc:pay* level:>=warn "payment declined" timeout -retry -service:noisy trace_id:4BF92F3577B34DA6A3CE929D0E0E4736 attr.http.route:/pay -attr.env:dev host:web-1 "error: x"`)
	if err != nil {
		t.Fatal(err)
	}
	want := Filter{
		Services: []string{"checkout", "pay*"}, NotServices: []string{"noisy"},
		MinSev: 13, Hosts: []string{"web-1"},
		Attrs:    []AttrFilter{{Key: "http.route", Value: "/pay"}, {Key: "env", Value: "dev", Neg: true}},
		Words:    []string{"payment declined", "timeout", "error: x"},
		NotWords: []string{"retry"},
	}
	want.TraceID, _ = hex.DecodeString("4bf92f3577b34da6a3ce929d0e0e4736")
	if !reflect.DeepEqual(f, want) {
		t.Fatalf("got  %+v\nwant %+v", f, want)
	}
	expr, ok := f.FTS()
	if !ok || expr != `"payment declined" AND "timeout" AND "error: x" NOT "retry"` {
		t.Fatalf("fts = %q", expr)
	}
}

func TestParseLevels(t *testing.T) {
	cases := map[string][2]int32{
		"level:error": {17, 20}, "level:>=warn": {13, 0}, "lvl:<=info": {0, 12}, "level:>info": {13, 0}, "level:<error": {0, 16},
	}
	for in, want := range cases {
		f, err := Parse(in)
		if err != nil || f.MinSev != want[0] || f.MaxSev != want[1] {
			t.Errorf("%s -> %d..%d (%v), want %v", in, f.MinSev, f.MaxSev, err, want)
		}
	}
	for _, bad := range []string{"level:loud", "-level:error", "trace_id:xyz", "span:12", `"open`, "fp:abc"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) should fail", bad)
		}
	}
}

func TestMatchesAndGlob(t *testing.T) {
	f, _ := Parse(`service:pay* level:>=warn declined -test attr.region:eu`)
	attrs := map[string]string{"region": "eu"}
	if !f.Matches("payments", 17, "Card DECLINED by bank", nil, nil, 0, attrs) {
		t.Error("should match")
	}
	for _, c := range []struct {
		svc  string
		sev  int32
		body string
		a    map[string]string
	}{
		{"checkout", 17, "declined", attrs},
		{"payments", 9, "declined", attrs},
		{"payments", 17, "approved", attrs},
		{"payments", 17, "declined in test", attrs},
		{"payments", 17, "declined", map[string]string{"region": "us"}},
	} {
		if f.Matches(c.svc, c.sev, c.body, nil, nil, 0, c.a) {
			t.Errorf("should not match %+v", c)
		}
	}
	if !Glob("*-api-*", "shop-api-1") || Glob("a*c", "abd") || !Glob("a*", "a") || Glob("x", "xy") {
		t.Error("glob")
	}
	if globToLike(`50%_off*`) != `50\%\_off%` {
		t.Errorf("like = %q", globToLike(`50%_off*`))
	}
	if !(Filter{}).Empty() {
		t.Error("zero filter should be empty")
	}
	if _, ok := (Filter{NotWords: []string{"x"}}).FTS(); ok {
		t.Error("negation-only filter cannot use FTS")
	}
}
