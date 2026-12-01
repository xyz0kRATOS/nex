// Package detect finds anomalies in per-minute service signals. Each signal
// is compared with its own recent history (median and MAD, so a few spikes
// in the baseline don't hide new ones) and with absolute floors, and must
// persist for a few consecutive minutes before it counts.
//
// While a signal stays anomalous its baseline is frozen at the hour before
// the anomaly began, so a long incident does not become its own baseline.
// Detection is stateless: every run re-evaluates the trailing two hours, so a
// restart loses nothing.
package detect

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// Kind is the type of an anomaly.
type Kind string

// Anomaly kinds.
const (
	ErrorRate  Kind = "error_rate"
	Latency    Kind = "latency"
	Throughput Kind = "throughput_drop"
	LogErrors  Kind = "log_errors"
	NewError   Kind = "new_error"
	CPU        Kind = "cpu_saturation"
	Memory     Kind = "memory_saturation"
	Restart    Kind = "restart"
	OOM        Kind = "oom_kill"
)

// Sensitivity tunes how readily anomalies fire.
type Sensitivity struct {
	Name string `json:"name"`
	// Robust z-score (vs the baseline's median and MAD) needed to call a value unusual.
	Z float64 `json:"z"`
	// Minutes a condition must hold.
	Persist int `json:"persist_minutes"`
	// Error rate: absolute floors, and a level that is always anomalous.
	MinErrors    float64 `json:"min_errors"`
	MinErrorRate float64 `json:"min_error_rate"`
	StaticRate   float64 `json:"static_error_rate"`
	// Latency: p95 must exceed the baseline median by this factor and by MinLatencyMs.
	LatencyRatio float64 `json:"latency_ratio"`
	MinLatencyMs float64 `json:"min_latency_ms"`
	// Throughput: a drop below (1-Drop) of the baseline median, when the
	// baseline has at least MinBaselineCalls per minute.
	Drop             float64 `json:"throughput_drop"`
	MinBaselineCalls float64 `json:"min_baseline_calls"`
	// Warning+ log records per minute needed (with an unusual z) to fire.
	MinLogErrors float64 `json:"min_log_errors"`
	// Occurrences needed for an error signature never seen in the baseline.
	MinNewErrors float64 `json:"min_new_errors"`
	// Saturation level (0..1) for CPU and memory.
	Saturation float64 `json:"saturation"`
}

// Presets keyed by name.
var Presets = map[string]Sensitivity{
	"low": {
		Name: "low", Z: 6, Persist: 3, MinErrors: 10, MinErrorRate: 0.05, StaticRate: 0.25,
		LatencyRatio: 3, MinLatencyMs: 100, Drop: 0.8, MinBaselineCalls: 30, MinLogErrors: 20, MinNewErrors: 10, Saturation: 0.95,
	},
	"medium": {
		Name: "medium", Z: 4, Persist: 2, MinErrors: 5, MinErrorRate: 0.02, StaticRate: 0.10,
		LatencyRatio: 2, MinLatencyMs: 50, Drop: 0.6, MinBaselineCalls: 20, MinLogErrors: 10, MinNewErrors: 5, Saturation: 0.90,
	},
	"high": {
		Name: "high", Z: 3, Persist: 1, MinErrors: 3, MinErrorRate: 0.01, StaticRate: 0.05,
		LatencyRatio: 1.5, MinLatencyMs: 25, Drop: 0.5, MinBaselineCalls: 10, MinLogErrors: 5, MinNewErrors: 3, Saturation: 0.85,
	},
}

// Preset returns a named preset (medium if unknown).
func Preset(name string) Sensitivity {
	if p, ok := Presets[strings.ToLower(name)]; ok {
		return p
	}
	return Presets["medium"]
}

// Minute is one service's data for one minute.
type Minute struct {
	TS        int64   // unix seconds, minute-aligned
	Calls     float64 // requests (SERVER spans)
	Errors    float64 // failed requests
	P95Ms     float64 // 0 when there were no requests
	LogErrors float64 // warning+ log records
	// Fingerprint -> count of warning+ log signatures this minute.
	Fingerprints map[int64]float64
	CPU, Memory  float64 // 0..1 against limits; NaN when unknown
	Restarts     int     // crash restarts
	OOMKills     int
}

// Series is one service's consecutive minutes, oldest first, ending with the
// minute being evaluated.
type Series struct {
	Service string
	Minutes []Minute
	Sens    Sensitivity
	// Overrides (zero = from Sens).
	StaticRate float64 // error rate that is always anomalous
	P95Ms      float64 // p95 that is always anomalous
}

// Anomaly is a signal that is currently unusual.
type Anomaly struct {
	Service string `json:"service"`
	Kind    Kind   `json:"kind"`
	Start   int64  `json:"start"` // first minute of the current anomalous run (unix seconds)
	// Last is the last minute the condition actually occurred. It is the
	// evaluated minute for sustained conditions; crashes and new error
	// signatures stay reported for a while after their last occurrence.
	Last     int64   `json:"last"`
	Value    float64 `json:"value"`
	Baseline float64 `json:"baseline"`
	// Score ranks anomalies: a z-score, ratio or fixed weight.
	Score       float64 `json:"score"`
	Fingerprint int64   `json:"fingerprint,omitempty"`
	Detail      string  `json:"detail"`
}

