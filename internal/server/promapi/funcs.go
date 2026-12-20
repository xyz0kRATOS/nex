package promapi

import (
	"math"
	"sort"
	"strconv"
)

// function is a PromQL function. Exactly one of rangeFn / mathFn is set,
// except for the special functions evaluated by name (time, vector, scalar,
// histogram_quantile).
type function struct {
	name     string
	args     []valueType
	optional int // trailing optional args
	ret      valueType
	// rangeFn evaluates a window of samples (rangeStart, rangeEnd] in ms.
	rangeFn func(w []sample, rangeStart, rangeEnd int64) (float64, bool)
	// mathFn maps one value; params are the scalar arguments after the vector.
	mathFn   func(v float64, params []float64) float64
	keepName bool
}

const funcList = "rate, irate, increase, delta, idelta, changes, resets, avg_over_time, min_over_time, max_over_time, " +
	"sum_over_time, count_over_time, last_over_time, present_over_time, histogram_quantile, abs, ceil, floor, " +
	"round, sqrt, exp, ln, log2, log10, sgn, clamp, clamp_min, clamp_max, time, vector, scalar"

var functions = map[string]*function{}

func init() {
	rangeF := func(name string, fn func([]sample, int64, int64) (float64, bool), keep bool) {
		functions[name] = &function{name: name, args: []valueType{typeMatrix}, ret: typeVector, rangeFn: fn, keepName: keep}
	}
	rangeF("rate", func(w []sample, s, e int64) (float64, bool) { return extrapolatedRate(w, s, e, true, true) }, false)
	rangeF("increase", func(w []sample, s, e int64) (float64, bool) { return extrapolatedRate(w, s, e, true, false) }, false)
	rangeF("delta", func(w []sample, s, e int64) (float64, bool) { return extrapolatedRate(w, s, e, false, false) }, false)
	rangeF("irate", func(w []sample, _, _ int64) (float64, bool) { return instantDelta(w, true) }, false)
	rangeF("idelta", func(w []sample, _, _ int64) (float64, bool) { return instantDelta(w, false) }, false)
	rangeF("changes", func(w []sample, _, _ int64) (float64, bool) {
		n := 0
		for i := 1; i < len(w); i++ {
			if w[i].v != w[i-1].v && !(math.IsNaN(w[i].v) && math.IsNaN(w[i-1].v)) {
				n++
			}
		}
		return float64(n), len(w) > 0
	}, false)
	rangeF("resets", func(w []sample, _, _ int64) (float64, bool) {
		n := 0
		for i := 1; i < len(w); i++ {
			if w[i].v < w[i-1].v {
				n++
			}
		}
		return float64(n), len(w) > 0
	}, false)
	rangeF("avg_over_time", func(w []sample, _, _ int64) (float64, bool) {
		if len(w) == 0 {
			return 0, false
		}
		s := 0.0
		for _, x := range w {
			s += x.v
		}
		return s / float64(len(w)), true
	}, false)
	rangeF("sum_over_time", func(w []sample, _, _ int64) (float64, bool) {
		s := 0.0
		for _, x := range w {
			s += x.v
		}
		return s, len(w) > 0
	}, false)
	rangeF("count_over_time", func(w []sample, _, _ int64) (float64, bool) { return float64(len(w)), len(w) > 0 }, false)
	rangeF("present_over_time", func(w []sample, _, _ int64) (float64, bool) { return 1, len(w) > 0 }, false)
	rangeF("last_over_time", func(w []sample, _, _ int64) (float64, bool) {
		if len(w) == 0 {
			return 0, false
		}
		return w[len(w)-1].v, true
	}, true)
	// min/max use each sample's own extremes: on rollups a sample is a whole
	// minute or hour, whose min and max are kept.
	rangeF("min_over_time", func(w []sample, _, _ int64) (float64, bool) {
		if len(w) == 0 {
			return 0, false
		}
		m := w[0].min
		for _, x := range w[1:] {
			if x.min < m || math.IsNaN(m) {
				m = x.min
			}
		}
		return m, true
	}, false)
	rangeF("max_over_time", func(w []sample, _, _ int64) (float64, bool) {
		if len(w) == 0 {
			return 0, false
		}
		m := w[0].max
		for _, x := range w[1:] {
			if x.max > m || math.IsNaN(m) {
				m = x.max
			}
		}
		return m, true
	}, false)

	mathF := func(name string, fn func(float64) float64) {
		functions[name] = &function{
			name: name, args: []valueType{typeVector}, ret: typeVector,
			mathFn: func(v float64, _ []float64) float64 { return fn(v) },
		}
	}
	mathF("abs", math.Abs)
	mathF("ceil", math.Ceil)
	mathF("floor", math.Floor)
	mathF("sqrt", math.Sqrt)
	mathF("exp", math.Exp)
	mathF("ln", math.Log)
	mathF("log2", math.Log2)
	mathF("log10", math.Log10)
	mathF("sgn", func(v float64) float64 {
		switch {
		case v < 0:
			return -1
		case v > 0:
			return 1
		}
		return v
	})
	functions["clamp_min"] = &function{
		name: "clamp_min", args: []valueType{typeVector, typeScalar}, ret: typeVector,
		mathFn: func(v float64, p []float64) float64 { return math.Max(v, p[0]) },
	}
	functions["clamp_max"] = &function{
		name: "clamp_max", args: []valueType{typeVector, typeScalar}, ret: typeVector,
		mathFn: func(v float64, p []float64) float64 { return math.Min(v, p[0]) },
	}
	functions["clamp"] = &function{
		name: "clamp", args: []valueType{typeVector, typeScalar, typeScalar}, ret: typeVector,
		mathFn: func(v float64, p []float64) float64 {
			if p[1] < p[0] {
				return math.NaN()
			}
			return math.Max(p[0], math.Min(p[1], v))
		},
	}
	functions["round"] = &function{
		name: "round", args: []valueType{typeVector, typeScalar}, optional: 1, ret: typeVector,
		mathFn: func(v float64, p []float64) float64 {
			to := 1.0
			if len(p) > 0 {
				to = p[0]
			}
			// Round half up, like Prometheus.
			inv := 1.0 / to
			return math.Floor(v*inv+0.5) / inv
		},
	}
	functions["time"] = &function{name: "time", ret: typeScalar}
	functions["vector"] = &function{name: "vector", args: []valueType{typeScalar}, ret: typeVector}
	functions["scalar"] = &function{name: "scalar", args: []valueType{typeVector}, ret: typeScalar}
	functions["histogram_quantile"] = &function{name: "histogram_quantile", args: []valueType{typeScalar, typeVector}, ret: typeVector}
}

