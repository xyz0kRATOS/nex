package alerts

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/query"
)

// fakeQuerier returns canned query results. The service's Run loop may query
// it concurrently with a test changing the canned results, so fields are
// guarded by mu: tests change them through set.
type fakeQuerier struct {
	mu      sync.Mutex
	red     map[string]query.REDPoint
	metric  query.MetricResult
	logs    int64
	err     error
	lastRED [2]string
	lastMQ  query.MetricQuery
	lastLog query.Filter
	from    time.Time
	to      time.Time
}

// set changes canned results or inspects recorded calls under the lock.
func (f *fakeQuerier) set(fn func(*fakeQuerier)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeQuerier) REDTotals(_ context.Context, service, operation string, from, to time.Time) (map[string]query.REDPoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastRED, f.from, f.to = [2]string{service, operation}, from, to
	return f.red, f.err
}

func (f *fakeQuerier) Metric(_ context.Context, q query.MetricQuery, _ query.Retention) (query.MetricResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastMQ = q
	return f.metric, f.err
}

func (f *fakeQuerier) CountLogs(_ context.Context, fl query.Filter, from, to time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastLog, f.from, f.to = fl, from, to
	return f.logs, f.err
}

func dur(d time.Duration) config.Duration { return config.Duration(d) }

var t0 = time.Date(2026, 3, 2, 10, 0, 30, 0, time.UTC)

func TestNormalize(t *testing.T) {
	r := RuleSpec{Name: "x", Kind: KindRED, Signal: "p95", Op: ">", Threshold: 500, Metric: "leftover"}
	if err := r.normalize(); err != nil {
		t.Fatal(err)
	}
	if r.Window.Std() != 5*time.Minute || r.Severity != "warning" || r.Metric != "" || r.Channels == nil {
		t.Errorf("defaults not applied: %+v", r)
	}
	bad := []RuleSpec{
		{Name: "", Kind: KindRED, Signal: "p95", Op: ">"},
		{Name: "x", Kind: "sql", Op: ">"},
		{Name: "x", Kind: KindRED, Signal: "p42", Op: ">"},
		{Name: "x", Kind: KindRED, Signal: "p95", Op: "=="},
		{Name: "x", Kind: KindRED, Signal: "p95", Op: ">", Operation: "GET /"},
		{Name: "x", Kind: KindMetric, Op: ">"},
		{Name: "x", Kind: KindMetric, Metric: "m", Agg: "median", Op: ">"},
		{Name: "x", Kind: KindLog, Query: `"unterminated`, Op: ">"},
		{Name: "x", Kind: KindLog, Op: ">", Window: dur(30 * time.Second)},
		{Name: "x", Kind: KindLog, Op: ">", For: dur(48 * time.Hour)},
		{Name: "x", Kind: KindLog, Op: ">", Severity: "page"},
	}
	for i, b := range bad {
		var ve *ValidationError
		if err := b.normalize(); !errors.As(err, &ve) {
			t.Errorf("%d: expected a validation error, got %v", i, err)
		}
	}
}

func TestEvaluateRED(t *testing.T) {
	q := &fakeQuerier{red: map[string]query.REDPoint{
		"checkout": {Calls: 100, Errors: 7, ErrorRate: 0.07, P95: 800, Rate: 1.5},
		"search":   {Calls: 3, Errors: 3, ErrorRate: 1, P95: 20},
		"idle":     {},
	}}
	r := RuleSpec{Name: "errors", Kind: KindRED, Signal: "error_rate", Op: ">", Threshold: 0.05, MinCalls: 10}
	if err := r.normalize(); err != nil {
		t.Fatal(err)
	}
	got, err := evaluate(context.Background(), q, query.Retention{}, &r, t0)
	if err != nil {
		t.Fatal(err)
	}
	// search has too few calls; idle has none.
	if len(got) != 1 || got[0].Key != "checkout" || !got[0].Match || got[0].Labels["service"] != "checkout" {
		t.Fatalf("samples = %+v", got)
	}
	// The window ends at the last complete minute (lag) and spans 5m.
	if want := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC); !q.to.Equal(want) || q.to.Sub(q.from) != 5*time.Minute {
		t.Errorf("window = %v .. %v", q.from, q.to)
	}

	r.Signal, r.Op, r.Threshold, r.MinCalls = "rate", "<", 1, 0
	got, _ = evaluate(context.Background(), q, query.Retention{}, &r, t0)
	if len(got) != 3 || got[1].Key != "idle" || !got[1].Match || got[0].Match {
		t.Fatalf("rate samples = %+v", got)
	}
}

