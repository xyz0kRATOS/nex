package analysis

import (
	"math"
	"strings"
	"testing"
)

func comp(h Health, name string) (Component, bool) {
	for _, c := range h.Components {
		if c.Name == name {
			return c, true
		}
	}
	return Component{}, false
}

func TestHealthyService(t *testing.T) {
	h := ScoreServices([]HealthInput{{
		Service: "api", Calls: 10000, Errors: 5, P95Ms: 110, BaselineP95Ms: 100, CPU: 0.3, Memory: 0.4,
	}})["api"]
	if h.Status != "healthy" || h.Score < 95 || len(h.Reasons) != 0 {
		t.Fatalf("got %+v", h)
	}
	if len(h.Components) != 3 { // no deps
		t.Fatalf("components = %+v", h.Components)
	}
}

func TestErrorsDominate(t *testing.T) {
	h := ScoreServices([]HealthInput{{Service: "api", Calls: 1000, Errors: 300, P95Ms: 100, BaselineP95Ms: 100, CPU: -1, Memory: -1}})["api"]
	e, _ := comp(h, "errors")
	if e.Score != 0 || e.Value != "30%" {
		t.Fatalf("errors component %+v", e)
	}
	// errors 0 * 40 + latency 100 * 30, over 70 = 42.9 -> 43
	if h.Score != 43 || h.Status != "critical" || !strings.HasPrefix(h.Reasons[0], "errors:") {
		t.Fatalf("got %+v", h)
	}
}

func TestLatencyAgainstBaseline(t *testing.T) {
	cases := []struct {
		p95, base, want float64
	}{
		{100, 100, 100},
		{120, 100, 100},
		{400, 100, 0},
		{500, 100, 0},
	}
	for _, c := range cases {
		got, _ := latencyComponent(c.p95, c.base)
		if math.Abs(got.Score-c.want) > 0.01 {
			t.Errorf("p95 %v base %v: score %v want %v", c.p95, c.base, got.Score, c.want)
		}
	}
	mid, _ := latencyComponent(240, 100) // 2x baseline sits between 1.2x and 4x
	if mid.Score <= 40 || mid.Score >= 70 || !strings.Contains(mid.Detail, "2.4x") {
		t.Errorf("mid = %+v", mid)
	}
	nb, _ := latencyComponent(240, 0)
	if nb.Score != 100 || !strings.Contains(nb.Detail, "no 24h baseline") {
		t.Errorf("no baseline = %+v", nb)
	}
}

func TestSaturationAndRestarts(t *testing.T) {
	c, ok := saturationComponent(HealthInput{CPU: 0.84, Memory: 0.5, Restarts: 1, OOMKills: 1})
	// CPU 84%: 50 points; -15 restart; -30 OOM => 5
	if !ok || math.Abs(c.Score-5) > 0.01 || !strings.Contains(c.Detail, "out-of-memory kill") {
		t.Fatalf("got %+v", c)
	}
	if _, ok := saturationComponent(HealthInput{CPU: -1, Memory: -1}); ok {
		t.Fatal("no resource data should leave the component out")
	}
	only, ok := saturationComponent(HealthInput{CPU: -1, Memory: -1, Restarts: 2})
	if !ok || only.Score != 70 || only.Value != "–" {
		t.Fatalf("restarts only: %+v", only)
	}
}

func TestDependencyHealthPropagates(t *testing.T) {
	scores := ScoreServices([]HealthInput{
		{
			Service: "checkout", Calls: 1000, Errors: 0, P95Ms: 50, BaselineP95Ms: 50, CPU: -1, Memory: -1,
			Deps: []DepInput{{Callee: "payments", Calls: 900}, {Callee: "postgresql:shop", Calls: 100, Errors: 0, P95Ms: 5, BaselineP95Ms: 5}},
		},
		{Service: "payments", Calls: 900, Errors: 270, P95Ms: 80, BaselineP95Ms: 80, CPU: -1, Memory: -1},
	})
	co, pay := scores["checkout"], scores["payments"]
	d, ok := comp(co, "dependencies")
	if !ok {
		t.Fatal("checkout should have a dependency component")
	}
	// payments scores 43 on its own; weighted 900:100 with the healthy db => ~48.6
	if math.Abs(d.Score-(43*900+100*100)/1000.0) > 1 || !strings.Contains(d.Detail, "payments") {
		t.Fatalf("dependency component %+v (payments %v)", d, pay.Score)
	}
	if co.Score >= 95 || co.Status != "healthy" {
		// 100*40 + 100*30 + 48.6*15 over 85 => ~91: still healthy, but visibly lower
		t.Fatalf("checkout = %+v", co)
	}
	if _, ok := comp(pay, "dependencies"); ok {
		t.Fatal("payments has no deps")
	}
}

func TestUnknownWithoutData(t *testing.T) {
	h := ScoreServices([]HealthInput{{Service: "batch", CPU: -1, Memory: -1}})["batch"]
	if h.Status != "unknown" || h.Score != 0 || len(h.Reasons) != 1 {
		t.Fatalf("got %+v", h)
	}
}

func TestCycleDoesNotRecurse(t *testing.T) {
	s := ScoreServices([]HealthInput{
		{Service: "a", Calls: 10, CPU: -1, Memory: -1, Deps: []DepInput{{Callee: "b", Calls: 10}}},
		{Service: "b", Calls: 10, CPU: -1, Memory: -1, Deps: []DepInput{{Callee: "a", Calls: 10}}},
	})
	if s["a"].Status != "healthy" || s["b"].Status != "healthy" {
		t.Fatalf("got %+v", s)
	}
}

func TestFormatting(t *testing.T) {
	if pct(0.0004) != "<0.1%" || pct(0.042) != "4.2%" || pct(0.5) != "50%" {
		t.Error("pct")
	}
	if ms2(1500) != "1.50s" || ms2(4.25) != "4.2ms" {
		t.Error("ms2")
	}
	if joinParts([]string{"a", "b", "c"}) != "a, b and c" || joinParts(nil) != "" {
		t.Error("joinParts")
	}
}
