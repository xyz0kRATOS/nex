package slo

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/query"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestMath(t *testing.T) {
	if !near(Budget(0.999), 0.001) {
		t.Error("budget")
	}
	if !math.IsNaN(SLI(0, 0)) || !near(SLI(999, 1000), 0.999) {
		t.Error("sli")
	}
	// 0.2% bad against a 0.1% budget burns at 2x and leaves -100%.
	if br := BurnRate(998, 1000, 0.999); !near(br, 2) {
		t.Errorf("burn rate = %v", br)
	}
	if r := BudgetRemaining(998, 1000, 0.999); !near(r, -1) {
		t.Errorf("remaining = %v", r)
	}
	if r := BudgetRemaining(9995, 10000, 0.999); !near(r, 0.5) {
		t.Errorf("remaining = %v", r)
	}
	if BurnRate(0, 0, 0.99) != 0 || BudgetRemaining(0, 0, 0.99) != 1 {
		t.Error("no data")
	}
}

type fakeSource struct {
	bs   []query.SLOBucket
	from time.Time
	to   time.Time
}

func (f *fakeSource) SLOCounts(_ context.Context, _, _ string, _ float64, from, to time.Time) ([]query.SLOBucket, error) {
	f.from, f.to = from, to
	var out []query.SLOBucket
	for _, b := range f.bs {
		if !b.Start.Before(from) && b.Start.Before(to) {
			out = append(out, b)
		}
	}
	return out, nil
}

// minutes builds one bucket per minute ending at now, newest last.
func minutes(now time.Time, n int, good, total float64) []query.SLOBucket {
	out := make([]query.SLOBucket, n)
	for i := range n {
		out[i] = query.SLOBucket{Start: now.Add(-time.Duration(n-i) * time.Minute), Dur: time.Minute, Good: good, Total: total}
	}
	return out
}

func TestEvaluateBurnRates(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	// 7 days at 100/min with 0.05% bad, then a bad last hour (5% bad).
	bs := minutes(now.Add(-time.Hour), 7*24*60-60, 99.95, 100)
	bs = append(bs, minutes(now, 60, 95, 100)...)
	src := &fakeSource{bs: bs}
	s := SLO{Service: "checkout", Kind: KindAvailability, Target: 0.999, WindowDays: 7}
	st, bd, err := Evaluate(context.Background(), src, s, now, true)
	if err != nil {
		t.Fatal(err)
	}
	if !src.from.Equal(now.Add(-7*24*time.Hour)) || !src.to.Equal(now) {
		t.Errorf("queried %v-%v", src.from, src.to)
	}
	if !near(st.BurnRates.H1, 50) {
		t.Errorf("1h burn = %v", st.BurnRates.H1)
	}
	// 6h: 5h at 0.5x and 1h at 50x.
	if want := (5*0.5 + 50) / 6; math.Abs(st.BurnRates.H6-want) > 1e-6 {
		t.Errorf("6h burn = %v, want %v", st.BurnRates.H6, want)
	}
	if st.State != StateWarning && st.State != StateExhausted {
		t.Errorf("state = %s", st.State)
	}
	if st.SLI == nil || *st.SLI > 0.9995 || *st.SLI < 0.999 {
		t.Errorf("sli = %v", st.SLI)
	}
	if len(bd) == 0 || len(bd) > 400 {
		t.Fatalf("burndown has %d points", len(bd))
	}
	if last := bd[len(bd)-1][1]; math.Abs(last-st.BudgetRemaining) > 1e-9 {
		t.Errorf("burndown ends at %v, remaining %v", last, st.BudgetRemaining)
	}
	for i := 1; i < len(bd); i++ {
		if bd[i][1] > bd[i-1][1]+1e-12 || bd[i][0] <= bd[i-1][0] {
			t.Fatal("burndown must decrease over increasing time")
		}
	}
}

func TestEvaluateStates(t *testing.T) {
	now := time.Now()
	s := SLO{Service: "x", Kind: KindAvailability, Target: 0.99, WindowDays: 7}
	cases := []struct {
		good, total float64
		want        string
	}{
		{0, 0, StateNoData},
		{100, 100, StateOK},
		{99.5, 100, StateOK}, // 50% budget left, 0.5x burn
		{98, 100, StateExhausted},
		{99.2, 100, StateWarning}, // 20% left
	}
	for _, c := range cases {
		st := evaluate(minutes(now, 10, c.good, c.total), s, now.Add(-s.Window()), now)
		if st.State != c.want {
			t.Errorf("good %v/%v: state %s, want %s", c.good, c.total, st.State, c.want)
		}
	}
}

func TestValidate(t *testing.T) {
	good := SLO{Service: "api", Kind: KindLatency, Target: 0.95, ThresholdMs: 300, WindowDays: 28}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	if good.Name != "api: 95% of requests under 300ms" {
		t.Errorf("default name %q", good.Name)
	}
	for _, s := range []SLO{
		{Kind: KindAvailability, Target: 0.9, WindowDays: 7},
		{Service: "a", Kind: "speed", Target: 0.9, WindowDays: 7},
		{Service: "a", Kind: KindAvailability, Target: 1, WindowDays: 7},
		{Service: "a", Kind: KindLatency, Target: 0.9, WindowDays: 7},
		{Service: "a", Kind: KindAvailability, Target: 0.9, WindowDays: 14},
	} {
		if err := s.Validate(); err == nil {
			t.Errorf("accepted %+v", s)
		}
	}
}

func TestServiceCRUDAndBurnRates(t *testing.T) {
	st, err := sqlite.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Now()
	src := &fakeSource{bs: minutes(now, 120, 90, 100)}
	v := New(st.Meta, src)
	v.now = func() time.Time { return now }

	s, err := v.Create(ctx, SLO{Service: "checkout", Kind: KindAvailability, Target: 0.9, WindowDays: 30}, 1)
	if err != nil {
		t.Fatal(err)
	}
	br, err := v.BurnRates(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !near(br.H1, 1) || !near(br.H24, 1) {
		t.Errorf("burn rates %+v", br)
	}
	s.Target = 0.95
	if s, err = v.Update(ctx, s); err != nil || s.Target != 0.95 {
		t.Fatalf("update %+v %v", s, err)
	}
	list, _ := v.List(ctx, "checkout")
	if len(list) != 1 {
		t.Fatalf("list %v", list)
	}
	if other, _ := v.List(ctx, "other"); len(other) != 0 {
		t.Error("service filter")
	}
	stat, _, err := v.Evaluate(ctx, s, false)
	if err != nil || stat.State != StateExhausted {
		t.Errorf("evaluate %+v %v", stat, err)
	}
	if err := v.Delete(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Get(ctx, s.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("get deleted: %v", err)
	}
	if _, err := v.BurnRates(ctx, s.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("burn rates deleted: %v", err)
	}
	if err := v.Delete(ctx, s.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("double delete: %v", err)
	}
}
