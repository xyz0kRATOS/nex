package otlpx

import (
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
)

// Point is one numeric data point.
type Point struct {
	Value float64
	Int   *int64 // set for integer points
	Attrs []*commonpb.KeyValue
}

// F returns a float point.
func F(v float64, attrs ...*commonpb.KeyValue) Point { return Point{Value: v, Attrs: attrs} }

// I returns an integer point.
func I(v int64, attrs ...*commonpb.KeyValue) Point { return Point{Int: &v, Attrs: attrs} }

func numberPoints(ts, start uint64, pts []Point) []*metricspb.NumberDataPoint {
	out := make([]*metricspb.NumberDataPoint, len(pts))
	for i, p := range pts {
		dp := &metricspb.NumberDataPoint{TimeUnixNano: ts, StartTimeUnixNano: start, Attributes: p.Attrs}
		if p.Int != nil {
			dp.Value = &metricspb.NumberDataPoint_AsInt{AsInt: *p.Int}
		} else {
			dp.Value = &metricspb.NumberDataPoint_AsDouble{AsDouble: p.Value}
		}
		out[i] = dp
	}
	return out
}

// Gauge builds a gauge metric.
func Gauge(name, unit string, ts uint64, pts ...Point) *metricspb.Metric {
	return &metricspb.Metric{Name: name, Unit: unit, Data: &metricspb.Metric_Gauge{
		Gauge: &metricspb.Gauge{DataPoints: numberPoints(ts, 0, pts)},
	}}
}

// Counter builds a cumulative monotonic sum (a counter that only goes up).
func Counter(name, unit string, ts, start uint64, pts ...Point) *metricspb.Metric {
	return &metricspb.Metric{Name: name, Unit: unit, Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{
		AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
		IsMonotonic:            true,
		DataPoints:             numberPoints(ts, start, pts),
	}}}
}

// UpDown builds a cumulative non-monotonic sum (a current amount, like bytes used).
func UpDown(name, unit string, ts uint64, pts ...Point) *metricspb.Metric {
	return &metricspb.Metric{Name: name, Unit: unit, Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{
		AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
		DataPoints:             numberPoints(ts, 0, pts),
	}}}
}
