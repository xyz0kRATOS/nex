// Package pipeline batches telemetry from collectors and receivers, ships it
// through an Exporter, and spills to the on-disk spool whenever the server is
// slow or unreachable.
//
//	Add*() ─▶ in (bounded) ─▶ batcher ─▶ queue (bounded) ─▶ sender ─▶ Exporter
//	                                  └─ full ─▶ spool ◀─ retryable failure
//
// The sender drains the spool (oldest first) before taking new batches, backs
// off exponentially while the exporter fails, and drops a batch only when the
// exporter reports a permanent error or the spool cap evicts it. On shutdown,
// anything not yet delivered is written to the spool.
package pipeline

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/xyz0kRATOS/nex/internal/agent/spool"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// Signal identifies a telemetry type.
type Signal uint8

// Signals.
const (
	Logs    Signal = 1
	Metrics Signal = 2
	Traces  Signal = 3
)

// LogValue makes slog print the name instead of the number.
func (s Signal) LogValue() slog.Value { return slog.StringValue(s.String()) }

func (s Signal) String() string {
	switch s {
	case Logs:
		return "logs"
	case Metrics:
		return "metrics"
	case Traces:
		return "traces"
	}
	return "unknown"
}

// Exporter delivers one encoded OTLP Export*ServiceRequest.
type Exporter interface {
	Export(ctx context.Context, sig Signal, payload []byte) error
}

// PermanentError marks an export failure that retrying will not fix (for
// example the server rejected the payload as malformed). The batch is dropped.
type PermanentError struct{ Err error }

func (e PermanentError) Error() string { return "permanent: " + e.Err.Error() }
func (e PermanentError) Unwrap() error { return e.Err }

// ErrBusy is returned by Add* when the pipeline input is full and ctx expired.
var ErrBusy = errors.New("pipeline busy")

// Config tunes the pipeline.
type Config struct {
	MaxItems   int           // flush a signal's batch at this many items
	MaxWait    time.Duration // ...or when its oldest item is this old
	QueueSize  int           // encoded batches held in memory before spilling to disk
	MinBackoff time.Duration
	MaxBackoff time.Duration
	// Processor, if set, rewrites logs and spans (e.g. redaction) in the
	// producer's goroutine before they are queued, so every source — the
	// collectors and the OTLP receiver — goes through it.
	Processor Processor
}

// Processor modifies telemetry in place before it is batched.
type Processor interface {
	Logs(rl []*logspb.ResourceLogs)
	Traces(rs []*tracepb.ResourceSpans)
}

type input struct {
	sig     Signal
	logs    []*logspb.ResourceLogs
	metrics []*metricspb.ResourceMetrics
	traces  []*tracepb.ResourceSpans
	items   int
}

type batch struct {
	sig     Signal
	items   int
	payload []byte
}

// Pipeline is safe for concurrent use.
type Pipeline struct {
	cfg   Config
	exp   Exporter
	spool *spool.Spool
	log   *slog.Logger

	in    chan input
	queue chan batch
	// spooled wakes an idle sender when a batch is written to the spool.
	// Without it, a batch spilled while the sender waits on an empty queue
	// would sit on disk until the next batch arrived.
	spooled chan struct{}

	received [4]atomic.Int64
	sent     [4]atomic.Int64
	batches  atomic.Int64
	failures atomic.Int64
	dropped  atomic.Int64 // permanent export errors
	lastOK   atomic.Int64 // unix nanos
	lastErr  atomic.Value // string

	// sampler, if set, receives AddTraces input (tail sampling) and hands
	// back what it decided through AddSampledTraces.
	sampler TraceSampler

	wg sync.WaitGroup
}

// TraceSampler intercepts traces before batching (see internal/agent/tailsample).
type TraceSampler interface {
	Offer(ctx context.Context, rs []*tracepb.ResourceSpans)
}

// SetTraceSampler routes AddTraces through s. Call before producers start.
func (p *Pipeline) SetTraceSampler(s TraceSampler) { p.sampler = s }

