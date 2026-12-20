package tailsample

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/xyz0kRATOS/nex/internal/otlpx"
	"github.com/xyz0kRATOS/nex/internal/sampling"
)

type sink struct {
	mu    sync.Mutex
	kept  map[string]int // trace id -> full spans
	stubs map[string]int
	calls int
	err   error
}

func newSink() *sink { return &sink{kept: map[string]int{}, stubs: map[string]int{}} }

func (k *sink) emit(_ context.Context, rss []*tracepb.ResourceSpans) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.calls++
	for _, rs := range rss {
		for _, ss := range rs.ScopeSpans {
			if !sampling.ScopeDecided(ss.Scope) {
				panic("emitted scope not marked decided")
			}
			for _, sp := range ss.Spans {
				if sampling.IsStub(sp) {
					k.stubs[string(sp.TraceId)]++
				} else {
					k.kept[string(sp.TraceId)]++
				}
			}
		}
	}
	return k.err
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTest(cfg Config) (*Sampler, *sink, *clock) {
	k := newSink()
	s := New(cfg, k.emit, nil)
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	s.now = c.now
	return s, k, c
}

func tid(n uint64) []byte {
	b := make([]byte, 16)
	binary.BigEndian.PutUint64(b[8:], n)
	b[0] = 1
	return b
}

func span(trace []byte, n byte, dur time.Duration, mods ...func(*tracepb.Span)) *tracepb.Span {
	sp := &tracepb.Span{TraceId: trace, SpanId: []byte{n, 0, 0, 0, 0, 0, 0, 1}, Name: "op", StartTimeUnixNano: 1e18, EndTimeUnixNano: 1e18 + uint64(dur)}
	for _, m := range mods {
		m(sp)
	}
	return sp
}

func batch(svc string, spans ...*tracepb.Span) []*tracepb.ResourceSpans {
	return []*tracepb.ResourceSpans{{
		Resource:   &resourcepb.Resource{Attributes: []*commonpb.KeyValue{otlpx.Str("service.name", svc)}},
		ScopeSpans: []*tracepb.ScopeSpans{{Scope: &commonpb.InstrumentationScope{Name: "lib"}, Spans: spans}},
	}}
}

func errStatus(sp *tracepb.Span) { sp.Status = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR} }

func http500(sp *tracepb.Span) {
	sp.Attributes = append(sp.Attributes, otlpx.Int("http.response.status_code", 503))
}

func TestDecisions(t *testing.T) {
	s, k, c := newTest(Config{
		Probability: 0, DecisionWait: 10 * time.Second, SlowThreshold: time.Second,
		ServiceSlow: map[string]time.Duration{"fast": 100 * time.Millisecond}, MaxSpans: 1000,
	})
	ctx := context.Background()
	s.Offer(ctx, batch("api", span(tid(1), 1, time.Millisecond), span(tid(1), 2, time.Millisecond, errStatus))) // error
	s.Offer(ctx, batch("api", span(tid(2), 1, time.Millisecond, http500)))                                      // HTTP 5xx
	s.Offer(ctx, batch("api", span(tid(3), 1, 2*time.Second), span(tid(3), 2, time.Millisecond)))               // slow
	s.Offer(ctx, batch("api", span(tid(4), 1, 200*time.Millisecond)))                                           // ordinary: p=0 drops
	s.Offer(ctx, batch("fast", span(tid(5), 1, 200*time.Millisecond)))                                          // slow for "fast"
	s.Offer(ctx, batch("api", &tracepb.Span{TraceId: []byte{1, 2}, SpanId: []byte{1}}))                         // no trace id: passed through

	if k.calls != 1 || k.kept[string([]byte{1, 2})] != 1 {
		t.Fatalf("invalid trace ids pass straight through: calls=%d", k.calls)
	}
	if st := s.Stats(); st.BufferedTraces != 5 || st.BufferedSpans != 7 {
		t.Fatalf("buffered = %+v", st)
	}
	// Nothing is decided before the window closes.
	c.t = c.t.Add(9 * time.Second)
	s.decideExpired(ctx, false)
	if len(k.kept) != 1 {
		t.Fatal("decided before the window closed")
	}
	c.t = c.t.Add(2 * time.Second)
	s.decideExpired(ctx, false)
	for _, n := range []uint64{1, 3} {
		if k.kept[string(tid(n))] != 2 {
			t.Errorf("trace %d: kept %d spans, want 2", n, k.kept[string(tid(n))])
		}
	}
	if k.kept[string(tid(2))] != 1 || k.kept[string(tid(5))] != 1 {
		t.Error("5xx trace and per-service slow trace must be kept")
	}
	if k.kept[string(tid(4))] != 0 || k.stubs[string(tid(4))] != 1 {
		t.Error("ordinary trace at p=0 must become a stub")
	}
	st := s.Stats()
	if st.KeptError != 2 || st.KeptSlow != 2 || st.Dropped != 1 || st.BufferedSpans != 0 || st.SpansStubbed != 1 || st.SpansKept != 7 {
		t.Errorf("stats = %+v", st)
	}

	// A late span follows its trace's decision.
	s.Offer(ctx, batch("api", span(tid(1), 9, time.Millisecond)))
	s.Offer(ctx, batch("api", span(tid(4), 9, time.Millisecond)))
	if k.kept[string(tid(1))] != 3 || k.stubs[string(tid(4))] != 2 || s.Stats().LateSpans != 2 {
		t.Error("late spans must follow the trace's decision")
	}
}

