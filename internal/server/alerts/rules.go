package alerts

import (
	"context"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/query"
)

// Querier is the part of the query engine rules need.
type Querier interface {
	REDTotals(ctx context.Context, service, operation string, from, to time.Time) (map[string]query.REDPoint, error)
	Metric(ctx context.Context, q query.MetricQuery, ret query.Retention) (query.MetricResult, error)
	CountLogs(ctx context.Context, f query.Filter, from, to time.Time) (int64, error)
}

// Sample is one evaluated series of a rule.
type Sample struct {
	Key    string            `json:"key"`
	Labels map[string]string `json:"labels,omitempty"`
	Value  float64           `json:"value"`
	Match  bool              `json:"match"` // the condition holds
}

// rollupLag lets a minute's data reach the rollups (aggregates flush every
// 15s) before it is evaluated, like incident detection.
const rollupLag = 90 * time.Second

// groupAll is a label no series has: grouping by it merges every series.
const groupAll = "\x00all"

// window returns the range a rule evaluates at now. Rollup-based rules end
// at the last complete minute; log rules end now.
func (r *RuleSpec) window(now time.Time) (time.Time, time.Time) {
	end := now
	if r.Kind != KindLog {
		end = now.Add(-rollupLag).Truncate(time.Minute).Add(time.Minute)
	}
	return end.Add(-r.Window.Std()), end
}

// evaluate computes the rule's series values at now.
func evaluate(ctx context.Context, q Querier, ret query.Retention, r *RuleSpec, now time.Time) ([]Sample, error) {
	from, to := r.window(now)
	var out []Sample
	switch r.Kind {
	case KindRED:
		totals, err := q.REDTotals(ctx, r.Service, r.Operation, from, to)
		if err != nil {
			return nil, err
		}
		for svc, p := range totals {
			v, ok := redValue(r, p)
			if ok {
				out = append(out, Sample{Key: svc, Labels: map[string]string{"service": svc}, Value: v})
			}
		}
	case KindMetric:
		groupBy := r.GroupBy
		if len(groupBy) == 0 {
			groupBy = []string{groupAll}
		}
		res, err := q.Metric(ctx, query.MetricQuery{
			Name: r.Metric, Labels: r.Labels, From: from, To: to, Step: time.Minute, Agg: r.Agg, GroupBy: groupBy,
		}, ret)
		if err != nil {
			return nil, err
		}
		for _, s := range res.Series {
			if len(s.Points) == 0 {
				continue
			}
			labels := map[string]string{}
			for k, v := range s.Labels {
				if k != groupAll {
					labels[k] = v
				}
			}
			out = append(out, Sample{Key: labelKey(labels), Labels: labels, Value: reduce(r.Agg, s.Points)})
		}
	case KindLog:
		f, err := query.Parse(r.Query)
		if err != nil {
			return nil, err
		}
		n, err := q.CountLogs(ctx, f, from, to)
		if err != nil {
			return nil, err
		}
		out = append(out, Sample{Value: float64(n)})
	}
	for i := range out {
		out[i].Match = r.compare(out[i].Value)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// redValue picks the rule's signal. Latency and error rate have no value
// without calls (or with fewer than MinCalls).
func redValue(r *RuleSpec, p query.REDPoint) (float64, bool) {
	needsCalls := r.Signal == "error_rate" || strings.HasPrefix(r.Signal, "p")
	if needsCalls && (p.Calls == 0 || float64(p.Calls) < float64(r.MinCalls)) {
		return 0, false
	}
	switch r.Signal {
	case "p50":
		return p.P50, true
	case "p95":
		return p.P95, true
	case "p99":
		return p.P99, true
	case "error_rate":
		return p.ErrorRate, true
	case "rate":
		return p.Rate, true
	case "errors":
		return float64(p.Errors), true
	case "calls":
		return float64(p.Calls), true
	}
	return 0, false
}

// reduce combines a series' per-minute values over the window.
func reduce(agg string, pts [][2]float64) float64 {
	switch agg {
	case "min":
		m := math.Inf(1)
		for _, p := range pts {
			m = math.Min(m, p[1])
		}
		return m
	case "max":
		m := math.Inf(-1)
		for _, p := range pts {
			m = math.Max(m, p[1])
		}
		return m
	case "sum":
		s := 0.0
		for _, p := range pts {
			s += p[1]
		}
		return s
	case "last":
		last := pts[0]
		for _, p := range pts {
			if p[0] >= last[0] {
				last = p
			}
		}
		return last[1]
	default: // avg, rate (average per-second rate over the window)
		s := 0.0
		for _, p := range pts {
			s += p[1]
		}
		return s / float64(len(pts))
	}
}

// labelKey renders labels as "k=v,k=v", sorted.
func labelKey(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k + "=" + labels[k])
	}
	return b.String()
}

// transitions is the outcome of one evaluation of a rule.
type transitions struct {
	next     map[string]RuleState // pending and firing series after this evaluation
	fired    []RuleState          // series that started firing
	resolved []RuleState          // firing series that recovered (or vanished)
	changed  bool                 // next differs from prev beyond values
}

// advance runs the per-series state machine: a matching series becomes
// pending, then firing once it has matched for the rule's For duration; a
// series that stops matching (or no longer exists) returns to ok, which
// resolves it if it was firing.
func advance(rule *Rule, prev map[string]RuleState, samples []Sample, now time.Time) transitions {
	t := transitions{next: map[string]RuleState{}}
	seen := map[string]bool{}
	for _, s := range samples {
		seen[s.Key] = true
		st, had := prev[s.Key]
		if !s.Match {
			if had {
				t.changed = true
				if st.State == StateFiring {
					st.Value, st.UpdatedAt = s.Value, now
					t.resolved = append(t.resolved, st)
				}
			}
			continue
		}
		if !had {
			st = RuleState{RuleID: rule.ID, Key: s.Key, Labels: s.Labels, State: StatePending, Since: now}
			t.changed = true
		}
		st.Value, st.UpdatedAt = s.Value, now
		if st.State == StatePending && now.Sub(st.Since) >= rule.For.Std() {
			st.State, st.FiredAt = StateFiring, now
			t.fired = append(t.fired, st)
			t.changed = true
		}
		t.next[s.Key] = st
	}
	for key, st := range prev {
		if seen[key] {
			continue
		}
		t.changed = true
		if st.State == StateFiring {
			st.UpdatedAt = now
			t.resolved = append(t.resolved, st)
		}
	}
	return t
}