// extrapolatedRate is Prometheus's rate/increase/delta: the increase over
// the window, extrapolated to the window's edges when samples stop short of
// them (but not past where a counter would hit zero).
func extrapolatedRate(w []sample, rangeStart, rangeEnd int64, isCounter, isRate bool) (float64, bool) {
	if len(w) < 2 {
		return 0, false
	}
	first, last := w[0], w[len(w)-1]
	result := last.v - first.v
	if isCounter {
		prev := first.v
		for _, s := range w[1:] {
			if s.v < prev {
				result += prev // reset: the counter restarted from 0
			}
			prev = s.v
		}
	}
	durToStart := float64(first.t-rangeStart) / 1000
	durToEnd := float64(rangeEnd-last.t) / 1000
	sampled := float64(last.t-first.t) / 1000
	if sampled <= 0 {
		return 0, false
	}
	avgGap := sampled / float64(len(w)-1)
	if isCounter && result > 0 && first.v >= 0 {
		if toZero := sampled * (first.v / result); toZero < durToStart {
			durToStart = toZero
		}
	}
	threshold := avgGap * 1.1
	interval := sampled
	if durToStart < threshold {
		interval += durToStart
	} else {
		interval += avgGap / 2
	}
	if durToEnd < threshold {
		interval += durToEnd
	} else {
		interval += avgGap / 2
	}
	result *= interval / sampled
	if isRate {
		result /= float64(rangeEnd-rangeStart) / 1000
	}
	return result, true
}

// instantDelta is irate/idelta: from the last two samples.
func instantDelta(w []sample, isRate bool) (float64, bool) {
	if len(w) < 2 {
		return 0, false
	}
	a, b := w[len(w)-2], w[len(w)-1]
	d := b.v - a.v
	if isRate && b.v < a.v {
		d = b.v // counter reset
	}
	if !isRate {
		return d, true
	}
	dt := float64(b.t-a.t) / 1000
	if dt <= 0 {
		return 0, false
	}
	return d / dt, true
}

type bucket struct {
	upper float64
	count float64
}

// bucketQuantile is Prometheus's histogram_quantile over classic buckets.
func bucketQuantile(q float64, buckets []bucket) float64 {
	switch {
	case math.IsNaN(q):
		return math.NaN()
	case q < 0:
		return math.Inf(-1)
	case q > 1:
		return math.Inf(1)
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].upper < buckets[j].upper })
	if len(buckets) < 2 || !math.IsInf(buckets[len(buckets)-1].upper, 1) {
		return math.NaN()
	}
	// Merge buckets with the same bound, then force counts to be monotonic
	// (series scraped at slightly different times can disagree).
	merged := buckets[:1]
	for _, b := range buckets[1:] {
		if b.upper == merged[len(merged)-1].upper {
			merged[len(merged)-1].count += b.count
		} else {
			merged = append(merged, b)
		}
	}
	buckets = merged
	for i := 1; i < len(buckets); i++ {
		if buckets[i].count < buckets[i-1].count {
			buckets[i].count = buckets[i-1].count
		}
	}
	if len(buckets) < 2 {
		return math.NaN()
	}
	obs := buckets[len(buckets)-1].count
	if obs == 0 {
		return math.NaN()
	}
	rank := q * obs
	b := sort.Search(len(buckets)-1, func(i int) bool { return buckets[i].count >= rank })
	if b == len(buckets)-1 {
		return buckets[len(buckets)-2].upper
	}
	if b == 0 && buckets[0].upper <= 0 {
		return buckets[0].upper
	}
	start, end, count := 0.0, buckets[b].upper, buckets[b].count
	if b > 0 {
		start = buckets[b-1].upper
		count -= buckets[b-1].count
		rank -= buckets[b-1].count
	}
	return start + (end-start)*(rank/count)
}

// formatFloat renders a sample value the way Prometheus does.
func formatFloat(v float64) string {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}