// New creates a pipeline. Call Run to start it.
func New(cfg Config, exp Exporter, sp *spool.Spool, log *slog.Logger) *Pipeline {
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 8
	}
	if cfg.MinBackoff <= 0 {
		cfg.MinBackoff = time.Second
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = 30 * time.Second
	}
	p := &Pipeline{
		cfg: cfg, exp: exp, spool: sp, log: log,
		in:      make(chan input, 256),
		queue:   make(chan batch, cfg.QueueSize),
		spooled: make(chan struct{}, 1),
	}
	p.lastErr.Store("")
	return p
}

// AddLogs enqueues log records, blocking until accepted or ctx is done.
func (p *Pipeline) AddLogs(ctx context.Context, rl []*logspb.ResourceLogs) error {
	n := 0
	for _, r := range rl {
		for _, s := range r.GetScopeLogs() {
			n += len(s.GetLogRecords())
		}
	}
	if n > 0 && p.cfg.Processor != nil {
		p.cfg.Processor.Logs(rl)
	}
	return p.add(ctx, input{sig: Logs, logs: rl, items: n})
}

// AddMetrics enqueues metrics; items are counted as data points.
func (p *Pipeline) AddMetrics(ctx context.Context, rm []*metricspb.ResourceMetrics) error {
	n := 0
	for _, r := range rm {
		for _, s := range r.GetScopeMetrics() {
			for _, m := range s.GetMetrics() {
				n += otlpx.DataPoints(m)
			}
		}
	}
	return p.add(ctx, input{sig: Metrics, metrics: rm, items: n})
}

// AddTraces enqueues spans, through the trace sampler when one is set.
func (p *Pipeline) AddTraces(ctx context.Context, rs []*tracepb.ResourceSpans) error {
	if p.sampler != nil {
		p.sampler.Offer(ctx, rs)
		return nil
	}
	return p.AddSampledTraces(ctx, rs)
}

// AddSampledTraces enqueues spans, bypassing the trace sampler.
func (p *Pipeline) AddSampledTraces(ctx context.Context, rs []*tracepb.ResourceSpans) error {
	n := 0
	for _, r := range rs {
		for _, s := range r.GetScopeSpans() {
			n += len(s.GetSpans())
		}
	}
	if n > 0 && p.cfg.Processor != nil {
		p.cfg.Processor.Traces(rs)
	}
	return p.add(ctx, input{sig: Traces, traces: rs, items: n})
}

func (p *Pipeline) add(ctx context.Context, in input) error {
	if in.items == 0 {
		return nil
	}
	select {
	case p.in <- in:
		p.received[in.sig].Add(int64(in.items))
		return nil
	case <-ctx.Done():
		return ErrBusy
	}
}

// Run processes until ctx is cancelled, then flushes everything undelivered to
// the spool and returns.
func (p *Pipeline) Run(ctx context.Context) {
	p.wg.Add(2)
	go func() { defer p.wg.Done(); p.batcher(ctx) }()
	go func() { defer p.wg.Done(); p.sender(ctx) }()
	p.wg.Wait()
}

// ---------------------------------------------------------------- batcher ---

type pending struct {
	logs    []*logspb.ResourceLogs
	metrics []*metricspb.ResourceMetrics
	traces  []*tracepb.ResourceSpans
	items   int
	since   time.Time
	// byResource merges inputs that share a *Resource pointer (collectors reuse
	// one per source) so a batch carries each resource once.
	logIdx map[*resourcepb.Resource]*logspb.ResourceLogs
}