// BaselineMinutes is the baseline window; EvalMinutes how far back the start
// of an anomaly is traced.
const (
	BaselineMinutes = 60
	EvalMinutes     = 120
	// NewErrorActive is how long a new error signature stays an anomaly.
	NewErrorActive = 10
)

type result struct {
	ok          bool
	v, b, score float64
	detail      string
}

type check func(m Minute, base []Minute) result

// Detect evaluates the last minute of each series.
func Detect(series []Series) []Anomaly {
	var out []Anomaly
	for _, s := range series {
		out = append(out, detectOne(s)...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Start != out[j].Start {
			return out[i].Start < out[j].Start
		}
		return out[i].Service+string(out[i].Kind) < out[j].Service+string(out[j].Kind)
	})
	return out
}

func detectOne(s Series) []Anomaly {
	n := len(s.Minutes)
	if n == 0 {
		return nil
	}
	sens := s.Sens
	if sens.Name == "" {
		sens = Preset("medium")
	}
	static := s.StaticRate
	if static <= 0 {
		static = sens.StaticRate
	}
	checks := []struct {
		kind Kind
		c    check
	}{
		{ErrorRate, errorRateCheck(sens, static)},
		{Latency, latencyCheck(sens, s.P95Ms)},
		{Throughput, throughputCheck(sens)},
		{LogErrors, logErrorsCheck(sens)},
		{CPU, saturationCheck(sens, func(m Minute) float64 { return m.CPU }, "CPU")},
		{Memory, saturationCheck(sens, func(m Minute) float64 { return m.Memory }, "memory")},
	}
	// Minute 0 has no baseline, but static thresholds can still judge it.
	first := max(0, n-EvalMinutes)
	var out []Anomaly
	for _, ck := range checks {
		runStart := -1
		var frozen []Minute
		var last result
		for i := first; i < n; i++ {
			base := frozen
			if runStart < 0 {
				base = s.Minutes[max(0, i-BaselineMinutes):i]
			}
			r := ck.c(s.Minutes[i], base)
			if !r.ok {
				runStart, frozen = -1, nil
				continue
			}
			if runStart < 0 {
				runStart, frozen = i, base
			}
			last = r
		}
		if runStart < 0 || n-runStart < max(1, sens.Persist) {
			continue
		}
		out = append(out, Anomaly{
			Service: s.Service, Kind: ck.kind, Start: s.Minutes[runStart].TS, Last: s.Minutes[n-1].TS,
			Value: last.v, Baseline: last.b, Score: last.score, Detail: last.detail,
		})
	}
	// Crashes and OOM kills fire at once and stay active for five minutes.
	for _, k := range []Kind{Restart, OOM} {
		for i := n - 1; i >= 0 && i >= n-5; i-- {
			cnt, what := s.Minutes[i].Restarts, "crashed and was restarted"
			if k == OOM {
				cnt, what = s.Minutes[i].OOMKills, "was killed for running out of memory"
			}
			if cnt > 0 {
				out = append(out, Anomaly{
					Service: s.Service, Kind: k, Start: s.Minutes[i].TS, Last: s.Minutes[i].TS, Value: float64(cnt), Score: 10,
					Detail: fmt.Sprintf("a %s container %s", s.Service, what),
				})
				break
			}
		}
	}
	return append(out, newErrors(s.Service, s.Minutes, sens)...)
}

// robust returns the median and a robust spread (1.4826 * MAD).
func robust(xs []float64) (median, spread float64) {
	if len(xs) == 0 {
		return 0, 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	median = quantile(s, 0.5)
	dev := make([]float64, len(s))
	for i, x := range s {
		dev[i] = math.Abs(x - median)
	}
	sort.Float64s(dev)
	return median, 1.4826 * quantile(dev, 0.5)
}

func quantile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	pos := q * float64(len(sorted)-1)
	lo, hi := int(math.Floor(pos)), int(math.Ceil(pos))
	return sorted[lo] + (sorted[hi]-sorted[lo])*(pos-float64(lo))
}

// z uses a floor on the spread so a perfectly flat baseline doesn't make
// every small change infinitely unusual.
func z(v, median, spread, floor float64) float64 { return (v - median) / math.Max(spread, floor) }

func pick(base []Minute, ok func(Minute) bool, f func(Minute) float64) []float64 {
	var xs []float64
	for _, m := range base {
		if ok(m) {
			xs = append(xs, f(m))
		}
	}
	return xs
}

func errorRateCheck(sens Sensitivity, static float64) check {
	return func(m Minute, base []Minute) result {
		if m.Calls <= 0 || m.Errors < sens.MinErrors {
			return result{}
		}
		rate := m.Errors / m.Calls
		rates := pick(base, func(b Minute) bool { return b.Calls > 0 }, func(b Minute) float64 { return b.Errors / b.Calls })
		med, spread := robust(rates)
		score := z(rate, med, spread, 0.005)
		// The relative test needs real history; the static level does not.
		ok := rate >= static || (len(rates) >= 10 && rate >= sens.MinErrorRate && score >= sens.Z)
		return result{ok, rate, med, score, fmt.Sprintf("error rate %s (%.0f of %.0f requests) vs a usual %s", pct(rate), m.Errors, m.Calls, pct(med))}
	}
}

