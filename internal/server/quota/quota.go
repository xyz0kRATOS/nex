// Package quota rate-limits OTLP ingestion per ingest token with token
// buckets: records per second for each signal (logs, spans, metric points)
// and uncompressed bytes per second. A request over quota is rejected whole
// with otlprecv.ErrBusy semantics (gRPC RESOURCE_EXHAUSTED, HTTP 429 with
// Retry-After), so agents back off and keep the data in their spool.
//
// Allow is on the ingest hot path: a read-locked map lookup, one mutex and
// a few float operations; it does not allocate unless it rejects.
package quota

import (
	"context"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/xyz0kRATOS/nex/internal/otlprecv"
)

// Signal is what a request carries.
type Signal uint8

// Signals; Bytes is the extra per-request dimension.
const (
	Logs Signal = iota
	Spans
	Points
	Bytes
	nDims
)

var signalNames = [nDims]string{"logs", "spans", "points", "bytes"}

func (s Signal) String() string {
	if s < nDims {
		return signalNames[s]
	}
	return "unknown"
}

// Rates are per-second limits indexed by Signal. 0 means unlimited.
type Rates [nDims]float64

// Token identifies the caller of an ingest request. Overrides come from the
// token's row: 0 inherits the global rate, a negative value is unlimited.
type Token struct {
	ID        int64
	Name      string
	Overrides [nDims]int64
}

type ctxKey struct{}

// WithToken attaches the verified ingest token to ctx.
func WithToken(ctx context.Context, t Token) context.Context {
	return context.WithValue(ctx, ctxKey{}, t)
}

// FromContext returns the token attached by WithToken.
func FromContext(ctx context.Context) (Token, bool) {
	t, ok := ctx.Value(ctxKey{}).(Token)
	return t, ok
}

// ThrottledError is returned when a token is over quota. It matches
// otlprecv.ErrBusy, and RetryAfter tells the client when to retry.
type ThrottledError struct {
	Signal Signal
	Wait   time.Duration
}

func (e *ThrottledError) Error() string {
	return fmt.Sprintf("ingest token over its %s quota; retry in %s", e.Signal, e.Wait)
}

// Is makes errors.Is(err, otlprecv.ErrBusy) true.
func (e *ThrottledError) Is(target error) bool { return target == otlprecv.ErrBusy }

// RetryAfter is read by otlprecv for the Retry-After header / RetryInfo.
func (e *ThrottledError) RetryAfter() time.Duration { return e.Wait }

// Limiter holds one bucket set per token. It is safe for concurrent use; a
// nil *Limiter allows everything.
type Limiter struct {
	def   Rates
	burst float64 // seconds of rate a bucket holds
	now   func() time.Time

	mu     sync.RWMutex
	states map[int64]*state
}

type state struct {
	mu        sync.Mutex
	name      string
	overrides [nDims]int64
	rate      Rates
	tokens    [nDims]float64
	last      time.Time
	accepted  [nDims]int64
	throttled [nDims]int64 // rejected requests, by the dimension that was over
}

// New returns a limiter with global default rates; burst is how many
// seconds of its rate a token may send at once.
func New(def Rates, burst time.Duration) *Limiter {
	b := burst.Seconds()
	if b < 1 {
		b = 1
	}
	return &Limiter{def: def, burst: b, now: time.Now, states: map[int64]*state{}}
}

func (l *Limiter) get(t Token) *state {
	l.mu.RLock()
	st := l.states[t.ID]
	l.mu.RUnlock()
	if st != nil {
		return st
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if st = l.states[t.ID]; st == nil {
		st = &state{name: t.Name}
		st.setRates(t.Overrides, l.def)
		for i := range st.tokens {
			st.tokens[i] = st.rate[i] * l.burst // start full
		}
		st.last = l.now()
		l.states[t.ID] = st
	}
	return st
}

func (st *state) setRates(over [nDims]int64, def Rates) {
	st.overrides = over
	for i, o := range over {
		switch {
		case o < 0:
			st.rate[i] = 0
		case o > 0:
			st.rate[i] = float64(o)
		default:
			st.rate[i] = def[i]
		}
	}
}

// Allow admits a request of n records of sig from the token in ctx, or
// returns a *ThrottledError. Requests without a token (internal callers,
// tests) are always allowed. msg is measured (proto.Size) only when a bytes
// rate applies.
func (l *Limiter) Allow(ctx context.Context, sig Signal, n int, msg proto.Message) error {
	if l == nil {
		return nil
	}
	t, ok := FromContext(ctx)
	if !ok {
		return nil
	}
	st := l.get(t)
	now := l.now()

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.overrides != t.Overrides {
		st.setRates(t.Overrides, l.def) // token edited; buckets keep their level
	}
	st.name = t.Name
	elapsed := now.Sub(st.last).Seconds()
	if elapsed < 0 {
		elapsed = 0
	}
	st.last = now
	var size int
	if st.rate[Bytes] > 0 && msg != nil {
		size = proto.Size(msg)
	}

	// Refill both dimensions and admit only if both have tokens left. A
	// bucket may go negative (a request larger than the burst is admitted
	// when the bucket is full); the debt delays the next request.
	dims := [2]Signal{sig, Bytes}
	for _, d := range dims {
		if r := st.rate[d]; r > 0 {
			st.tokens[d] = math.Min(r*l.burst, st.tokens[d]+r*elapsed)
		}
	}
	for _, d := range dims {
		if r := st.rate[d]; r > 0 && st.tokens[d] <= 0 {
			st.throttled[d]++
			wait := time.Duration((-st.tokens[d]/r + 0.001) * float64(time.Second))
			return &ThrottledError{Signal: d, Wait: max(time.Second, wait.Round(time.Second))}
		}
	}
	if st.rate[sig] > 0 {
		st.tokens[sig] -= float64(n)
	}
	if st.rate[Bytes] > 0 {
		st.tokens[Bytes] -= float64(size)
	}
	st.accepted[sig] += int64(n)
	st.accepted[Bytes] += int64(size)
	return nil
}

// Usage is one token's counters since start, for /api/v1/status.
type Usage struct {
	TokenID   int64            `json:"token_id"`
	Name      string           `json:"name"`
	Accepted  map[string]int64 `json:"accepted"`  // records (and bytes, when a bytes rate applies)
	Throttled map[string]int64 `json:"throttled"` // rejected requests, by the exhausted limit
	Limits    map[string]int64 `json:"limits"`    // effective per-second rates; 0 = unlimited
}

// Stats returns usage per token that has sent data since start.
func (l *Limiter) Stats() []Usage {
	if l == nil {
		return nil
	}
	l.mu.RLock()
	out := make([]Usage, 0, len(l.states))
	for id, st := range l.states {
		st.mu.Lock()
		u := Usage{TokenID: id, Name: st.name, Accepted: map[string]int64{}, Throttled: map[string]int64{}, Limits: map[string]int64{}}
		for i := range nDims {
			u.Accepted[i.String()] = st.accepted[i]
			u.Throttled[i.String()] = st.throttled[i]
			u.Limits[i.String()] = int64(st.rate[i])
		}
		st.mu.Unlock()
		out = append(out, u)
	}
	l.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].TokenID < out[j].TokenID })
	return out
}
