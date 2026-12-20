package rum

import (
	"sync"
	"time"
)

// buckets is a token-bucket rate limiter per key. Memory is bounded: idle
// (full) buckets are pruned, and when the table is still full a new key is
// refused, so a spray of addresses can't grow it without limit.
type buckets struct {
	mu      sync.Mutex
	rate    float64 // tokens per second
	burst   float64
	maxKeys int
	m       map[string]*bucket
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newBuckets(perMinute int, maxKeys int) *buckets {
	rate := float64(perMinute) / 60
	return &buckets{rate: rate, burst: max(10, float64(perMinute)/4), maxKeys: maxKeys, m: map[string]*bucket{}}
}

func (b *buckets) allow(key string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	bk := b.m[key]
	if bk == nil {
		if len(b.m) >= b.maxKeys {
			b.pruneLocked(now)
			if len(b.m) >= b.maxKeys {
				return false
			}
		}
		bk = &bucket{tokens: b.burst, last: now}
		b.m[key] = bk
	}
	bk.tokens = min(b.burst, bk.tokens+now.Sub(bk.last).Seconds()*b.rate)
	bk.last = now
	if bk.tokens < 1 {
		return false
	}
	bk.tokens--
	return true
}

// pruneLocked drops buckets that have refilled completely.
func (b *buckets) pruneLocked(now time.Time) {
	for k, bk := range b.m {
		if bk.tokens+now.Sub(bk.last).Seconds()*b.rate >= b.burst {
			delete(b.m, k)
		}
	}
}

// otherRoute replaces routes beyond a token's route cap.
const otherRoute = "/(other)"

// routeCap remembers the distinct routes seen per token and maps new ones
// past the cap to otherRoute, bounding RED operations and metric series a
// public token can create. It is in memory: after a restart the first
// routes seen fill the cap again.
type routeCap struct {
	mu   sync.Mutex
	max  int
	seen map[int64]map[string]struct{}
}

func newRouteCap(maxRoutes int) *routeCap {
	return &routeCap{max: maxRoutes, seen: map[int64]map[string]struct{}{}}
}

func (r *routeCap) route(token int64, route string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.seen[token]
	if s == nil {
		s = map[string]struct{}{}
		r.seen[token] = s
	}
	if _, ok := s[route]; ok {
		return route
	}
	if len(s) >= r.max {
		return otherRoute
	}
	s[route] = struct{}{}
	return route
}
