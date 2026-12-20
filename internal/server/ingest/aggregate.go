package ingest

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

// Aggregator keeps per-minute totals in memory and flushes them to the
// 1-minute rollups (store.TelemetryWriter.MergeRollups):
//
//   - service_red: requests, errors and a latency sketch per service and
//     operation, from SERVER/CONSUMER (and root) spans.
//   - service_edges: calls between services, from CLIENT/PRODUCER spans
//     matched with the SERVER span they caused (or the peer name when the
//     callee isn't instrumented, e.g. a database).
//   - metric_rollup: min/max/sum/count/last per series.
//   - error_counts: occurrences per error signature (log fingerprint).
//
// Rollup timestamps are unix seconds at the start of the minute (raw metric
// points use unix milliseconds).
//
// Memory holds only deltas since the last flush; a flush merges them into
// any existing row, so late data (e.g. an agent replaying its spool) is
// added rather than overwriting.
type Aggregator struct {
	s store.TelemetryWriter

	mu      sync.Mutex
	red     map[redKey]*cell
	edges   map[edgeKey]*cell
	metrics map[metricKey]*mcell
	errs    map[errKey]*ecell

	clients map[string]clientSpan // client span id -> info, waiting for its server span
	servers map[string]serverSpan // parent (client) span id -> server span, waiting for its client

	// PendingTTL is how long a client span waits for its server span before
	// falling back to the peer attribute.
	PendingTTL time.Duration
	MaxPending int

	droppedPending atomic.Int64
}

type redKey struct {
	minute    int64 // unix seconds, minute-aligned
	service   string
	operation string
}

type edgeKey struct {
	minute        int64
	parent, child string
}

type metricKey struct {
	minute int64
	series int64
}

type errKey struct {
	minute  int64
	service string
	fp      int64
}

type ecell struct {
	count int64
	sev   int32
}

type cell struct {
	calls, errors uint64
	durSum        float64
	sk            *sketch.Sketch
}

func (c *cell) add(durMs float64, isErr bool) {
	c.calls++
	if isErr {
		c.errors++
	}
	c.durSum += durMs
	c.sk.Add(durMs)
}

type mcell struct {
	min, max, sum float64
	count         int64
	last          float64
	lastTS        int64
}

type clientSpan struct {
	service string
	start   int64
	durMs   float64
	isErr   bool
	peer    string
	seen    time.Time
}

type serverSpan struct {
	service string
	seen    time.Time
}

// NewAggregator returns an empty aggregator.
func NewAggregator(s store.TelemetryWriter) *Aggregator {
	return &Aggregator{
		s: s, red: map[redKey]*cell{}, edges: map[edgeKey]*cell{}, metrics: map[metricKey]*mcell{}, errs: map[errKey]*ecell{},
		clients: map[string]clientSpan{}, servers: map[string]serverSpan{},
		PendingTTL: 30 * time.Second, MaxPending: 200_000,
	}
}

func minuteOf(nanos int64) int64 { return nanos / 1e9 / 60 * 60 }

// span kinds (OTLP)
const (
	kindServer   = 2
	kindClient   = 3
	kindProducer = 4
	kindConsumer = 5
)

// Span feeds one span.
func (a *Aggregator) Span(r *store.SpanRow, isErr bool) {
	durMs := float64(r.Dur) / 1e6
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()

	entry := r.Kind == kindServer || r.Kind == kindConsumer || len(r.ParentSpanID) == 0
	if entry {
		k := redKey{minuteOf(r.Start), r.Service, r.Name}
		c := a.red[k]
		if c == nil {
			c = &cell{sk: sketch.New()}
			a.red[k] = c
		}
		c.add(durMs, isErr)
	}

	switch r.Kind {
	case kindClient, kindProducer:
		id := string(r.SpanID)
		if srv, ok := a.servers[id]; ok {
			delete(a.servers, id)
			a.edgeLocked(r.Start, r.Service, srv.service, durMs, isErr)
			return
		}
		if len(a.clients) >= a.MaxPending {
			a.droppedPending.Add(1)
			return
		}
		a.clients[id] = clientSpan{service: r.Service, start: r.Start, durMs: durMs, isErr: isErr, peer: r.Peer, seen: now}
	case kindServer, kindConsumer:
		if len(r.ParentSpanID) == 0 {
			return
		}
		pid := string(r.ParentSpanID)
		if cl, ok := a.clients[pid]; ok {
			delete(a.clients, pid)
			a.edgeLocked(cl.start, cl.service, r.Service, cl.durMs, cl.isErr)
			return
		}
		if len(a.servers) >= a.MaxPending {
			a.droppedPending.Add(1)
			return
		}
		a.servers[pid] = serverSpan{service: r.Service, seen: now}
	}
}

