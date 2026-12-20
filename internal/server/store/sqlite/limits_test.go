package sqlite

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// oldHashAttrs is the original implementation; stored hashes must not change.
func oldHashAttrs(name string, attrs map[string]string) int64 {
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	for _, k := range keys {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{1})
		_, _ = h.Write([]byte(attrs[k]))
	}
	return int64(h.Sum64() >> 1)
}

func TestHashUnchanged(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	for i := range 500 {
		attrs := map[string]string{}
		for j := range r.IntN(40) { // past the 24-key stack buffer too
			attrs[fmt.Sprintf("k%d_%d", j, r.IntN(1000))] = strconv.Itoa(r.IntN(1e6))
		}
		if i%7 == 0 {
			attrs[""] = "empty key sorts first"
		}
		name := fmt.Sprintf("metric.%d", i)
		if got, want := HashAttrs(name, attrs), oldHashAttrs(name, attrs); got != want {
			t.Fatalf("HashAttrs changed for %v", attrs)
		}
		// store.Series identity: name + labels + resource id, as SeriesID always hashed it.
		rid := int64(r.IntN(1e6))
		key := map[string]string{"\x00resource": strconv.FormatInt(rid, 10)}
		for k, v := range attrs {
			key[k] = v
		}
		var nb [20]byte
		if got, want := hashWith(name, attrs, "\x00resource", strconv.AppendInt(nb[:0], rid, 10)), oldHashAttrs(name, key); got != want {
			t.Fatalf("series hash changed for %v", attrs)
		}
	}
}

