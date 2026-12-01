package analysis

import (
	"fmt"
	"math"
	"sort"
)

// Health scoring: every service gets a 0-100 score from up to four
// components. Each component reports its score, weight, the value it was
// computed from and a sentence explaining it, so a score is never a black
// box. Components without data are left out and the remaining weights are
// rescaled.
//
//	errors      40  request error rate: 100 at <=0.1%, 0 at >=10% (log scale)
//	latency     30  p95 vs the service's own p95 over the previous 24h:
//	                100 at <=1.2x, 0 at >=4x (log scale)
//	saturation  15  highest container CPU or memory use against its limit:
//	                100 below 70%, 0 at 98%; minus 15 per restart and 30 per
//	                OOM kill in the window
//	dependencies 15 call-weighted health of what the service calls
//
// Status: healthy >= 80, degraded >= 50, critical below.

// Component weights.
const (
	WeightErrors       = 40
	WeightLatency      = 30
	WeightSaturation   = 15
	WeightDependencies = 15
)

// HealthInput is everything known about one service for the window.
type HealthInput struct {
	Service string
	// Requests in the window (SERVER spans). Zero means no request data.
	Calls, Errors uint64
	P95Ms         float64
	// BaselineP95Ms is p95 over the previous 24h; 0 if unknown.
	BaselineP95Ms float64
	// Saturation: highest CPU and memory use against limits (0..1); <0 if unknown.
	CPU, Memory float64
	Restarts    int
	OOMKills    int
	// Calls is the outgoing edges to other services or peers.
	Deps []DepInput
}

// DepInput is one outgoing dependency.
type DepInput struct {
	Callee        string
	Calls, Errors uint64
	P95Ms         float64
	BaselineP95Ms float64
}

// Component is one explained part of a score.
type Component struct {
	Name   string  `json:"name"`
	Score  float64 `json:"score"`
	Weight float64 `json:"weight"`
	Value  string  `json:"value"`
	Detail string  `json:"detail"`
}

// Health is a service's score with its breakdown.
type Health struct {
	Service    string      `json:"service"`
	Score      float64     `json:"score"`
	Status     string      `json:"status"` // healthy, degraded, critical, unknown
	Components []Component `json:"components"`
	// Reasons lists the components pulling the score down, worst first.
	Reasons []string `json:"reasons"`
}

// Status thresholds.
const (
	HealthyAt  = 80
	DegradedAt = 50
)

// logScore maps v to 100 at good, 0 at bad, interpolating on a log scale.
func logScore(v, good, bad float64) float64 {
	if v <= good {
		return 100
	}
	if v >= bad {
		return 0
	}
	return 100 * (1 - math.Log(v/good)/math.Log(bad/good))
}

func linScore(v, good, bad float64) float64 {
	if v <= good {
		return 100
	}
	if v >= bad {
		return 0
	}
	return 100 * (1 - (v-good)/(bad-good))
}

func errorComponent(calls, errs uint64) (Component, bool) {
	if calls == 0 {
		return Component{}, false
	}
	rate := float64(errs) / float64(calls)
	s := logScore(math.Max(rate, 1e-9), 0.001, 0.10)
	c := Component{Name: "errors", Score: s, Weight: WeightErrors, Value: pct(rate)}
	switch {
	case rate == 0:
		c.Detail = fmt.Sprintf("no failed requests out of %d", calls)
	case s >= HealthyAt:
		c.Detail = fmt.Sprintf("%d of %d requests failed (%s); fine below 0.5%%", errs, calls, pct(rate))
	default:
		c.Detail = fmt.Sprintf("%d of %d requests failed (%s); healthy is below 0.5%%, 10%% scores zero", errs, calls, pct(rate))
	}
	return c, true
}

func latencyComponent(p95, base float64) (Component, bool) {
	if p95 <= 0 {
		return Component{}, false
	}
	if base <= 0 {
		return Component{
			Name: "latency", Score: 100, Weight: WeightLatency, Value: ms2(p95),
			Detail: fmt.Sprintf("p95 %s; no 24h baseline yet, so not judged", ms2(p95)),
		}, true
	}
	ratio := p95 / base
	s := logScore(ratio, 1.2, 4)
	c := Component{Name: "latency", Score: s, Weight: WeightLatency, Value: fmt.Sprintf("%.1fx", ratio)}
	if ratio <= 1.2 {
		c.Detail = fmt.Sprintf("p95 %s, in line with its 24h baseline of %s", ms2(p95), ms2(base))
	} else {
		c.Detail = fmt.Sprintf("p95 %s is %.1fx its 24h baseline of %s (4x scores zero)", ms2(p95), ratio, ms2(base))
	}
	return c, true
}

