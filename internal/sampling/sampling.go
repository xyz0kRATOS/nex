// Package sampling holds the trace-sampling pieces shared by nex-agent (tail
// sampling) and nex-server (head sampling), so both make the same decision
// for the same trace:
//
//   - Keep decides from a hash of the trace id, so every agent and the server
//     agree on which traces a probability selects.
//   - Stub strips a span that was sampled out down to what the server's RED
//     and edge aggregation needs. The agent still sends stubs; the server
//     counts them and stores nothing, so request, error and latency totals
//     stay exact while storage shrinks to the sampled traces.
package sampling

import (
	"strconv"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// StubAttr marks a span that was sampled out: the server aggregates it but
// does not store it.
const StubAttr = "nex.sampled_out"

// DecidedAttr is set (on the instrumentation scope) by an agent's tail
// sampler, so the server's head sampler leaves those spans alone.
const DecidedAttr = "nex.sampling.decided"

// AggregateKeys are the span attributes the server reads to compute RED
// metrics and service edges (HTTP status and the peer name). Stubs keep them.
var AggregateKeys = []string{
	"http.response.status_code", "http.status_code",
	"peer.service", "db.system", "db.name", "messaging.system",
	"server.address", "net.peer.name", "http.host",
}

// TraceHash maps a trace id to a well-mixed 64-bit value (FNV-1a followed by
// a splitmix64 finalizer, so ids that differ in a few bits spread evenly).
func TraceHash(traceID []byte) uint64 {
	h := uint64(14695981039346656037)
	for _, c := range traceID {
		h ^= uint64(c)
		h *= 1099511628211
	}
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	h *= 0x94d049bb133111eb
	h ^= h >> 31
	return h
}

// Keep reports whether a trace is selected at probability p (0..1). The
// decision depends only on the trace id, and a trace kept at p is also kept
// at any higher p.
func Keep(traceID []byte, p float64) bool {
	if p >= 1 {
		return true
	}
	if p <= 0 {
		return false
	}
	return TraceHash(traceID)>>11 < uint64(p*(1<<53))
}

// IsError reports whether a span failed: status ERROR or an HTTP 5xx status.
func IsError(sp *tracepb.Span) bool {
	if sp.GetStatus().GetCode() == tracepb.Status_STATUS_CODE_ERROR {
		return true
	}
	for _, kv := range sp.Attributes {
		if kv.Key == "http.response.status_code" || kv.Key == "http.status_code" {
			if httpStatus(kv.Value) >= 500 {
				return true
			}
		}
	}
	return false
}

func httpStatus(v *commonpb.AnyValue) int64 {
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_IntValue:
		return x.IntValue
	case *commonpb.AnyValue_StringValue:
		n, _ := strconv.ParseInt(x.StringValue, 10, 64)
		return n
	case *commonpb.AnyValue_DoubleValue:
		return int64(x.DoubleValue)
	}
	return 0
}

// Duration returns a span's duration in nanoseconds (0 if malformed).
func Duration(sp *tracepb.Span) uint64 {
	if sp.EndTimeUnixNano <= sp.StartTimeUnixNano {
		return 0
	}
	return sp.EndTimeUnixNano - sp.StartTimeUnixNano
}

var stubMarker = &commonpb.KeyValue{Key: StubAttr, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: true}}}

// Stub returns a copy of sp with only the fields aggregation needs: ids,
// name, kind, times, status code and AggregateKeys attributes, plus the
// StubAttr marker. Events, links, other attributes and the status message
// are dropped.
func Stub(sp *tracepb.Span) *tracepb.Span {
	attrs := make([]*commonpb.KeyValue, 0, 3)
	for _, kv := range sp.Attributes {
		for _, k := range AggregateKeys {
			if kv.Key == k {
				attrs = append(attrs, kv)
				break
			}
		}
	}
	attrs = append(attrs, stubMarker)
	st := &tracepb.Span{
		TraceId: sp.TraceId, SpanId: sp.SpanId, ParentSpanId: sp.ParentSpanId,
		Name: sp.Name, Kind: sp.Kind,
		StartTimeUnixNano: sp.StartTimeUnixNano, EndTimeUnixNano: sp.EndTimeUnixNano,
		Attributes: attrs,
	}
	if c := sp.GetStatus().GetCode(); c != tracepb.Status_STATUS_CODE_UNSET {
		st.Status = &tracepb.Status{Code: c}
	}
	return st
}

// IsStub reports whether sp carries the StubAttr marker.
func IsStub(sp *tracepb.Span) bool {
	for _, kv := range sp.Attributes {
		if kv.Key == StubAttr {
			return kv.Value.GetBoolValue() || kv.Value.GetStringValue() == "true"
		}
	}
	return false
}

// ScopeDecided reports whether a scope was emitted by an agent's sampler.
func ScopeDecided(sc *commonpb.InstrumentationScope) bool {
	for _, kv := range sc.GetAttributes() {
		if kv.Key == DecidedAttr {
			return true
		}
	}
	return false
}

// MarkDecided returns a copy of sc carrying DecidedAttr.
func MarkDecided(sc *commonpb.InstrumentationScope) *commonpb.InstrumentationScope {
	out := &commonpb.InstrumentationScope{}
	if sc != nil {
		out.Name, out.Version, out.DroppedAttributesCount = sc.Name, sc.Version, sc.DroppedAttributesCount
		out.Attributes = append(make([]*commonpb.KeyValue, 0, len(sc.Attributes)+1), sc.Attributes...)
	}
	out.Attributes = append(out.Attributes, &commonpb.KeyValue{Key: DecidedAttr, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: true}}})
	return out
}