func latencyCheck(sens Sensitivity, static float64) check {
	return func(m Minute, base []Minute) result {
		if m.Calls < 3 || m.P95Ms <= 0 {
			return result{}
		}
		p95s := pick(base, func(b Minute) bool { return b.Calls >= 3 && b.P95Ms > 0 }, func(b Minute) float64 { return b.P95Ms })
		med, spread := robust(p95s)
		if static > 0 && m.P95Ms >= static {
			return result{true, m.P95Ms, med, m.P95Ms / static, fmt.Sprintf("p95 %s, above the %s threshold", ms(m.P95Ms), ms(static))}
		}
		if len(p95s) < 10 || med <= 0 {
			return result{} // too little history to judge
		}
		score := z(m.P95Ms, med, spread, math.Max(1, 0.1*med))
		ok := m.P95Ms >= med*sens.LatencyRatio && m.P95Ms-med >= sens.MinLatencyMs && score >= sens.Z
		return result{ok, m.P95Ms, med, score, fmt.Sprintf("p95 %s vs a usual %s (%.1fx)", ms(m.P95Ms), ms(med), m.P95Ms/med)}
	}
}

func throughputCheck(sens Sensitivity) check {
	return func(m Minute, base []Minute) result {
		calls := pick(base, func(Minute) bool { return true }, func(b Minute) float64 { return b.Calls })
		if len(calls) < 10 {
			return result{}
		}
		med, _ := robust(calls)
		if med < sens.MinBaselineCalls {
			return result{}
		}
		ok := m.Calls < (1-sens.Drop)*med
		return result{ok, m.Calls, med, 1 - m.Calls/med, fmt.Sprintf("%.0f requests/min vs a usual %.0f", m.Calls, med)}
	}
}

func logErrorsCheck(sens Sensitivity) check {
	return func(m Minute, base []Minute) result {
		if m.LogErrors < sens.MinLogErrors {
			return result{}
		}
		counts := pick(base, func(Minute) bool { return true }, func(b Minute) float64 { return b.LogErrors })
		med, spread := robust(counts)
		score := z(m.LogErrors, med, spread, 1)
		return result{len(counts) >= 10 && score >= sens.Z, m.LogErrors, med, score, fmt.Sprintf("%.0f warning/error log lines per minute vs a usual %.0f", m.LogErrors, med)}
	}
}

func saturationCheck(sens Sensitivity, f func(Minute) float64, what string) check {
	return func(m Minute, _ []Minute) result {
		v := f(m)
		if math.IsNaN(v) || v < sens.Saturation {
			return result{}
		}
		return result{true, v, sens.Saturation, v / sens.Saturation, fmt.Sprintf("%s at %s of its limit", what, pct(v))}
	}
}

// newErrors finds error signatures that first appeared in the last
// NewErrorActive minutes, were absent from the hour before, and occurred at
// least MinNewErrors times since.
func newErrors(service string, mins []Minute, sens Sensitivity) []Anomaly {
	n := len(mins)
	if n < 2 {
		return nil
	}
	firstSeen, lastSeen := map[int64]int{}, map[int64]int{}
	totals := map[int64]float64{}
	for i := max(0, n-NewErrorActive); i < n; i++ {
		for fp, c := range mins[i].Fingerprints {
			if _, ok := firstSeen[fp]; !ok {
				firstSeen[fp] = i
			}
			if c > 0 {
				lastSeen[fp] = i
			}
			totals[fp] += c
		}
	}
	var out []Anomaly
	for fp, f := range firstSeen {
		if totals[fp] < sens.MinNewErrors {
			continue
		}
		seenBefore := false
		for i := max(0, f-BaselineMinutes); i < f; i++ {
			if mins[i].Fingerprints[fp] > 0 {
				seenBefore = true
				break
			}
		}
		// Without any baseline history everything would look new.
		if seenBefore || f == 0 {
			continue
		}
		out = append(out, Anomaly{
			Service: service, Kind: NewError, Start: mins[f].TS, Last: mins[lastSeen[fp]].TS, Value: totals[fp], Score: 5, Fingerprint: fp,
			Detail: fmt.Sprintf("a new error signature appeared %.0f times", totals[fp]),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Fingerprint < out[j].Fingerprint })
	return out
}

func pct(r float64) string {
	p := r * 100
	switch {
	case p == 0:
		return "0%"
	case p < 0.1:
		return "<0.1%"
	case p < 10:
		return fmt.Sprintf("%.1f%%", p)
	default:
		return fmt.Sprintf("%.0f%%", p)
	}
}

func ms(v float64) string {
	if v >= 1000 {
		return fmt.Sprintf("%.2fs", v/1000)
	}
	return fmt.Sprintf("%.0fms", v)
}
