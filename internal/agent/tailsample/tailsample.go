// Package tailsample is the agent's tail-based trace sampler. Spans are held
// per trace id for a decision window; when it closes the whole trace is
// kept if any span failed (status ERROR or HTTP 5xx) or was slow, and
// otherwise kept with a fixed probability decided from a hash of the trace
// id (sampling.Keep), so several agents seeing parts of one trace agree.
//
// Spans of traces that are not kept are not discarded: they are reduced to
// stubs (sampling.Stub) that the server counts in RED metrics and service
// edges without storing them, so request, error and latency totals stay
// exact while only the sampled traces take disk space.
//
// Memory is bounded by MaxSpans: past it the oldest traces are decided
// early. Decisions are remembered for a while so late spans of a trace
// follow it.
package tailsample

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/xyz0kRATOS/nex/internal/otlpx"
	"github.com/xyz0kRATOS/nex/internal/sampling"
)

// Config tunes the sampler.
type Config struct {
	Probability   float64       // keep share of traces without errors or slow spans
	DecisionWait  time.Duration // how long a trace's spans are buffered
	SlowThreshold time.Duration // a span at least this long keeps its trace (0 = off)
	ServiceSlow   map[string]time.Duration
	MaxSpans      int // buffered spans; past it the oldest traces are decided early
}

// Emit receives decided spans (kept spans and stubs).
type Emit func(ctx context.Context, rs []*tracepb.ResourceSpans) error

type traceID [16]byte

type item struct {
	res   *tracepb.ResourceSpans // source resource (Resource and SchemaUrl)
	scope *tracepb.ScopeSpans    // source scope (Scope and SchemaUrl)
	span  *tracepb.Span
}

type trace struct {
	id          traceID
	first       time.Time
	items       []item
	interesting bool // has an error or slow span: always kept
	err         bool
}

// Sampler is safe for concurrent use.
type Sampler struct {
	cfg  Config
	emit Emit
	log  *slog.Logger
	now  func() time.Time

	mu     sync.Mutex
	traces map[traceID]*trace
	order  []*trace // by first span; decided traces are skipped lazily
	head   int
	spans  int
	// recent decisions, so late spans follow their trace (FIFO-bounded)
	decided    map[traceID]bool
	decidedLog []traceID
	decidedPos int

	keptErr, keptSlow, keptProb, dropped atomic.Int64
	spansKept, spansStubbed, forced      atomic.Int64
	late, emitErrors                     atomic.Int64
}

// New returns a sampler. Call Run to start deciding.
func New(cfg Config, emit Emit, log *slog.Logger) *Sampler {
	if cfg.DecisionWait <= 0 {
		cfg.DecisionWait = 10 * time.Second
	}
	if cfg.MaxSpans <= 0 {
		cfg.MaxSpans = 50_000
	}
	return &Sampler{
		cfg: cfg, emit: emit, log: log, now: time.Now,
		traces: map[traceID]*trace{}, decided: map[traceID]bool{},
		decidedLog: make([]traceID, cfg.MaxSpans),
	}
}

func (s *Sampler) slowFor(svc string) time.Duration {
	if d, ok := s.cfg.ServiceSlow[svc]; ok && d > 0 {
		return d
	}
	return s.cfg.SlowThreshold
}

// Offer buffers spans. It never blocks on the exporter: spans of traces
// already decided, and traces decided early to stay under MaxSpans, are
// emitted synchronously after the lock is released.
func (s *Sampler) Offer(ctx context.Context, rss []*tracepb.ResourceSpans) {
	now := s.now()
	var out decisions
	s.mu.Lock()
	for _, rs := range rss {
		slow := s.slowFor(otlpx.Get(rs.GetResource().GetAttributes(), "service.name"))
		for _, ss := range rs.ScopeSpans {
			for _, sp := range ss.Spans {
				it := item{res: rs, scope: ss, span: sp}
				if len(sp.TraceId) != 16 || traceID(sp.TraceId) == (traceID{}) {
					out.add(it, true) // no trace to group by; the server decides
					continue
				}
				id := traceID(sp.TraceId)
				if keep, ok := s.decided[id]; ok {
					s.late.Add(1)
					out.add(it, keep)
					continue
				}
				t := s.traces[id]
				if t == nil {
					t = &trace{id: id, first: now}
					s.traces[id] = t
					s.order = append(s.order, t)
				}
				t.items = append(t.items, it)
				s.spans++
				if sampling.IsError(sp) {
					t.interesting, t.err = true, true
				} else if slow > 0 && sampling.Duration(sp) >= uint64(slow) {
					t.interesting = true
				}
			}
		}
	}
	for s.spans > s.cfg.MaxSpans {
		t := s.popOldestLocked()
		if t == nil {
			break
		}
		s.forced.Add(1)
		s.decideLocked(t, &out)
	}
	s.mu.Unlock()
	s.flush(ctx, &out)
}

// popOldestLocked removes and returns the oldest undecided trace.
func (s *Sampler) popOldestLocked() *trace {
	for s.head < len(s.order) {
		t := s.order[s.head]
		s.order[s.head] = nil
		s.head++
		if s.traces[t.id] == t {
			s.compactLocked()
			return t
		}
	}
	s.compactLocked()
	return nil
}

// compactLocked reclaims the consumed front of the order slice.
func (s *Sampler) compactLocked() {
	if s.head > 1024 && s.head*2 > len(s.order) {
		n := copy(s.order, s.order[s.head:])
		clear(s.order[n:])
		s.order = s.order[:n]
		s.head = 0
	}
}