func (a *Aggregator) edgeLocked(start int64, parent, child string, durMs float64, isErr bool) {
	if parent == child || parent == "" || child == "" {
		return
	}
	k := edgeKey{minuteOf(start), parent, child}
	c := a.edges[k]
	if c == nil {
		c = &cell{sk: sketch.New()}
		a.edges[k] = c
	}
	c.add(durMs, isErr)
}

// Point feeds one numeric sample (ts in unix ms).
func (a *Aggregator) Point(series, tsMs int64, v float64) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	k := metricKey{tsMs / 1000 / 60 * 60, series}
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.metrics[k]
	if c == nil {
		a.metrics[k] = &mcell{min: v, max: v, sum: v, count: 1, last: v, lastTS: tsMs}
		return
	}
	c.min, c.max = math.Min(c.min, v), math.Max(c.max, v)
	c.sum += v
	c.count++
	if tsMs >= c.lastTS {
		c.last, c.lastTS = v, tsMs
	}
}

// Error counts one fingerprinted (warning+) log record.
func (a *Aggregator) Error(service string, fp int64, sev int32, tsNanos int64) {
	k := errKey{minuteOf(tsNanos), service, fp}
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.errs[k]
	if c == nil {
		c = &ecell{}
		a.errs[k] = c
	}
	c.count++
	c.sev = max(c.sev, sev)
}

// sweepLocked resolves client spans whose server span never arrived, using
// the peer name (database, external API), and forgets stale server spans.
func (a *Aggregator) sweepLocked(now time.Time) {
	for id, cl := range a.clients {
		if now.Sub(cl.seen) < a.PendingTTL {
			continue
		}
		if cl.peer != "" {
			a.edgeLocked(cl.start, cl.service, cl.peer, cl.durMs, cl.isErr)
		}
		delete(a.clients, id)
	}
	for id, sv := range a.servers {
		if now.Sub(sv.seen) >= a.PendingTTL {
			delete(a.servers, id)
		}
	}
}

// Flush writes accumulated deltas. Call periodically and on shutdown.
func (a *Aggregator) Flush(ctx context.Context, final bool) error {
	a.mu.Lock()
	now := time.Now()
	if final {
		now = now.Add(a.PendingTTL) // resolve everything pending
	}
	a.sweepLocked(now)
	red, edges, metrics, errCounts := a.red, a.edges, a.metrics, a.errs
	a.red, a.edges, a.metrics, a.errs = map[redKey]*cell{}, map[edgeKey]*cell{}, map[metricKey]*mcell{}, map[errKey]*ecell{}
	a.mu.Unlock()

	r := &store.Rollups{
		RED:     make([]store.REDCell, 0, len(red)),
		Edges:   make([]store.REDCell, 0, len(edges)),
		Metrics: make([]store.MetricCell, 0, len(metrics)),
		Errors:  make([]store.ErrorCell, 0, len(errCounts)),
	}
	for k, c := range red {
		r.RED = append(r.RED, store.REDCell{TS: k.minute, A: k.service, B: k.operation, Calls: c.calls, Errors: c.errors, DurSum: c.durSum, Sketch: c.sk})
	}
	for k, c := range edges {
		r.Edges = append(r.Edges, store.REDCell{TS: k.minute, A: k.parent, B: k.child, Calls: c.calls, Errors: c.errors, DurSum: c.durSum, Sketch: c.sk})
	}
	for k, c := range metrics {
		r.Metrics = append(r.Metrics, store.MetricCell{TS: k.minute, SeriesID: k.series, Min: c.min, Max: c.max, Sum: c.sum, Count: c.count, Last: c.last})
	}
	for k, c := range errCounts {
		r.Errors = append(r.Errors, store.ErrorCell{TS: k.minute, Service: k.service, FP: k.fp, Sev: c.sev, Count: c.count})
	}
	if r.Len() == 0 {
		return nil
	}
	return a.s.MergeRollups(ctx, r)
}

// AggregatorStats reports in-memory state sizes.
type AggregatorStats struct {
	PendingClientSpans int   `json:"pending_client_spans"`
	PendingServerSpans int   `json:"pending_server_spans"`
	DroppedPending     int64 `json:"dropped_pending"`
}

// Stats returns sizes of pending maps.
func (a *Aggregator) Stats() AggregatorStats {
	a.mu.Lock()
	defer a.mu.Unlock()
	return AggregatorStats{len(a.clients), len(a.servers), a.droppedPending.Load()}
}