func TestSeriesCaps(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	s.SetLimits(store.Limits{MaxSeries: 5, MaxSeriesPerMetric: 3, MaxResources: 2, ActiveWindow: time.Hour})
	ser := func(name string, i int) store.Series {
		return store.Series{Name: name, Type: store.MetricGauge, ResourceID: 1, Labels: map[string]string{"i": strconv.Itoa(i)}}
	}
	for i := range 3 {
		if _, err := s.SeriesID(ctx, ser("a", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SeriesID(ctx, ser("a", 3)); !errors.Is(err, store.ErrCardinality) {
		t.Fatalf("per-metric cap: %v", err)
	}
	// Known series still resolve.
	if _, err := s.SeriesID(ctx, ser("a", 0)); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if _, err := s.SeriesID(ctx, ser("b", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SeriesID(ctx, ser("c", 0)); !errors.Is(err, store.ErrCardinality) {
		t.Fatalf("global cap: %v", err)
	}
	// Overflow series: one per metric and resource, separate budget.
	o1, err := s.OverflowSeriesID(ctx, ser("a", 9))
	if err != nil {
		t.Fatal(err)
	}
	o2, _ := s.OverflowSeriesID(ctx, ser("a", 10))
	if o1 != o2 {
		t.Error("overflow series should be shared by the metric's new series")
	}
	var labels string
	_ = s.Meta.QueryRow("SELECT labels FROM metric_series WHERE id = ?", o1).Scan(&labels)
	if labels != `{"otel_metric_overflow":"true"}` {
		t.Errorf("overflow labels = %s", labels)
	}

	c := s.Cardinality(10)
	if c.Series.Active != 5 || c.Series.Limit != 5 || c.Series.Overflow != 1 || c.Series.OverflowLimit != 100 || c.Series.Rejected != 2 {
		t.Errorf("series stats = %+v", c.Series)
	}
	if len(c.Top) != 3 || c.Top[0].Name != "a" || c.Top[0].Series != 3 || c.Top[0].Rejected != 1 || c.Top[2].Name != "c" || c.Top[2].Rejected != 1 {
		t.Errorf("top = %+v", c.Top)
	}
	if got := s.Cardinality(1).Top; len(got) != 1 {
		t.Errorf("limit: %v", got)
	}

	// Resources.
	for i := range 2 {
		if _, err := s.ResourceID(ctx, store.Resource{Service: "svc", Attrs: map[string]string{"service.name": "svc", "i": strconv.Itoa(i)}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ResourceID(ctx, store.Resource{Service: "svc", Attrs: map[string]string{"service.name": "svc", "i": "x"}}); !errors.Is(err, store.ErrCardinality) {
		t.Fatalf("resource cap: %v", err)
	}
	ov, err := s.OverflowResourceID(ctx, "svc")
	if err != nil || ov == 0 {
		t.Fatal(err)
	}
	var svc string
	_ = s.Meta.QueryRow("SELECT service FROM resources WHERE id = ?", ov).Scan(&svc)
	if svc != "svc" {
		t.Errorf("overflow resource service = %q", svc)
	}
}

func TestOverflowBudgetAndGlobalResource(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	s.SetLimits(store.Limits{MaxSeries: 1, MaxResources: 1, ActiveWindow: time.Hour})
	// Overflow budget is max(100, limit/10) = 100 entries.
	for i := range 100 {
		if _, err := s.OverflowSeriesID(ctx, store.Series{Name: fmt.Sprint("m", i), ResourceID: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.OverflowSeriesID(ctx, store.Series{Name: "m-extra", ResourceID: 1}); !errors.Is(err, store.ErrCardinality) {
		t.Fatalf("overflow budget: %v", err)
	}
	// Per-service overflow resources share the budget; past it, one global
	// overflow resource takes everything.
	var last int64
	for i := range 102 {
		id, err := s.OverflowResourceID(ctx, fmt.Sprint("svc", i))
		if err != nil {
			t.Fatal(err)
		}
		last = id
	}
	again, _ := s.OverflowResourceID(ctx, "svc-new")
	if again != last {
		t.Error("past the budget every service should share the global overflow resource")
	}
}

func TestCacheSweep(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	s.SetLimits(store.Limits{MaxSeries: 2, ActiveWindow: time.Minute})
	a, _ := s.SeriesID(ctx, store.Series{Name: "a", ResourceID: 1})
	if _, err := s.SeriesID(ctx, store.Series{Name: "b", ResourceID: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SeriesID(ctx, store.Series{Name: "c", ResourceID: 1}); !errors.Is(err, store.ErrCardinality) {
		t.Fatal("cap")
	}
	// Age every entry past the active window, then sweep via FlushMeta.
	s.series.mu.Lock()
	for _, e := range s.series.ids {
		e.last -= 2 * time.Minute.Nanoseconds()
	}
	s.series.mu.Unlock()
	if err := s.FlushMeta(ctx); err != nil {
		t.Fatal(err)
	}
	if n := s.Cardinality(10).Series.Active; n != 0 {
		t.Fatalf("active after sweep = %d", n)
	}
	if _, err := s.SeriesID(ctx, store.Series{Name: "c", ResourceID: 1}); err != nil {
		t.Fatalf("after sweep: %v", err)
	}
	// A swept series that comes back keeps its id (looked up in meta.db).
	if a2, err := s.SeriesID(ctx, store.Series{Name: "a", ResourceID: 1}); err != nil || a2 != a {
		t.Fatalf("re-resolved id %d, want %d (%v)", a2, a, err)
	}
	if len(s.series.ids) > 2 {
		t.Errorf("cache holds %d entries over a cap of 2", len(s.series.ids))
	}
}

func BenchmarkSeriesIDHit(b *testing.B) {
	s, err := Open(context.Background(), b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	s.SetLimits(store.Limits{MaxSeries: 100_000, MaxSeriesPerMetric: 20_000, ActiveWindow: time.Hour})
	ctx := context.Background()
	sr := store.Series{Name: "system.cpu.time", ResourceID: 12345, Labels: map[string]string{"cpu": "3", "state": "user"}}
	if _, err := s.SeriesID(ctx, sr); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := s.SeriesID(ctx, sr); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSeriesIDRejected(b *testing.B) {
	s, err := Open(context.Background(), b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	s.SetLimits(store.Limits{MaxSeries: 1, ActiveWindow: time.Hour})
	ctx := context.Background()
	_, _ = s.SeriesID(ctx, store.Series{Name: "x", ResourceID: 1})
	sr := store.Series{Name: "attack", ResourceID: 1, Labels: map[string]string{"id": "0"}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		sr.Labels["id"] = strconv.Itoa(i)
		if _, err := s.SeriesID(ctx, sr); !errors.Is(err, store.ErrCardinality) {
			b.Fatal(err)
		}
	}
}