func (s *Sampler) decideLocked(t *trace, out *decisions) {
	delete(s.traces, t.id)
	s.spans -= len(t.items)
	keep := t.interesting || sampling.Keep(t.id[:], s.cfg.Probability)
	switch {
	case t.err:
		s.keptErr.Add(1)
	case t.interesting:
		s.keptSlow.Add(1)
	case keep:
		s.keptProb.Add(1)
	default:
		s.dropped.Add(1)
	}
	// Remember the decision; the oldest one is forgotten.
	if old := s.decidedLog[s.decidedPos]; old != (traceID{}) {
		delete(s.decided, old)
	}
	s.decidedLog[s.decidedPos] = t.id
	s.decidedPos = (s.decidedPos + 1) % len(s.decidedLog)
	s.decided[t.id] = keep
	for _, it := range t.items {
		out.add(it, keep)
	}
}

// decideExpired decides every trace whose window has closed (all of them
// when all is true).
func (s *Sampler) decideExpired(ctx context.Context, all bool) {
	cutoff := s.now().Add(-s.cfg.DecisionWait)
	var out decisions
	s.mu.Lock()
	for s.head < len(s.order) {
		t := s.order[s.head]
		if s.traces[t.id] != t { // already decided early
			s.order[s.head] = nil
			s.head++
			continue
		}
		if !all && t.first.After(cutoff) {
			break
		}
		s.order[s.head] = nil
		s.head++
		s.decideLocked(t, &out)
	}
	s.compactLocked()
	s.mu.Unlock()
	s.flush(ctx, &out)
}

// Run decides traces as their windows close. When ctx is cancelled it
// decides everything still buffered, emits it and returns.
func (s *Sampler) Run(ctx context.Context) {
	tick := time.NewTicker(max(s.cfg.DecisionWait/10, 100*time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			s.decideExpired(ctx, false)
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			s.decideExpired(flushCtx, true)
			cancel()
			return
		}
	}
}

func (s *Sampler) flush(ctx context.Context, d *decisions) {
	if len(d.items) == 0 {
		return
	}
	kept := 0
	for _, k := range d.keep {
		if k {
			kept++
		}
	}
	s.spansKept.Add(int64(kept))
	s.spansStubbed.Add(int64(len(d.keep) - kept))
	rs := d.build()
	if err := s.emit(ctx, rs); err != nil {
		s.emitErrors.Add(1)
		if s.log != nil {
			s.log.Warn("sampler could not hand spans to the pipeline; spans lost", "spans", len(d.items), "err", err)
		}
	}
}

// Stats is a snapshot of sampler counters.
type Stats struct {
	BufferedTraces int   `json:"buffered_traces"`
	BufferedSpans  int   `json:"buffered_spans"`
	KeptError      int64 `json:"traces_kept_error"`
	KeptSlow       int64 `json:"traces_kept_slow"`
	KeptSampled    int64 `json:"traces_kept_sampled"`
	Dropped        int64 `json:"traces_sampled_out"`
	SpansKept      int64 `json:"spans_kept"`
	SpansStubbed   int64 `json:"spans_stubbed"` // sent as RED-only stubs
	DecidedEarly   int64 `json:"traces_decided_early"`
	LateSpans      int64 `json:"late_spans"`
	EmitErrors     int64 `json:"emit_errors"`
}

// Stats returns current counters.
func (s *Sampler) Stats() Stats {
	s.mu.Lock()
	bt, bs := len(s.traces), s.spans
	s.mu.Unlock()
	return Stats{
		BufferedTraces: bt, BufferedSpans: bs,
		KeptError: s.keptErr.Load(), KeptSlow: s.keptSlow.Load(), KeptSampled: s.keptProb.Load(), Dropped: s.dropped.Load(),
		SpansKept: s.spansKept.Load(), SpansStubbed: s.spansStubbed.Load(), DecidedEarly: s.forced.Load(),
		LateSpans: s.late.Load(), EmitErrors: s.emitErrors.Load(),
	}
}

// decisions collects decided spans for one emit call.
type decisions struct {
	items []item
	keep  []bool
}

func (d *decisions) add(it item, keep bool) {
	d.items = append(d.items, it)
	d.keep = append(d.keep, keep)
}

// build regroups decided spans by their source resource and scope. Each
// scope is marked decided (sampling.DecidedAttr) so the server's head
// sampler leaves it alone; dropped spans become stubs.
func (d *decisions) build() []*tracepb.ResourceSpans {
	type scopeKey struct {
		scope *tracepb.ScopeSpans
		keep  bool
	}
	var out []*tracepb.ResourceSpans
	byRes := map[*tracepb.ResourceSpans]*tracepb.ResourceSpans{}
	byScope := map[scopeKey]*tracepb.ScopeSpans{}
	marked := map[*commonpb.InstrumentationScope]*commonpb.InstrumentationScope{}
	for i, it := range d.items {
		keep := d.keep[i]
		r := byRes[it.res]
		if r == nil {
			r = &tracepb.ResourceSpans{Resource: it.res.Resource, SchemaUrl: it.res.SchemaUrl}
			byRes[it.res] = r
			out = append(out, r)
		}
		k := scopeKey{it.scope, keep}
		ss := byScope[k]
		if ss == nil {
			sc, ok := marked[it.scope.Scope]
			if !ok {
				sc = sampling.MarkDecided(it.scope.Scope)
				marked[it.scope.Scope] = sc
			}
			ss = &tracepb.ScopeSpans{Scope: sc, SchemaUrl: it.scope.SchemaUrl}
			byScope[k] = ss
			r.ScopeSpans = append(r.ScopeSpans, ss)
		}
		sp := it.span
		if !keep {
			sp = sampling.Stub(sp)
		}
		ss.Spans = append(ss.Spans, sp)
	}
	return out
}
