package ingest

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

// Aggregator keeps per-minute totals in memory and flushes them to the
// 1-minute rollup partitions:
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
	s *store.Store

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
func NewAggregator(s *store.Store) *Aggregator {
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

	type work struct {
		red     map[redKey]*cell
		edges   map[edgeKey]*cell
		metrics map[metricKey]*mcell
		errs    map[errKey]*ecell
	}
	byPart := map[store.Key]*work{}
	get := func(minute int64) *work {
		k := a.s.Roll1m.KeyFor(time.Unix(minute, 0))
		w := byPart[k]
		if w == nil {
			w = &work{red: map[redKey]*cell{}, edges: map[edgeKey]*cell{}, metrics: map[metricKey]*mcell{}, errs: map[errKey]*ecell{}}
			byPart[k] = w
		}
		return w
	}
	for k, c := range red {
		get(k.minute).red[k] = c
	}
	for k, c := range edges {
		get(k.minute).edges[k] = c
	}
	for k, c := range metrics {
		get(k.minute).metrics[k] = c
	}
	for k, c := range errCounts {
		get(k.minute).errs[k] = c
	}

	var errs []error
	for k, w := range byPart {
		h, err := a.s.Roll1m.Acquire(ctx, k, true)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		err = withTx(ctx, h.DB, func(tx *sql.Tx) error {
			for rk, c := range w.red {
				if err := mergeRED(ctx, tx, "service_red", rk.minute, rk.service, rk.operation, c); err != nil {
					return err
				}
			}
			for ek, c := range w.edges {
				if err := mergeRED(ctx, tx, "service_edges", ek.minute, ek.parent, ek.child, c); err != nil {
					return err
				}
			}
			for mk, c := range w.metrics {
				if err := mergeMetric(ctx, tx, mk.minute, mk.series, c); err != nil {
					return err
				}
			}
			for ek, c := range w.errs {
				if _, err := tx.ExecContext(ctx, `INSERT INTO error_counts (ts, service, fp, sev, count) VALUES (?,?,?,?,?)
					ON CONFLICT(service, fp, ts) DO UPDATE SET count = count + excluded.count, sev = max(sev, excluded.sev)`,
					ek.minute, ek.service, ek.fp, c.sev, c.count); err != nil {
					return err
				}
			}
			return nil
		})
		h.Release()
		errs = append(errs, err)
	}
	return errors.Join(errs...)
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

func withTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// mergeRED adds c into the row for (a, b, minute) of service_red
// (service, operation) or service_edges (parent, child).
func mergeRED(ctx context.Context, tx *sql.Tx, table string, minute int64, a, b string, c *cell) error {
	colA, colB := "service", "operation"
	if table == "service_edges" {
		colA, colB = "parent", "child"
	}
	var calls, errs uint64
	var durSum float64
	var blob []byte
	err := tx.QueryRowContext(ctx, "SELECT calls, errors, dur_sum, sketch FROM "+table+" WHERE "+colA+" = ? AND "+colB+" = ? AND ts = ?", a, b, minute).
		Scan(&calls, &errs, &durSum, &blob)
	sk := c.sk
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	default:
		prev := sketch.Decode(blob)
		prev.Merge(sk)
		sk = prev
		c = &cell{calls: c.calls + calls, errors: c.errors + errs, durSum: c.durSum + durSum, sk: sk}
	}
	enc, _ := sk.MarshalBinary()
	_, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO "+table+" (ts, "+colA+", "+colB+", calls, errors, dur_sum, sketch) VALUES (?,?,?,?,?,?,?)",
		minute, a, b, c.calls, c.errors, c.durSum, enc)
	return err
}

func mergeMetric(ctx context.Context, tx *sql.Tx, minute, series int64, c *mcell) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO metric_rollup (series_id, ts, min, max, sum, count, last) VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(series_id, ts) DO UPDATE SET min = min(min, excluded.min), max = max(max, excluded.max),
		sum = sum + excluded.sum, count = count + excluded.count, last = excluded.last`,
		series, minute, c.min, c.max, c.sum, c.count, c.last)
	return err
}
