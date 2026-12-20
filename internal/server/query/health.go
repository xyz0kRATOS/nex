package query

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/xyz0kRATOS/nex/internal/analysis"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

// HealthWindow is how far back "current" health looks from the range end.
const HealthWindow = 15 * time.Minute

// HealthResult is every service's current health.
type HealthResult struct {
	From     time.Time         `json:"from"`
	To       time.Time         `json:"to"`
	Services []analysis.Health `json:"services"`
}

type baselineCache struct {
	mu      sync.Mutex
	at      time.Time
	asOf    time.Time
	service map[string]float64
	edges   map[[2]string]float64
}

// Health scores every known service over [to-HealthWindow, to].
func (e *Engine) Health(ctx context.Context, to time.Time) (HealthResult, error) {
	from := to.Add(-HealthWindow)
	res := HealthResult{From: from, To: to, Services: []analysis.Health{}}

	type acc struct {
		calls, errs uint64
		sk          *sketch.Sketch
	}
	svc := map[string]*acc{}
	err := e.redRows(ctx, store.REDServices, redFilter{}, from, to, time.Minute, func(_ int64, s, _ string, calls, errs uint64, sk *sketch.Sketch) {
		a := svc[s]
		if a == nil {
			a = &acc{sk: sketch.New()}
			svc[s] = a
		}
		a.calls += calls
		a.errs += errs
		a.sk.Merge(sk)
	})
	if err != nil {
		return res, err
	}
	edges := map[[2]string]*acc{}
	err = e.redRows(ctx, store.REDEdges, redFilter{}, from, to, time.Minute, func(_ int64, p, c string, calls, errs uint64, sk *sketch.Sketch) {
		k := [2]string{p, c}
		a := edges[k]
		if a == nil {
			a = &acc{sk: sketch.New()}
			edges[k] = a
		}
		a.calls += calls
		a.errs += errs
		a.sk.Merge(sk)
	})
	if err != nil {
		return res, err
	}
	baseSvc, baseEdges, err := e.baselines(ctx, from)
	if err != nil {
		return res, err
	}
	cpu, err := e.peakByService(ctx, "container.cpu.utilization", "avg", from, to)
	if err != nil {
		return res, err
	}
	mem, err := e.peakByService(ctx, "container.memory.utilization", "max", from, to)
	if err != nil {
		return res, err
	}
	events, err := e.Events(ctx, from, to, "", 1000)
	if err != nil {
		return res, err
	}
	restarts, ooms := map[string]int{}, map[string]int{}
	for _, ev := range events {
		switch ev.Kind {
		case "oom":
			ooms[ev.Service]++
		case "die":
			// Crashes only: clean exits (0) and kills (137, usually OOM or a
			// manual stop) are not restarts of a failing process.
			if code := ev.Attrs["container.exit_code"]; code != "" && code != "0" && code != "137" && code != "143" {
				restarts[ev.Service]++
			}
		}
	}

	var inputs []analysis.HealthInput
	for _, si := range e.s.ServiceList() {
		in := analysis.HealthInput{Service: si.Name, CPU: -1, Memory: -1, Restarts: restarts[si.Name], OOMKills: ooms[si.Name]}
		if a := svc[si.Name]; a != nil {
			in.Calls, in.Errors, in.P95Ms = a.calls, a.errs, a.sk.Quantile(0.95)
		}
		in.BaselineP95Ms = baseSvc[si.Name]
		if v, ok := cpu[si.Name]; ok {
			in.CPU = v
		}
		if v, ok := mem[si.Name]; ok {
			in.Memory = v
		}
		for k, a := range edges {
			if k[0] == si.Name {
				in.Deps = append(in.Deps, analysis.DepInput{
					Callee: k[1], Calls: a.calls, Errors: a.errs,
					P95Ms: a.sk.Quantile(0.95), BaselineP95Ms: baseEdges[k],
				})
			}
		}
		sort.Slice(in.Deps, func(i, j int) bool { return in.Deps[i].Callee < in.Deps[j].Callee })
		inputs = append(inputs, in)
	}
	scores := analysis.ScoreServices(inputs)
	for _, in := range inputs {
		res.Services = append(res.Services, scores[in.Service])
	}
	return res, nil
}

// baselines returns p95 per service and per edge over the 24h before
// `before`, cached for five minutes (they move slowly and cost a scan).
func (e *Engine) baselines(ctx context.Context, before time.Time) (map[string]float64, map[[2]string]float64, error) {
	e.base.mu.Lock()
	defer e.base.mu.Unlock()
	if e.base.service != nil && time.Since(e.base.at) < 5*time.Minute && absDur(e.base.asOf.Sub(before)) < 5*time.Minute {
		return e.base.service, e.base.edges, nil
	}
	from := before.Add(-24 * time.Hour)
	svc := map[string]*sketch.Sketch{}
	err := e.redRows(ctx, store.REDServices, redFilter{}, from, before, time.Minute, func(_ int64, s, _ string, _, _ uint64, sk *sketch.Sketch) {
		if svc[s] == nil {
			svc[s] = sketch.New()
		}
		svc[s].Merge(sk)
	})
	if err != nil {
		return nil, nil, err
	}
	edges := map[[2]string]*sketch.Sketch{}
	err = e.redRows(ctx, store.REDEdges, redFilter{}, from, before, time.Minute, func(_ int64, p, c string, _, _ uint64, sk *sketch.Sketch) {
		k := [2]string{p, c}
		if edges[k] == nil {
			edges[k] = sketch.New()
		}
		edges[k].Merge(sk)
	})
	if err != nil {
		return nil, nil, err
	}
	// A baseline needs enough samples to mean something.
	const minSamples = 50
	e.base.service, e.base.edges = map[string]float64{}, map[[2]string]float64{}
	for k, s := range svc {
		if s.Count() >= minSamples {
			e.base.service[k] = s.Quantile(0.95)
		}
	}
	for k, s := range edges {
		if s.Count() >= minSamples {
			e.base.edges[k] = s.Quantile(0.95)
		}
	}
	e.base.at, e.base.asOf = time.Now(), before
	return e.base.service, e.base.edges, nil
}

// peakByService returns, per service, the highest 1-minute value of a
// container metric in the window.
func (e *Engine) peakByService(ctx context.Context, metric, agg string, from, to time.Time) (map[string]float64, error) {
	r, err := e.Metric(ctx, MetricQuery{Name: metric, From: from, To: to, Step: time.Minute, Agg: agg, GroupBy: []string{"service"}},
		Retention{Raw: 365 * 24 * time.Hour, OneMinute: 365 * 24 * time.Hour})
	if err != nil {
		return nil, err
	}
	out := map[string]float64{}
	for _, s := range r.Series {
		name := s.Labels["service"]
		for _, p := range s.Points {
			out[name] = max(out[name], p[1])
		}
	}
	return out, nil
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
