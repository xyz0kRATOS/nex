package detect

import (
	"math"
	"strings"
	"testing"
)

const t0 = 1_764_000_000 / 60 * 60

// steady builds n healthy minutes: 100 req/min, ~0.2% errors, p95 20-24ms.
func steady(n int) []Minute {
	m := make([]Minute, n)
	for i := range m {
		m[i] = Minute{
			TS: t0 + int64(i)*60, Calls: 100, Errors: float64(i % 3 / 2), P95Ms: 20 + float64(i%5),
			LogErrors: float64(i % 2), CPU: 0.3, Memory: 0.4,
		}
	}
	return m
}

func find(as []Anomaly, k Kind) *Anomaly {
	for i := range as {
		if as[i].Kind == k {
			return &as[i]
		}
	}
	return nil
}

func TestQuietServiceHasNoAnomalies(t *testing.T) {
	if as := Detect([]Series{{Service: "api", Minutes: steady(90), Sens: Preset("high")}}); len(as) != 0 {
		t.Fatalf("got %+v", as)
	}
}

func TestErrorRateSpikeNeedsPersistence(t *testing.T) {
	m := steady(80)
	m[79].Errors = 30 // one bad minute
	as := Detect([]Series{{Service: "pay", Minutes: m, Sens: Preset("medium")}})
	if find(as, ErrorRate) != nil {
		t.Fatal("a single minute must not fire with medium sensitivity (persist 2)")
	}
	m[78].Errors = 25
	as = Detect([]Series{{Service: "pay", Minutes: m, Sens: Preset("medium")}})
	a := find(as, ErrorRate)
	if a == nil || a.Start != m[78].TS || a.Value != 0.30 || !strings.Contains(a.Detail, "30%") {
		t.Fatalf("got %+v", a)
	}
	// High sensitivity fires on one minute.
	m[78].Errors = 0
	if find(Detect([]Series{{Service: "pay", Minutes: m, Sens: Preset("high")}}), ErrorRate) == nil {
		t.Fatal("high sensitivity should fire on one minute")
	}
}

func TestLongIncidentKeepsOriginalBaseline(t *testing.T) {
	m := steady(200)
	for i := 100; i < 200; i++ { // 100 minutes of 40% errors: longer than the baseline window
		m[i].Errors = 40
	}
	a := find(Detect([]Series{{Service: "pay", Minutes: m, Sens: Preset("medium")}}), ErrorRate)
	if a == nil {
		t.Fatal("a long incident must stay anomalous")
	}
	if a.Baseline > 0.01 {
		t.Fatalf("baseline drifted to %v; it should stay at the pre-incident level", a.Baseline)
	}
	// The start is traced back at most EvalMinutes.
	if a.Start != m[200-EvalMinutes].TS && a.Start != m[100].TS {
		t.Fatalf("start = %d", a.Start)
	}
}

func TestStaticErrorRateWithoutHistory(t *testing.T) {
	m := []Minute{{TS: t0, Calls: 20, Errors: 10}, {TS: t0 + 60, Calls: 20, Errors: 12}, {TS: t0 + 120, Calls: 20, Errors: 11}}
	if find(Detect([]Series{{Service: "new", Minutes: m}}), ErrorRate) == nil {
		t.Fatal("50% errors is anomalous even without a baseline")
	}
	// Per-service override raises the bar.
	if find(Detect([]Series{{Service: "new", Minutes: m, StaticRate: 0.9}}), ErrorRate) != nil {
		t.Fatal("override 90% should not fire at 55%")
	}
}

func TestLatencyAgainstBaseline(t *testing.T) {
	m := steady(80)
	m[78].P95Ms, m[79].P95Ms = 400, 420
	a := find(Detect([]Series{{Service: "pay", Minutes: m}}), Latency)
	if a == nil || a.Start != m[78].TS || !strings.Contains(a.Detail, "vs a usual") {
		t.Fatalf("got %+v", a)
	}
	// A small absolute rise (2x but only +20ms) is not enough at medium.
	m = steady(80)
	m[78].P95Ms, m[79].P95Ms = 45, 46
	if find(Detect([]Series{{Service: "pay", Minutes: m}}), Latency) != nil {
		t.Fatal("+25ms should not fire with a 50ms floor")
	}
	// Static threshold works without history.
	short := []Minute{{TS: t0, Calls: 10, P95Ms: 900}, {TS: t0 + 60, Calls: 10, P95Ms: 950}}
	if find(Detect([]Series{{Service: "x", Minutes: short, P95Ms: 500}}), Latency) == nil {
		t.Fatal("static p95 threshold")
	}
}

func TestThroughputDrop(t *testing.T) {
	m := steady(80)
	m[78].Calls, m[79].Calls = 10, 5
	a := find(Detect([]Series{{Service: "api", Minutes: m}}), Throughput)
	if a == nil || !strings.Contains(a.Detail, "usual 100") {
		t.Fatalf("got %+v", a)
	}
}

func TestSaturationRestartOOM(t *testing.T) {
	m := steady(80)
	m[78].CPU, m[79].CPU = 0.95, 0.97
	m[79].Memory = math.NaN()
	m[77].OOMKills = 1
	as := Detect([]Series{{Service: "pay", Minutes: m}})
	if c := find(as, CPU); c == nil || c.Start != m[78].TS || !strings.Contains(c.Detail, "97%") {
		t.Fatalf("cpu %+v", c)
	}
	if find(as, Memory) != nil {
		t.Fatal("unknown memory must not fire")
	}
	if c := find(as, CPU); c.Last != m[79].TS {
		t.Fatalf("sustained conditions are ongoing: %+v", c)
	}
	if o := find(as, OOM); o == nil || o.Start != m[77].TS || o.Last != m[77].TS {
		t.Fatalf("oom %+v", o)
	}
	m[70].Restarts = 1 // older than five minutes: no longer active
	if find(Detect([]Series{{Service: "pay", Minutes: m}}), Restart) != nil {
		t.Fatal("old restart should have expired")
	}
}

func TestNewErrorSignature(t *testing.T) {
	m := steady(80)
	for i := range m {
		m[i].Fingerprints = map[int64]float64{1: 1} // a chronic warning
	}
	m[77].Fingerprints = map[int64]float64{1: 1, 42: 3}
	m[78].Fingerprints = map[int64]float64{42: 4}
	as := Detect([]Series{{Service: "pay", Minutes: m}})
	a := find(as, NewError)
	if a == nil || a.Fingerprint != 42 || a.Start != m[77].TS || a.Value != 7 || a.Last != m[78].TS {
		t.Fatalf("got %+v", as)
	}
	for _, x := range as {
		if x.Kind == NewError && x.Fingerprint == 1 {
			t.Fatal("chronic signature is not new")
		}
	}
}

func TestLogErrorBurst(t *testing.T) {
	m := steady(80)
	m[78].LogErrors, m[79].LogErrors = 40, 55
	if find(Detect([]Series{{Service: "pay", Minutes: m}}), LogErrors) == nil {
		t.Fatal("log error burst")
	}
}

func TestPresetsAndRobust(t *testing.T) {
	if Preset("HIGH").Name != "high" || Preset("nonsense").Name != "medium" {
		t.Fatal("preset lookup")
	}
	med, spread := robust([]float64{1, 2, 3, 4, 100})
	if med != 3 || spread != 1.4826 {
		t.Fatalf("robust = %v %v", med, spread)
	}
	if Detect(nil) != nil || Detect([]Series{{Service: "empty"}}) != nil {
		t.Fatal("empty input")
	}
}
