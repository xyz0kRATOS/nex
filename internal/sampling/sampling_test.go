package sampling

import (
	"encoding/binary"
	"math/rand/v2"
	"testing"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

func tid(n uint64) []byte {
	b := make([]byte, 16)
	binary.BigEndian.PutUint64(b[8:], n)
	return b
}

func TestKeepRateAndConsistency(t *testing.T) {
	const n = 100_000
	for _, p := range []float64{0.01, 0.1, 0.5} {
		kept := 0
		for i := range uint64(n) {
			id := tid(i) // sequential ids: the hash must still spread them
			k := Keep(id, p)
			if k {
				kept++
				// A trace kept at p is kept at every higher p.
				if !Keep(id, p+0.1) {
					t.Fatalf("p=%v: kept at p but not at p+0.1", p)
				}
			}
			if k != Keep(id, p) {
				t.Fatal("not deterministic")
			}
		}
		got := float64(kept) / n
		if got < p*0.9 || got > p*1.1 {
			t.Errorf("p=%v: kept %.4f", p, got)
		}
	}
	if !Keep(tid(1), 1) || Keep(tid(1), 0) {
		t.Error("p=1 must keep everything, p=0 nothing")
	}
}

func TestKeepRandomIDs(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	kept := 0
	for range 50_000 {
		id := make([]byte, 16)
		for i := range id {
			id[i] = byte(r.Uint32())
		}
		if Keep(id, 0.25) {
			kept++
		}
	}
	if f := float64(kept) / 50_000; f < 0.23 || f > 0.27 {
		t.Errorf("kept %.3f, want ~0.25", f)
	}
}

func kv(k string, v any) *commonpb.KeyValue {
	switch x := v.(type) {
	case int:
		return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: int64(x)}}}
	case float64:
		return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: x}}}
	default:
		return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v.(string)}}}
	}
}

func TestIsError(t *testing.T) {
	cases := []struct {
		sp   *tracepb.Span
		want bool
	}{
		{&tracepb.Span{}, false},
		{&tracepb.Span{Status: &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR}}, true},
		{&tracepb.Span{Attributes: []*commonpb.KeyValue{kv("http.response.status_code", 503)}}, true},
		{&tracepb.Span{Attributes: []*commonpb.KeyValue{kv("http.status_code", "500")}}, true},
		{&tracepb.Span{Attributes: []*commonpb.KeyValue{kv("http.status_code", 502.0)}}, true},
		{&tracepb.Span{Attributes: []*commonpb.KeyValue{kv("http.response.status_code", 404)}}, false},
	}
	for i, c := range cases {
		if got := IsError(c.sp); got != c.want {
			t.Errorf("case %d: IsError = %v", i, got)
		}
	}
	if Duration(&tracepb.Span{StartTimeUnixNano: 10, EndTimeUnixNano: 5}) != 0 || Duration(&tracepb.Span{StartTimeUnixNano: 5, EndTimeUnixNano: 15}) != 10 {
		t.Error("Duration")
	}
}

func TestStub(t *testing.T) {
	sp := &tracepb.Span{
		TraceId: tid(7), SpanId: []byte{1, 2, 3, 4, 5, 6, 7, 8}, ParentSpanId: []byte{8, 7, 6, 5, 4, 3, 2, 1},
		Name: "GET /x", Kind: tracepb.Span_SPAN_KIND_CLIENT, StartTimeUnixNano: 1, EndTimeUnixNano: 9,
		Status:     &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "secret detail"},
		Attributes: []*commonpb.KeyValue{kv("db.system", "postgresql"), kv("db.statement", "SELECT secret"), kv("http.status_code", 500)},
		Events:     []*tracepb.Span_Event{{Name: "exception"}},
	}
	st := Stub(sp)
	if !IsStub(st) || IsStub(sp) {
		t.Fatal("IsStub")
	}
	if st.Name != sp.Name || st.Kind != sp.Kind || st.EndTimeUnixNano != 9 || string(st.ParentSpanId) != string(sp.ParentSpanId) {
		t.Error("stub lost an aggregation field")
	}
	if st.Status.GetCode() != tracepb.Status_STATUS_CODE_ERROR || st.Status.Message != "" || len(st.Events) != 0 {
		t.Error("stub status/events")
	}
	keys := map[string]bool{}
	for _, a := range st.Attributes {
		keys[a.Key] = true
	}
	if !keys["db.system"] || !keys["http.status_code"] || keys["db.statement"] || !keys[StubAttr] {
		t.Errorf("stub attributes = %v", keys)
	}
	if Stub(&tracepb.Span{}).Status != nil {
		t.Error("unset status should stay nil")
	}
}

func TestScopeDecided(t *testing.T) {
	if ScopeDecided(nil) {
		t.Fatal("nil scope")
	}
	orig := &commonpb.InstrumentationScope{Name: "lib", Version: "1", Attributes: []*commonpb.KeyValue{kv("a", "b")}}
	m := MarkDecided(orig)
	if !ScopeDecided(m) || ScopeDecided(orig) || m.Name != "lib" || len(orig.Attributes) != 1 {
		t.Error("MarkDecided must copy and mark")
	}
	if !ScopeDecided(MarkDecided(nil)) {
		t.Error("MarkDecided(nil)")
	}
}

func BenchmarkKeep(b *testing.B) {
	id := tid(42)
	for range b.N {
		Keep(id, 0.1)
	}
}