// Two agents seeing different parts of the same traces make the same
// probabilistic decision.
func TestDeterministicAcrossAgents(t *testing.T) {
	cfg := Config{Probability: 0.3, DecisionWait: time.Second, MaxSpans: 100_000}
	a, ka, _ := newTest(cfg)
	b, kb, _ := newTest(cfg)
	ctx := context.Background()
	for i := range uint64(2000) {
		a.Offer(ctx, batch("frontend", span(tid(i*7919), 1, time.Millisecond)))
		b.Offer(ctx, batch("backend", span(tid(i*7919), 2, time.Millisecond)))
	}
	a.decideExpired(ctx, true)
	b.decideExpired(ctx, true)
	if len(ka.kept) != len(kb.kept) {
		t.Fatalf("agents disagree: %d vs %d traces kept", len(ka.kept), len(kb.kept))
	}
	for id := range ka.kept {
		if kb.kept[id] == 0 {
			t.Fatal("agents disagree on a trace")
		}
	}
	if f := float64(len(ka.kept)) / 2000; f < 0.25 || f > 0.35 {
		t.Errorf("kept %.3f, want ~0.3", f)
	}
}

func TestMemoryBound(t *testing.T) {
	s, k, _ := newTest(Config{Probability: 1, DecisionWait: time.Hour, MaxSpans: 100})
	ctx := context.Background()
	for i := range uint64(1000) {
		s.Offer(ctx, batch("api", span(tid(i), 1, time.Millisecond), span(tid(i), 2, time.Millisecond)))
		if st := s.Stats(); st.BufferedSpans > 100 {
			t.Fatalf("buffered %d spans over a cap of 100", st.BufferedSpans)
		}
	}
	st := s.Stats()
	if st.DecidedEarly < 900 || len(k.kept) < 900 {
		t.Errorf("oldest traces should be decided early: %+v, emitted %d", st, len(k.kept))
	}
	// The oldest traces went first.
	if k.kept[string(tid(0))] != 2 || k.kept[string(tid(999))] != 0 {
		t.Error("eviction is not oldest-first")
	}
	if len(s.decided) > 100 || len(s.order)-s.head > 100 {
		t.Errorf("bookkeeping grew: decided=%d order=%d", len(s.decided), len(s.order)-s.head)
	}
}

func TestRunFlushesOnStop(t *testing.T) {
	k := newSink()
	k.err = errors.New("pipeline busy")
	s := New(Config{Probability: 1, DecisionWait: time.Hour}, k.emit, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	s.Offer(context.Background(), batch("api", span(tid(1), 1, time.Millisecond)))
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
	if k.kept[string(tid(1))] != 1 || s.Stats().EmitErrors != 1 || s.Stats().BufferedSpans != 0 {
		t.Errorf("stop must flush buffered traces: %+v", s.Stats())
	}
}

func TestRunDecidesOnTick(t *testing.T) {
	k := newSink()
	s := New(Config{Probability: 1, DecisionWait: 50 * time.Millisecond}, k.emit, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	s.Offer(ctx, batch("api", span(tid(1), 1, time.Millisecond)))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		k.mu.Lock()
		n := k.kept[string(tid(1))]
		k.mu.Unlock()
		if n == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("trace not decided after its window")
}

func BenchmarkOffer(b *testing.B) {
	s := New(Config{Probability: 0.1, DecisionWait: time.Second, SlowThreshold: time.Second, MaxSpans: 50_000},
		func(context.Context, []*tracepb.ResourceSpans) error { return nil }, nil)
	ctx := context.Background()
	var spans []*tracepb.Span
	for i := range uint64(200) {
		spans = append(spans, span(tid(i/4), byte(i%4), time.Millisecond))
	}
	rs := batch("api", spans...)
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		for j, sp := range spans {
			binary.BigEndian.PutUint64(sp.TraceId[8:], uint64(i)*1000+uint64(j/4))
		}
		s.Offer(ctx, rs)
		if i%10 == 9 {
			s.decideExpired(ctx, true)
		}
	}
}