func (p *Pipeline) batcher(ctx context.Context) {
	var pend [4]pending
	tick := time.NewTicker(p.tickInterval())
	defer tick.Stop()

	flush := func(sig Signal) {
		b := &pend[sig]
		if b.items == 0 {
			return
		}
		payload, err := encode(sig, b)
		items := b.items
		pend[sig] = pending{}
		if err != nil {
			p.log.Error("encode batch", "signal", sig, "err", err)
			p.dropped.Add(int64(items))
			return
		}
		p.enqueue(batch{sig: sig, items: items, payload: payload})
	}

	for {
		select {
		case in := <-p.in:
			b := &pend[in.sig]
			if b.items == 0 {
				b.since = time.Now()
			}
			merge(b, in)
			if b.items >= p.cfg.MaxItems {
				flush(in.sig)
			}
		case now := <-tick.C:
			for _, s := range []Signal{Logs, Metrics, Traces} {
				if pend[s].items > 0 && now.Sub(pend[s].since) >= p.cfg.MaxWait {
					flush(s)
				}
			}
		case <-ctx.Done():
			// Drain whatever producers already handed us, then flush.
			for {
				select {
				case in := <-p.in:
					merge(&pend[in.sig], in)
					continue
				default:
				}
				break
			}
			for _, s := range []Signal{Logs, Metrics, Traces} {
				flush(s)
			}
			close(p.queue)
			return
		}
	}
}

func (p *Pipeline) tickInterval() time.Duration {
	t := p.cfg.MaxWait / 4
	if t < 10*time.Millisecond {
		t = 10 * time.Millisecond
	}
	return t
}

func merge(b *pending, in input) {
	b.items += in.items
	switch in.sig {
	case Logs:
		if b.logIdx == nil {
			b.logIdx = map[*resourcepb.Resource]*logspb.ResourceLogs{}
		}
		for _, rl := range in.logs {
			if prev, ok := b.logIdx[rl.Resource]; ok && rl.Resource != nil && prev.SchemaUrl == rl.SchemaUrl {
				prev.ScopeLogs = append(prev.ScopeLogs, rl.ScopeLogs...)
				continue
			}
			b.logIdx[rl.Resource] = rl
			b.logs = append(b.logs, rl)
		}
	case Metrics:
		b.metrics = append(b.metrics, in.metrics...)
	case Traces:
		b.traces = append(b.traces, in.traces...)
	}
}

func encode(sig Signal, b *pending) ([]byte, error) {
	var m proto.Message
	switch sig {
	case Logs:
		m = &collogspb.ExportLogsServiceRequest{ResourceLogs: b.logs}
	case Metrics:
		m = &colmetricspb.ExportMetricsServiceRequest{ResourceMetrics: b.metrics}
	default:
		m = &coltracepb.ExportTraceServiceRequest{ResourceSpans: b.traces}
	}
	return proto.Marshal(m)
}

// enqueue hands a batch to the sender, spilling to disk if the queue is full.
func (p *Pipeline) enqueue(b batch) {
	select {
	case p.queue <- b:
	default:
		p.toSpool(b)
	}
}

func (p *Pipeline) toSpool(b batch) {
	if err := p.spool.Put(uint8(b.sig), b.items, b.payload); err != nil {
		p.log.Error("spool write failed; batch lost", "signal", b.sig, "items", b.items, "err", err)
		p.dropped.Add(int64(b.items))
		return
	}
	select {
	case p.spooled <- struct{}{}:
	default: // a wake-up is already pending
	}
}

// ----------------------------------------------------------------- sender ---

