package prom

import (
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"

	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// starts tracks when each cumulative series began, per target, so OTLP
// consumers can detect counter resets. The first time a series is seen its
// start is the scrape time; a value lower than the previous one is a reset.
type starts struct {
	m map[string]seriesStart
}

type seriesStart struct {
	start uint64
	last  float64
}

// observe returns the start time for a cumulative series and records v.
func (s *starts) observe(next map[string]seriesStart, key string, v float64, now uint64) uint64 {
	st, ok := s.m[key]
	if !ok || v < st.last {
		st.start = now
	}
	st.last = v
	next[key] = st
	return st.start
}

// Convert maps parsed families to OTLP metrics. Names are kept as exposed.
//
//   - counter: monotonic cumulative Sum (the _created sample is dropped)
//   - gauge, untyped, unknown, stateset, info: Gauge (info samples are 1)
//   - histogram: cumulative explicit-bucket Histogram
//   - summary: Gauge <name> with a quantile attribute, plus <name>_sum and
//     <name>_count as monotonic Sums (nex does not store OTLP summaries)
//   - gaugehistogram: each sample as a Gauge
//
// NaN and infinite number samples are skipped: they cannot be stored.
func (s *starts) Convert(fams []*Family, nowNs uint64) []*metricspb.Metric {
	next := make(map[string]seriesStart, len(s.m))
	var out []*metricspb.Metric
	for _, f := range fams {
		switch f.Type {
		case Counter:
			var pts []*metricspb.NumberDataPoint
			name := ""
			for _, smp := range f.Samples {
				if strings.HasSuffix(smp.Name, "_created") && smp.Name != f.Name {
					continue
				}
				if !finite(smp.Value) {
					continue
				}
				name = smp.Name
				ts := sampleTime(smp, nowNs)
				st := s.observe(next, seriesKey(smp.Name, smp.Labels), smp.Value, ts)
				pts = append(pts, numberPoint(smp, ts, st))
			}
			if len(pts) > 0 {
				out = append(out, &metricspb.Metric{
					Name: name, Description: f.Help, Unit: f.Unit,
					Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{
						AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
						IsMonotonic:            true, DataPoints: pts,
					}},
				})
			}
		case Histogram:
			if m := s.histogram(f, next, nowNs); m != nil {
				out = append(out, m)
			}
		case Summary:
			out = append(out, s.summary(f, next, nowNs)...)
		default:
			out = append(out, gauges(f, nowNs)...)
		}
	}
	s.m = next
	return out
}

// gauges emits each sample as a gauge point, grouped by sample name.
func gauges(f *Family, nowNs uint64) []*metricspb.Metric {
	byName := map[string]*metricspb.Metric{}
	var order []string
	for _, smp := range f.Samples {
		if !finite(smp.Value) {
			continue
		}
		m, ok := byName[smp.Name]
		if !ok {
			m = &metricspb.Metric{Name: smp.Name, Description: f.Help, Unit: f.Unit, Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{}}}
			byName[smp.Name] = m
			order = append(order, smp.Name)
		}
		g := m.GetGauge()
		g.DataPoints = append(g.DataPoints, numberPoint(smp, sampleTime(smp, nowNs), 0))
	}
	out := make([]*metricspb.Metric, 0, len(order))
	for _, n := range order {
		out = append(out, byName[n])
	}
	return out
}

type histAcc struct {
	labels  []Label
	ts      uint64
	buckets map[float64]float64 // le -> cumulative count
	sum     float64
	hasSum  bool
	count   float64
	hasCnt  bool
}