func TestEvaluateMetricAndLog(t *testing.T) {
	q := &fakeQuerier{metric: query.MetricResult{Series: []query.SeriesResult{
		{Labels: map[string]string{groupAll: ""}, Points: [][2]float64{{60, 0.5}, {120, 0.9}, {180, 0.7}}},
	}}}
	r := RuleSpec{Name: "cpu", Kind: KindMetric, Metric: "container.cpu.utilization", Agg: "max", Op: ">=", Threshold: 0.9}
	if err := r.normalize(); err != nil {
		t.Fatal(err)
	}
	got, err := evaluate(context.Background(), q, query.Retention{}, &r, t0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Key != "" || got[0].Value != 0.9 || !got[0].Match || len(got[0].Labels) != 0 {
		t.Fatalf("samples = %+v", got)
	}
	if len(q.lastMQ.GroupBy) != 1 || q.lastMQ.GroupBy[0] != groupAll || q.lastMQ.Step != time.Minute {
		t.Errorf("query = %+v", q.lastMQ)
	}
	for agg, want := range map[string]float64{"avg": 0.7, "min": 0.5, "sum": 2.1, "last": 0.7, "rate": 0.7} {
		if v := reduce(agg, q.metric.Series[0].Points); v < want-1e-9 || v > want+1e-9 {
			t.Errorf("reduce(%s) = %v, want %v", agg, v, want)
		}
	}

	q.metric.Series = []query.SeriesResult{
		{Labels: map[string]string{"host": "a", "service": "x"}, Points: [][2]float64{{60, 1}}},
		{Labels: map[string]string{"host": "b", "service": "x"}, Points: nil},
	}
	r.GroupBy = []string{"host", "service"}
	got, _ = evaluate(context.Background(), q, query.Retention{}, &r, t0)
	if len(got) != 1 || got[0].Key != "host=a,service=x" {
		t.Fatalf("grouped samples = %+v", got)
	}

	q.logs = 12
	lr := RuleSpec{Name: "timeouts", Kind: KindLog, Query: "service:checkout level:error timeout", Op: ">", Threshold: 10, Window: dur(10 * time.Minute)}
	if err := lr.normalize(); err != nil {
		t.Fatal(err)
	}
	got, _ = evaluate(context.Background(), q, query.Retention{}, &lr, t0)
	if len(got) != 1 || got[0].Value != 12 || !got[0].Match {
		t.Fatalf("log samples = %+v", got)
	}
	if !q.to.Equal(t0) || len(q.lastLog.Services) != 1 || q.lastLog.MinSev != 17 {
		t.Errorf("log query = %+v to=%v", q.lastLog, q.to)
	}
}

func TestAdvanceStateMachine(t *testing.T) {
	rule := &Rule{ID: 7, RuleSpec: RuleSpec{For: dur(2 * time.Minute)}}
	match := func(keys ...string) []Sample {
		var out []Sample
		for _, k := range keys {
			out = append(out, Sample{Key: k, Value: 1, Match: true})
		}
		return out
	}
	// t0: a and b start matching -> pending.
	tr := advance(rule, nil, match("a", "b"), t0)
	if len(tr.next) != 2 || tr.next["a"].State != StatePending || len(tr.fired) != 0 || !tr.changed {
		t.Fatalf("t0: %+v", tr)
	}
	// +1m: still pending; b stops matching (dropped silently).
	tr = advance(rule, tr.next, append(match("a"), Sample{Key: "b", Match: false}), t0.Add(time.Minute))
	if len(tr.next) != 1 || tr.next["a"].State != StatePending || len(tr.resolved) != 0 {
		t.Fatalf("t1: %+v", tr)
	}
	// +2m: a has held for 2m -> firing.
	tr = advance(rule, tr.next, match("a"), t0.Add(2*time.Minute))
	if len(tr.fired) != 1 || tr.next["a"].State != StateFiring || !tr.next["a"].Since.Equal(t0) {
		t.Fatalf("t2: %+v", tr)
	}
	// +3m: still firing; no new notification, nothing changed.
	tr = advance(rule, tr.next, match("a"), t0.Add(3*time.Minute))
	if len(tr.fired) != 0 || tr.changed {
		t.Fatalf("t3: %+v", tr)
	}
	// +4m: a vanished -> resolved.
	tr = advance(rule, tr.next, nil, t0.Add(4*time.Minute))
	if len(tr.resolved) != 1 || tr.resolved[0].Key != "a" || len(tr.next) != 0 {
		t.Fatalf("t4: %+v", tr)
	}

	// For 0 fires on the first match; a non-match resolves.
	rule.For = 0
	tr = advance(rule, nil, match(""), t0)
	if len(tr.fired) != 1 {
		t.Fatalf("for=0: %+v", tr)
	}
	tr = advance(rule, tr.next, []Sample{{Key: "", Value: 0}}, t0.Add(time.Minute))
	if len(tr.resolved) != 1 || tr.resolved[0].Value != 0 {
		t.Fatalf("resolve: %+v", tr)
	}
}

func TestConditionText(t *testing.T) {
	r := RuleSpec{Kind: KindRED, Signal: "p95", Service: "checkout", Op: ">", Threshold: 500, Window: dur(5 * time.Minute)}
	if got := r.Condition(); got != "p95 of checkout > 500 ms over 5m" {
		t.Errorf("got %q", got)
	}
	r = RuleSpec{Kind: KindLog, Query: "level:error", Op: ">=", Threshold: 0.5, Window: dur(time.Hour)}
	if got := r.Condition(); got != `count of logs matching "level:error" >= 0.5 over 1h` {
		t.Errorf("got %q", got)
	}
}