func (p *Pipeline) sender(ctx context.Context) {
	backoff := time.Duration(0)
	wait := func(d time.Duration) bool {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
			return true
		case <-ctx.Done():
			return false
		}
	}
	// While an outage lasts, repeat the warning with the current error at
	// most once a minute: the cause often changes (an unreachable address,
	// then a TLS or token error) and only the first one would be logged.
	var lastWarn time.Time
	fail := func(sig Signal, err error) {
		p.failures.Add(1)
		p.lastErr.Store(err.Error())
		if backoff == 0 {
			backoff = p.cfg.MinBackoff
			lastWarn = time.Now()
			p.log.Warn("export failed; buffering to disk and retrying", "signal", sig, "err", err)
		} else {
			backoff = min(backoff*2, p.cfg.MaxBackoff)
			if time.Since(lastWarn) >= time.Minute {
				lastWarn = time.Now()
				p.log.Warn("export still failing; buffering to disk and retrying", "signal", sig, "err", err)
			}
		}
	}
	succeed := func(sig Signal, items int) {
		if backoff != 0 {
			p.log.Info("export recovered", "signal", sig)
		}
		backoff = 0
		p.sent[sig].Add(int64(items))
		p.batches.Add(1)
		p.lastOK.Store(time.Now().UnixNano())
	}

	for {
		if ctx.Err() != nil {
			p.drainOnShutdown()
			return
		}
		if backoff > 0 {
			// Jitter avoids synchronised retries from many agents.
			if !wait(backoff/2 + rand.N(backoff/2+1)) { //nolint:gosec // jitter, not security-sensitive
				continue
			}
		}

		// Spooled data first: it is the oldest.
		if e, payload, err := p.spool.Oldest(); err == nil {
			err := p.export(ctx, Signal(e.Kind), payload)
			switch {
			case err == nil:
				p.spool.Remove(e.Seq)
				succeed(Signal(e.Kind), e.Items)
			case isPermanent(err):
				p.spool.Remove(e.Seq)
				p.drop(Signal(e.Kind), e.Items, err)
			default:
				fail(Signal(e.Kind), err)
			}
			continue
		}

		var b batch
		var ok bool
		if backoff > 0 {
			// While unhealthy, move queued batches to disk instead of blocking producers.
			select {
			case b, ok = <-p.queue:
			default:
				continue
			}
		} else {
			select {
			case b, ok = <-p.queue:
			case <-p.spooled:
				continue // something reached the spool: send it from the top of the loop
			case <-ctx.Done():
				continue
			}
		}
		if !ok {
			return
		}
		err := p.export(ctx, b.sig, b.payload)
		switch {
		case err == nil:
			succeed(b.sig, b.items)
		case isPermanent(err):
			p.drop(b.sig, b.items, err)
		default:
			p.toSpool(b)
			fail(b.sig, err)
		}
	}
}

func (p *Pipeline) export(ctx context.Context, sig Signal, payload []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return p.exp.Export(ctx, sig, payload)
}

func (p *Pipeline) drop(sig Signal, items int, err error) {
	p.dropped.Add(int64(items))
	p.lastErr.Store(err.Error())
	p.log.Error("server rejected batch; dropping", "signal", sig, "items", items, "err", err)
}

// drainOnShutdown persists every batch still in memory. The batcher closes the
// queue after its final flush, so ranging over it terminates.
func (p *Pipeline) drainOnShutdown() {
	for b := range p.queue {
		p.toSpool(b)
	}
}

func isPermanent(err error) bool {
	var pe PermanentError
	return errors.As(err, &pe)
}

// Stats is a snapshot of pipeline counters.
type Stats struct {
	Received      map[string]int64 `json:"received"`
	Sent          map[string]int64 `json:"sent"`
	BatchesSent   int64            `json:"batches_sent"`
	ExportErrors  int64            `json:"export_errors"`
	DroppedItems  int64            `json:"dropped_items"` // permanent rejections + spool evictions
	LastSuccess   *time.Time       `json:"last_success,omitempty"`
	LastError     string           `json:"last_error,omitempty"`
	QueuedBatches int              `json:"queued_batches"`
	Spool         spool.Stats      `json:"spool"`
}

// Stats returns current counters.
func (p *Pipeline) Stats() Stats {
	st := Stats{
		Received:      map[string]int64{},
		Sent:          map[string]int64{},
		BatchesSent:   p.batches.Load(),
		ExportErrors:  p.failures.Load(),
		LastError:     p.lastErr.Load().(string),
		QueuedBatches: len(p.queue),
		Spool:         p.spool.Stats(),
	}
	for _, s := range []Signal{Logs, Metrics, Traces} {
		st.Received[s.String()] = p.received[s].Load()
		st.Sent[s.String()] = p.sent[s].Load()
	}
	st.DroppedItems = p.dropped.Load() + st.Spool.DroppedItems
	if ns := p.lastOK.Load(); ns > 0 {
		t := time.Unix(0, ns)
		st.LastSuccess = &t
	}
	return st
}
