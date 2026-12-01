package analysis

import (
	"reflect"
	"testing"
)

// ms -> ns helper
func t(msv int64) int64 { return msv * 1e6 }

// A typical request:
//
//	gateway  [0 ............................. 100]
//	  auth      [5 .. 15]
//	  checkout          [20 ................ 95]
//	    inventory         [25 . 35]
//	    payments                 [40 ...... 90]  (error)
//	      db                       [45 . 85]     (error)
//	    audit (async)                    [80 ......... 130]
func sample() []Span {
	return []Span{
		{ID: "gw", Service: "gateway", Name: "GET /checkout", Start: t(0), End: t(100), Error: true},
		{ID: "auth", Parent: "gw", Service: "auth", Start: t(5), End: t(15)},
		{ID: "co", Parent: "gw", Service: "checkout", Start: t(20), End: t(95), Error: true},
		{ID: "inv", Parent: "co", Service: "inventory", Start: t(25), End: t(35)},
		{ID: "pay", Parent: "co", Service: "payments", Start: t(40), End: t(90), Error: true},
		{ID: "db", Parent: "pay", Service: "payments", Kind: "client", Peer: "postgresql", Start: t(45), End: t(85), Error: true},
		{ID: "audit", Parent: "co", Service: "audit", Start: t(80), End: t(130)},
	}
}

func TestCriticalPath(t2 *testing.T) {
	a := Analyze(sample())
	type seg struct {
		id   string
		s, e float64
	}
	var got []seg
	for _, s := range a.CriticalPath {
		got = append(got, seg{s.SpanID, s.StartMs, s.EndMs})
	}
	// Walking back from gateway's end (100): checkout ends last (95). Inside
	// checkout, the async audit span is clamped to checkout's window and
	// covers 80-95; before it, payments runs until 80 (clamped), and inside
	// payments the db call until 80.
	want := []seg{
		{"gw", 0, 5},
		{"auth", 5, 15}, // auth runs before checkout starts, so it is on the path too
		{"gw", 15, 20},
		{"co", 20, 25},
		{"inv", 25, 35},
		{"co", 35, 40},
		{"pay", 40, 45},
		{"db", 45, 80},
		{"audit", 80, 95},
		{"gw", 95, 100},
	}
	if !reflect.DeepEqual(got, want) {
		t2.Fatalf("critical path\n got %v\nwant %v", got, want)
	}
	total := 0.0
	for _, v := range a.CriticalMs {
		total += v
	}
	if a.DurationMs != 130 || total != 100 {
		t2.Fatalf("duration %v (trace spans until 130), critical total %v (root window 100)", a.DurationMs, total)
	}
}

func TestSelfTimeAndSlowest(t2 *testing.T) {
	a := Analyze(sample())
	// checkout's children cover 25-35 and 40-95 (payments and the clamped
	// audit overlap), so 65 of its 75ms.
	want := map[string]float64{"gw": 100 - 10 - 75, "co": 75 - 65, "pay": 50 - 40, "db": 40, "audit": 50}
	for id, w := range want {
		if a.SelfMs[id] != w {
			t2.Errorf("self(%s) = %v, want %v", id, a.SelfMs[id], w)
		}
	}
	if a.Slowest != "audit" {
		t2.Errorf("slowest = %q", a.Slowest)
	}
}

func TestErrorOrigins(t2 *testing.T) {
	a := Analyze(sample())
	if !reflect.DeepEqual(a.ErrorOrigins, []string{"db"}) {
		t2.Fatalf("origins = %v, want [db] (the failing call furthest down)", a.ErrorOrigins)
	}
	// Two independent failures under one root.
	spans := []Span{
		{ID: "r", Start: t(0), End: t(10), Error: true},
		{ID: "a", Parent: "r", Start: t(1), End: t(3), Error: true},
		{ID: "b", Parent: "r", Start: t(4), End: t(6), Error: true},
		{ID: "b1", Parent: "b", Start: t(4), End: t(5)},
	}
	if got := Analyze(spans).ErrorOrigins; !reflect.DeepEqual(got, []string{"a", "b"}) {
		t2.Fatalf("origins = %v", got)
	}
}

func TestOrphansAndOddInput(t2 *testing.T) {
	// Parent never received: two roots; the critical path follows the one that ends last.
	spans := []Span{
		{ID: "x", Parent: "missing", Start: t(0), End: t(5)},
		{ID: "y", Start: t(1), End: t(9)},
		{ID: "bad", Parent: "y", Start: t(8), End: t(2)}, // End < Start
		{ID: "self", Parent: "self", Start: t(0), End: t(1)},
	}
	a := Analyze(spans)
	if len(a.Roots) != 3 {
		t2.Fatalf("roots = %v", a.Roots)
	}
	if a.CriticalPath[0].SpanID != "y" {
		t2.Fatalf("critical path should follow y: %+v", a.CriticalPath)
	}
	if spans[2].End != t(2) {
		t2.Fatal("Analyze must not modify its input")
	}
	if e := Analyze(nil); len(e.CriticalPath) != 0 || e.DurationMs != 0 {
		t2.Fatal("empty input")
	}
}

func TestParallelChildrenCovered(t2 *testing.T) {
	spans := []Span{
		{ID: "p", Start: t(0), End: t(100)},
		{ID: "a", Parent: "p", Start: t(10), End: t(60)},
		{ID: "b", Parent: "p", Start: t(20), End: t(80)},
	}
	a := Analyze(spans)
	if a.SelfMs["p"] != 30 { // 100 - union(10..80)
		t2.Fatalf("self(p) = %v", a.SelfMs["p"])
	}
	// b ends last; a overlaps b entirely before b starts? a starts 10 < 20,
	// so after b's start (20) the walk continues with a clamped to 20.
	var ids []string
	for _, s := range a.CriticalPath {
		ids = append(ids, s.SpanID)
	}
	if !reflect.DeepEqual(ids, []string{"p", "a", "b", "p"}) {
		t2.Fatalf("path = %v", ids)
	}
}