func (s *starts) histogram(f *Family, next map[string]seriesStart, nowNs uint64) *metricspb.Metric {
	groups := map[string]*histAcc{}
	var order []string
	for _, smp := range f.Samples {
		suffix := strings.TrimPrefix(smp.Name, f.Name)
		if suffix == "_created" {
			continue
		}
		labels := smp.Labels
		var le string
		if suffix == "_bucket" {
			labels, le = without(smp.Labels, "le")
		}
		key := seriesKey(f.Name, labels)
		h, ok := groups[key]
		if !ok {
			h = &histAcc{labels: labels, buckets: map[float64]float64{}}
			groups[key] = h
			order = append(order, key)
		}
		h.ts = max(h.ts, sampleTime(smp, nowNs))
		switch suffix {
		case "_bucket":
			b, err := parseValue(le)
			if err != nil || math.IsNaN(b) {
				continue
			}
			h.buckets[b] = smp.Value
		case "_sum":
			h.sum, h.hasSum = smp.Value, finite(smp.Value)
		case "_count":
			h.count, h.hasCnt = smp.Value, true
		}
	}
	var pts []*metricspb.HistogramDataPoint
	for _, key := range order {
		h := groups[key]
		bounds := make([]float64, 0, len(h.buckets))
		for b := range h.buckets {
			if !math.IsInf(b, 1) {
				bounds = append(bounds, b)
			}
		}
		slices.Sort(bounds)
		total := h.count
		if inf, ok := h.buckets[math.Inf(1)]; ok && (!h.hasCnt || !finite(total)) {
			total = inf
		} else if !h.hasCnt && len(bounds) > 0 {
			total = h.buckets[bounds[len(bounds)-1]]
		}
		if !finite(total) || total < 0 {
			continue
		}
		// Prometheus buckets are cumulative; OTLP wants per-bucket counts.
		counts := make([]uint64, len(bounds)+1)
		prev := 0.0
		for i, b := range bounds {
			c := max(h.buckets[b], prev) // repair non-monotonic input
			counts[i] = uint64(c - prev)
			prev = c
		}
		total = max(total, prev)
		counts[len(bounds)] = uint64(total - prev)
		start := s.observe(next, key, total, h.ts)
		dp := &metricspb.HistogramDataPoint{
			Attributes:        attrs(h.labels),
			StartTimeUnixNano: start, TimeUnixNano: h.ts,
			Count:          uint64(total),
			BucketCounts:   counts,
			ExplicitBounds: bounds,
		}
		if h.hasSum {
			sum := h.sum
			dp.Sum = &sum
		}
		pts = append(pts, dp)
	}
	if len(pts) == 0 {
		return nil
	}
	return &metricspb.Metric{
		Name: f.Name, Description: f.Help, Unit: f.Unit,
		Data: &metricspb.Metric_Histogram{Histogram: &metricspb.Histogram{
			AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
			DataPoints:             pts,
		}},
	}
}

func (s *starts) summary(f *Family, next map[string]seriesStart, nowNs uint64) []*metricspb.Metric {
	var quantiles []*metricspb.NumberDataPoint
	sums := map[string][]*metricspb.NumberDataPoint{}
	for _, smp := range f.Samples {
		if !finite(smp.Value) {
			continue
		}
		ts := sampleTime(smp, nowNs)
		switch suffix := strings.TrimPrefix(smp.Name, f.Name); suffix {
		case "":
			quantiles = append(quantiles, numberPoint(smp, ts, 0))
		case "_sum", "_count":
			st := s.observe(next, seriesKey(smp.Name, smp.Labels), smp.Value, ts)
			sums[suffix] = append(sums[suffix], numberPoint(smp, ts, st))
		}
	}
	var out []*metricspb.Metric
	if len(quantiles) > 0 {
		out = append(out, &metricspb.Metric{
			Name: f.Name, Description: f.Help, Unit: f.Unit,
			Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: quantiles}},
		})
	}
	for _, suffix := range []string{"_sum", "_count"} {
		if pts := sums[suffix]; len(pts) > 0 {
			out = append(out, &metricspb.Metric{
				Name: f.Name + suffix, Description: f.Help,
				Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{
					AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
					IsMonotonic:            suffix == "_count", DataPoints: pts,
				}},
			})
		}
	}
	return out
}

func numberPoint(smp Sample, ts, start uint64) *metricspb.NumberDataPoint {
	return &metricspb.NumberDataPoint{
		Attributes:        attrs(smp.Labels),
		StartTimeUnixNano: start, TimeUnixNano: ts,
		Value: &metricspb.NumberDataPoint_AsDouble{AsDouble: smp.Value},
	}
}

func attrs(labels []Label) []*commonpb.KeyValue {
	if len(labels) == 0 {
		return nil
	}
	out := make([]*commonpb.KeyValue, len(labels))
	for i, l := range labels {
		out[i] = otlpx.Str(l.Name, l.Value)
	}
	return out
}

func without(labels []Label, name string) ([]Label, string) {
	out := make([]Label, 0, len(labels))
	var v string
	for _, l := range labels {
		if l.Name == name {
			v = l.Value
			continue
		}
		out = append(out, l)
	}
	return out, v
}

// seriesKey identifies a series independent of label order.
func seriesKey(name string, labels []Label) string {
	ls := make([]string, len(labels))
	for i, l := range labels {
		ls[i] = l.Name + "=" + strconv.Quote(l.Value)
	}
	sort.Strings(ls)
	return name + "{" + strings.Join(ls, ",") + "}"
}

func sampleTime(smp Sample, nowNs uint64) uint64 {
	if smp.TimestampMs > 0 {
		return uint64(smp.TimestampMs) * 1e6
	}
	return nowNs
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
