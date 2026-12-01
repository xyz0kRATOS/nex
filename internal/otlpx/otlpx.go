// Package otlpx has small helpers for building and inspecting OTLP protobufs.
package otlpx

import (
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

// Str returns a string attribute.
func Str(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

// Int returns an int attribute.
func Int(k string, v int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v}}}
}

// Bool returns a bool attribute.
func Bool(k string, v bool) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: v}}}
}

// StrValue wraps a string as an AnyValue.
func StrValue(s string) *commonpb.AnyValue {
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: s}}
}

// Get returns the string form of attribute k, or "".
func Get(attrs []*commonpb.KeyValue, k string) string {
	for _, a := range attrs {
		if a.Key == k {
			return a.Value.GetStringValue()
		}
	}
	return ""
}

// Has reports whether attribute k is present.
func Has(attrs []*commonpb.KeyValue, k string) bool {
	for _, a := range attrs {
		if a.Key == k {
			return true
		}
	}
	return false
}

// SetMissing adds each attribute from defaults that r does not already have.
func SetMissing(r *resourcepb.Resource, defaults []*commonpb.KeyValue) {
	for _, d := range defaults {
		if !Has(r.Attributes, d.Key) {
			r.Attributes = append(r.Attributes, d)
		}
	}
}

// DataPoints counts the data points in a metric.
func DataPoints(m *metricspb.Metric) int {
	switch d := m.Data.(type) {
	case *metricspb.Metric_Gauge:
		return len(d.Gauge.GetDataPoints())
	case *metricspb.Metric_Sum:
		return len(d.Sum.GetDataPoints())
	case *metricspb.Metric_Histogram:
		return len(d.Histogram.GetDataPoints())
	case *metricspb.Metric_ExponentialHistogram:
		return len(d.ExponentialHistogram.GetDataPoints())
	case *metricspb.Metric_Summary:
		return len(d.Summary.GetDataPoints())
	}
	return 0
}