func saturationComponent(in HealthInput) (Component, bool) {
	known := in.CPU >= 0 || in.Memory >= 0
	if !known && in.Restarts == 0 && in.OOMKills == 0 {
		return Component{}, false
	}
	worst, what := -1.0, ""
	if in.CPU >= 0 {
		worst, what = in.CPU, "CPU"
	}
	if in.Memory > worst {
		worst, what = in.Memory, "memory"
	}
	s := 100.0
	var parts []string
	if worst >= 0 {
		s = linScore(worst, 0.70, 0.98)
		parts = append(parts, fmt.Sprintf("peak %s use %s of its limit", what, pct(worst)))
	}
	if in.Restarts > 0 {
		s -= 15 * float64(in.Restarts)
		parts = append(parts, plural(in.Restarts, "restart"))
	}
	if in.OOMKills > 0 {
		s -= 30 * float64(in.OOMKills)
		parts = append(parts, plural(in.OOMKills, "out-of-memory kill"))
	}
	s = math.Max(0, s)
	val := "–"
	if worst >= 0 {
		val = pct(worst)
	}
	detail := joinParts(parts)
	if worst >= 0 && worst < 0.7 && in.Restarts == 0 && in.OOMKills == 0 {
		detail += " (fine below 70%)"
	}
	return Component{Name: "saturation", Score: s, Weight: WeightSaturation, Value: val, Detail: detail}, true
}

// ScoreServices scores every service. Dependency health uses each callee's
// score computed without its own dependency component (so cycles can't
// recurse); callees that aren't services (databases, external APIs) are
// judged by the edge's own error rate and latency.
func ScoreServices(inputs []HealthInput) map[string]Health {
	base := map[string]Health{}
	for _, in := range inputs {
		base[in.Service] = score(in, nil)
	}
	out := map[string]Health{}
	for _, in := range inputs {
		var dep *Component
		if c, ok := dependencyComponent(in.Deps, base); ok {
			dep = &c
		}
		out[in.Service] = score(in, dep)
	}
	return out
}

func dependencyComponent(deps []DepInput, base map[string]Health) (Component, bool) {
	var total, weighted float64
	worstName, worst := "", 101.0
	for _, d := range deps {
		if d.Calls == 0 {
			continue
		}
		var s float64
		if h, ok := base[d.Callee]; ok && h.Status != "unknown" {
			s = h.Score
		} else {
			e, _ := errorComponent(d.Calls, d.Errors)
			parts := []Component{e}
			if l, ok := latencyComponent(d.P95Ms, d.BaselineP95Ms); ok {
				parts = append(parts, l)
			}
			s = weightedAvg(parts)
		}
		total += float64(d.Calls)
		weighted += s * float64(d.Calls)
		if s < worst {
			worst, worstName = s, d.Callee
		}
	}
	if total == 0 {
		return Component{}, false
	}
	s := weighted / total
	c := Component{Name: "dependencies", Score: s, Weight: WeightDependencies, Value: fmt.Sprintf("%.0f", s)}
	if worst >= HealthyAt {
		c.Detail = "everything it calls is healthy"
	} else {
		c.Detail = fmt.Sprintf("calls %s, which scores %.0f", worstName, worst)
	}
	return c, true
}

func score(in HealthInput, dep *Component) Health {
	h := Health{Service: in.Service, Components: []Component{}, Reasons: []string{}}
	if c, ok := errorComponent(in.Calls, in.Errors); ok {
		h.Components = append(h.Components, c)
	}
	if in.Calls > 0 {
		if c, ok := latencyComponent(in.P95Ms, in.BaselineP95Ms); ok {
			h.Components = append(h.Components, c)
		}
	}
	if c, ok := saturationComponent(in); ok {
		h.Components = append(h.Components, c)
	}
	if dep != nil {
		h.Components = append(h.Components, *dep)
	}
	if len(h.Components) == 0 {
		h.Status = "unknown"
		h.Reasons = append(h.Reasons, "no request, resource or dependency data in this range")
		return h
	}
	h.Score = math.Round(weightedAvg(h.Components))
	switch {
	case h.Score >= HealthyAt:
		h.Status = "healthy"
	case h.Score >= DegradedAt:
		h.Status = "degraded"
	default:
		h.Status = "critical"
	}
	bad := append([]Component(nil), h.Components...)
	sort.SliceStable(bad, func(i, j int) bool { return bad[i].Score < bad[j].Score })
	for _, c := range bad {
		if c.Score < HealthyAt {
			h.Reasons = append(h.Reasons, c.Name+": "+c.Detail)
		}
	}
	return h
}

func weightedAvg(cs []Component) float64 {
	var w, s float64
	for _, c := range cs {
		w += c.Weight
		s += c.Score * c.Weight
	}
	if w == 0 {
		return 0
	}
	return s / w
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

func ms2(v float64) string {
	if v >= 1000 {
		return fmt.Sprintf("%.2fs", v/1000)
	}
	if v >= 10 {
		return fmt.Sprintf("%.0fms", v)
	}
	return fmt.Sprintf("%.1fms", v)
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func joinParts(p []string) string {
	switch len(p) {
	case 0:
		return ""
	case 1:
		return p[0]
	}
	out := p[0]
	for _, s := range p[1 : len(p)-1] {
		out += ", " + s
	}
	return out + " and " + p[len(p)-1]
}
