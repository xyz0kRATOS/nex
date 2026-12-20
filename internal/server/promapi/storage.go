package promapi

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

// Retention tells the querier which resolutions still hold data.
type Retention struct {
	Raw, OneMinute time.Duration
}

// resolution of stored data.
type resolution int

const (
	resRaw resolution = iota
	res1m
	res1h
)

func (r resolution) String() string { return [...]string{"raw", "1m", "1h"}[r] }

func (r resolution) bucketMs() int64 {
	switch r {
	case res1m:
		return 60_000
	case res1h:
		return 3_600_000
	}
	return 0
}

// storeQuerier reads nex storage as Prometheus series.
type storeQuerier struct {
	s   store.TelemetryStore
	ret Retention
	now func() time.Time
	cat catalog

	resMu sync.Mutex
	res   map[int64]resourceInfo
}

type resourceInfo struct{ host, container string }

func newStoreQuerier(s store.TelemetryStore, ret Retention) *storeQuerier {
	return &storeQuerier{s: s, ret: ret, now: time.Now, res: map[int64]resourceInfo{}}
}

// seriesSlack widens the series last-seen filter: last_seen is
// flushed to the database periodically.
const seriesSlack = time.Hour

// pickResolution chooses the stored resolution for a selector, like the
// metric query API: raw points for fine steps or short ranges while they are
// retained, then 1-minute rollups, then 1-hour rollups.
func (q *storeQuerier) pickResolution(p selectParams, rollupOnly bool) resolution {
	age := time.Duration(q.now().UnixMilli()-p.from) * time.Millisecond
	span := time.Duration(p.to-p.from) * time.Millisecond
	step := time.Duration(p.step) * time.Millisecond
	rng := time.Duration(p.rng) * time.Millisecond
	fine := step < time.Minute || (rng > 0 && rng < 5*time.Minute)
	if !rollupOnly && fine && age <= q.ret.Raw && span <= 2*24*time.Hour {
		return resRaw
	}
	medium := step < time.Hour || (rng > 0 && rng < 2*time.Hour)
	if medium && age <= q.ret.OneMinute && span <= 62*24*time.Hour {
		return res1m
	}
	return res1h
}

func (q *storeQuerier) entries(ctx context.Context) ([]*entry, error) {
	return q.cat.get(ctx, q.s, q.now())
}

func nameMatchers(ms []*matcher) []*matcher {
	var out []*matcher
	for _, m := range ms {
		if m.name == nameLabel {
			out = append(out, m)
		}
	}
	return out
}

func otherMatchers(ms []*matcher, skip ...string) []*matcher {
	var out []*matcher
outer:
	for _, m := range ms {
		if m.name == nameLabel {
			continue
		}
		for _, s := range skip {
			if m.name == s {
				continue outer
			}
		}
		out = append(out, m)
	}
	return out
}

// equalValue returns the value of an equality matcher on name, if any.
func equalValue(ms []*matcher, name string) (string, bool) {
	for _, m := range ms {
		if m.name == name && m.typ == matchEqual && m.value != "" {
			return m.value, true
		}
	}
	return "", false
}

func (q *storeQuerier) selectSeries(ctx context.Context, p selectParams) ([]*rawSeries, error) {
	all, err := q.entries(ctx)
	if err != nil {
		return nil, err
	}
	nm := nameMatchers(p.matchers)
	var out []*rawSeries
	budget := &loadBudget{series: p.maxSeries, samples: p.maxSamples}
	reds := map[*redFamily][]*entry{}
	for _, e := range all {
		if !e.matchesName(nm) {
			continue
		}
		var got []*rawSeries
		switch e.kind {
		case kindPlain:
			got, err = q.loadPlain(ctx, e, p, budget)
		case kindHistBucket, kindHistSum, kindHistCount:
			got, err = q.loadHist(ctx, e, p, budget)
		case kindRED:
			reds[e.red] = append(reds[e.red], e)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, got...)
	}
	for _, f := range []*redFamily{redService, redEdge} {
		if es := reds[f]; len(es) > 0 {
			got, err := q.loadRED(ctx, f, es, p, budget)
			if err != nil {
				return nil, err
			}
			out = append(out, got...)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].lbls.less(out[j].lbls) })
	return out, nil
}

// loadBudget tracks the series and samples one selector may still load.
type loadBudget struct{ series, samples int }

func (b *loadBudget) addSeries(n int) error {
	b.series -= n
	if b.series < 0 {
		return &errLimit{"query selects too many series; add label matchers"}
	}
	return nil
}

func (b *loadBudget) addSamples(n int) error {
	b.samples -= n
	if b.samples < 0 {
		return &errLimit{"query would load too many samples; narrow the selector or use a larger step"}
	}
	return nil
}

// storedSeries is a metric_series row with its Prometheus labels.
type storedSeries struct {
	id          int64
	typ         int
	temporality int
	monotonic   bool
	lbls        labels
}

// findSeries reads the metric_series rows for e seen since from and
// pass the non-name matchers (except those named in skip).
func (q *storeQuerier) findSeries(ctx context.Context, e *entry, ms []*matcher, from int64, skip ...string) ([]storedSeries, error) {
	// No first_seen bound: data replayed late from an agent's spool can be
	// older than the series row.
	f := store.SeriesFilter{Names: e.otel, SeenSince: time.UnixMilli(from).Add(-seriesSlack).UnixNano()}
	if svc, ok := equalValue(ms, "service"); ok {
		f.Service = svc
	}
	rows, err := q.s.FindSeries(ctx, f)
	if err != nil {
		return nil, err
	}
	rids := make([]int64, len(rows))
	for i, r := range rows {
		rids[i] = r.ResourceID
	}
	resources, err := q.resources(ctx, rids)
	if err != nil {
		return nil, err
	}
	filter := otherMatchers(ms, skip...)
	out := make([]storedSeries, 0, len(rows))
	for _, r := range rows {
		attrs := r.Labels
		m := make(map[string]string, len(attrs)+4)
		keys := make([]string, 0, len(attrs))
		for k := range attrs {
			keys = append(keys, k)
		}
		sort.Strings(keys) // deterministic when two keys sanitize alike
		for _, k := range keys {
			m[promLabel(k)] = attrs[k]
		}
		m["service"] = r.Service
		ri := resources[r.ResourceID]
		if ri.host != "" {
			m["host"] = ri.host
		}
		if ri.container != "" {
			m["container"] = ri.container
		}
		m[nameLabel] = e.prom
		ss := storedSeries{id: r.ID, typ: r.Type, temporality: r.Temporality, monotonic: r.Monotonic, lbls: labelsFromMap(m)}
		if ss.lbls.matches(filter) {
			out = append(out, ss)
		}
	}
	return out, nil
}

func (q *storeQuerier) resources(ctx context.Context, ids []int64) (map[int64]resourceInfo, error) {
	out := map[int64]resourceInfo{}
	var missing []int64
	q.resMu.Lock()
	for _, id := range ids {
		if r, ok := q.res[id]; ok {
			out[id] = r
		} else if id != 0 {
			missing = append(missing, id)
		}
	}
	q.resMu.Unlock()
	if len(missing) == 0 {
		return out, nil
	}
	found, err := q.s.Resources(ctx, missing)
	if err != nil {
		return nil, err
	}
	q.resMu.Lock()
	for id, ri := range found {
		r := resourceInfo{host: ri.Host, container: ri.ContainerName}
		out[id] = r
		if len(q.res) < 100_000 {
			q.res[id] = r // resources never change
		}
	}
	q.resMu.Unlock()
	return out, nil
}

func (q *storeQuerier) loadPlain(ctx context.Context, e *entry, p selectParams, b *loadBudget) ([]*rawSeries, error) {
	ss, err := q.findSeries(ctx, e, p.matchers, p.from)
	if err != nil || len(ss) == 0 {
		return nil, err
	}
	if err := b.addSeries(len(ss)); err != nil {
		return nil, err
	}
	res := q.pickResolution(p, e.rollupOnly)
	byID := make(map[int64]*rawSeries, len(ss))
	info := make(map[int64]storedSeries, len(ss))
	ids := make([]int64, 0, len(ss))
	for _, s := range ss {
		byID[s.id] = &rawSeries{lbls: s.lbls}
		info[s.id] = s
		ids = append(ids, s.id)
	}
	acc := map[int64]float64{} // running totals of delta sums
	bucket := res.bucketMs()
	n := 0
	add := func(id int64, smp sample, sum, last, count float64) error {
		s, si := byID[id], info[id]
		switch {
		case si.typ == store.MetricSum && si.temporality == 1:
			// Delta sums become cumulative counters so rate() works.
			acc[id] += sum
			smp.v, smp.min, smp.max = acc[id], acc[id], acc[id]
		case si.typ == store.MetricSum && si.monotonic:
			smp.v = last
		default:
			smp.v = sum / math.Max(count, 1) // gauge: the bucket average
		}
		s.samples = append(s.samples, smp)
		n++
		if n%4096 == 0 {
			return b.addSamples(4096)
		}
		return nil
	}
	if res == resRaw {
		err = q.s.ScanPoints(ctx, store.PointQuery{SeriesIDs: ids, From: p.from, To: p.to + 1, Ordered: true}, func(r store.PointRow) error {
			return add(r.SeriesID, sample{t: r.TS, min: r.Value, max: r.Value}, r.Value, r.Value, 1)
		})
	} else {
		// A rollup row at ts covers [ts, ts+bucket); its sample time is the bucket end.
		rq := store.MetricRollupQuery{Resolution: store.Res1m, SeriesIDs: ids, From: floorDiv(p.from-bucket, 1000), To: floorDiv(p.to-bucket, 1000) + 1, Ordered: true}
		if res == res1h {
			rq.Resolution = store.Res1h
		}
		err = q.s.ScanMetricRollups(ctx, rq, func(r store.MetricRollupRow) error {
			t := r.TS*1000 + bucket
			if t < p.from || t > p.to {
				return nil
			}
			return add(r.SeriesID, sample{t: t, min: r.Min, max: r.Max}, r.Sum, r.Last, float64(r.Count))
		})
	}
	if err == nil {
		err = b.addSamples(n % 4096)
	}
	if err != nil {
		return nil, err
	}
	out := make([]*rawSeries, 0, len(ss))
	for _, s := range ss {
		if r := byID[s.id]; len(r.samples) > 0 {
			sortSamples(r.samples)
			out = append(out, r)
		}
	}
	return out, nil
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

func sortSamples(s []sample) {
	if !sort.SliceIsSorted(s, func(i, j int) bool { return s[i].t < s[j].t }) {
		sort.SliceStable(s, func(i, j int) bool { return s[i].t < s[j].t })
	}
}

// formatLe renders a bucket bound like Prometheus client libraries do.
func formatLe(v float64) string {
	if math.IsInf(v, 1) {
		return "+Inf"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// loadHist expands stored histograms (raw only: histograms have no
// rollups) into _bucket / _sum / _count series.
func (q *storeQuerier) loadHist(ctx context.Context, e *entry, p selectParams, b *loadBudget) ([]*rawSeries, error) {
	age := time.Duration(q.now().UnixMilli()-p.from) * time.Millisecond
	if age > q.ret.Raw+24*time.Hour {
		return nil, nil
	}
	ss, err := q.findSeries(ctx, e, p.matchers, p.from, "le")
	if err != nil || len(ss) == 0 {
		return nil, err
	}
	info := make(map[int64]storedSeries, len(ss))
	ids := make([]int64, 0, len(ss))
	for _, s := range ss {
		info[s.id] = s
		ids = append(ids, s.id)
	}
	leMatchers := []*matcher{}
	for _, m := range p.matchers {
		if m.name == "le" {
			leMatchers = append(leMatchers, m)
		}
	}
	type key struct {
		id int64
		le string
	}
	out := map[key]*rawSeries{}
	var order []key
	acc := map[key]float64{}
	get := func(k key, base labels) (*rawSeries, error) {
		r := out[k]
		if r == nil {
			l := base
			if e.kind == kindHistBucket {
				l = base.with("le", k.le)
				if !l.matches(leMatchers) {
					return nil, nil
				}
			}
			if err := b.addSeries(1); err != nil {
				return nil, err
			}
			r = &rawSeries{lbls: l}
			out[k] = r
			order = append(order, k)
		}
		return r, nil
	}
	add := func(k key, base labels, t int64, v float64, delta bool) error {
		r, err := get(k, base)
		if err != nil || r == nil {
			return err
		}
		if delta {
			acc[k] += v
			v = acc[k]
		}
		r.samples = append(r.samples, sample{t: t, v: v, min: v, max: v})
		return nil
	}
	var bounds, counts []float64
	err = q.s.ScanHistograms(ctx, store.PointQuery{SeriesIDs: ids, From: p.from, To: p.to + 1, Ordered: true}, func(h store.HistRow) error {
		si := info[h.SeriesID]
		id, ts, count, sum := h.SeriesID, h.TS, float64(h.Count), h.Sum
		delta := si.temporality == 1
		n := 1
		var err error
		switch e.kind {
		case kindHistSum:
			err = add(key{id, ""}, si.lbls, ts, sum, delta)
		case kindHistCount:
			err = add(key{id, ""}, si.lbls, ts, count, delta)
		default:
			bounds, counts = bounds[:0], counts[:0]
			if json.Unmarshal([]byte(h.Bounds), &bounds) != nil || json.Unmarshal([]byte(h.Counts), &counts) != nil {
				return nil
			}
			cum := 0.0
			for i, bound := range bounds {
				if i < len(counts) {
					cum += counts[i]
				}
				if err = add(key{id, formatLe(bound)}, si.lbls, ts, cum, delta); err != nil {
					return err
				}
			}
			err = add(key{id, "+Inf"}, si.lbls, ts, count, delta)
			n = len(bounds) + 1
		}
		if err != nil {
			return err
		}
		return b.addSamples(n)
	})
	if err != nil {
		return nil, err
	}
	res := make([]*rawSeries, 0, len(order))
	for _, k := range order {
		r := out[k]
		sortSamples(r.samples)
		res = append(res, r)
	}
	return res, nil
}

// redCell accumulates one synthetic series built from RED rows.
type redKey struct {
	e     *entry
	a, b  string
	extra string // quantile or le
}

// loadRED builds synthetic series from service_red / service_edges rows.
// Counters are cumulative from the start of the loaded window.
func (q *storeQuerier) loadRED(ctx context.Context, f *redFamily, es []*entry, p selectParams, b *loadBudget) ([]*rawSeries, error) {
	res := q.pickResolution(p, true)
	bucket := res.bucketMs()
	rq := store.REDQuery{Table: f.table, Resolution: store.Res1m, From: floorDiv(p.from-bucket, 1000), To: floorDiv(p.to-bucket, 1000) + 1, Ordered: true}
	if res == res1h {
		rq.Resolution = store.Res1h
	}
	if v, ok := equalValue(p.matchers, f.colA); ok {
		rq.A = &v
	}
	if v, ok := equalValue(p.matchers, f.colB); ok {
		rq.B = &v
	}
	for _, e := range es {
		if e.redField == "quantile" || e.redField == "bucket" {
			rq.WithSketch = true
		}
	}
	needSketch := rq.WithSketch

	filter := otherMatchers(p.matchers)
	series := map[redKey]*rawSeries{}
	rejected := map[redKey]bool{}
	acc := map[redKey]float64{}
	emit := func(k redKey, t int64, v float64, counter bool) error {
		if rejected[k] {
			return nil
		}
		r := series[k]
		if r == nil {
			m := map[string]string{nameLabel: k.e.prom, f.colA: k.a, f.colB: k.b}
			switch k.e.redField {
			case "quantile":
				m["quantile"] = k.extra
			case "bucket":
				m["le"] = k.extra
			}
			l := labelsFromMap(m)
			if !l.matches(filter) {
				rejected[k] = true
				return nil
			}
			if err := b.addSeries(1); err != nil {
				return err
			}
			r = &rawSeries{lbls: l}
			series[k] = r
			// Counters start from zero at the beginning of their first
			// loaded bucket, so one bucket of traffic already has an increase.
			if counter && t-bucket >= p.from {
				r.samples = append(r.samples, sample{t: t - bucket})
			}
		}
		if counter {
			acc[k] += v
			v = acc[k]
		}
		r.samples = append(r.samples, sample{t: t, v: v, min: v, max: v})
		return b.addSamples(1)
	}
	err := q.s.ScanRED(ctx, rq, func(row store.REDRow) error {
		a, bb := row.A, row.B
		calls, errs, durSum := float64(row.Calls), float64(row.Errors), row.DurSum
		t := row.TS*1000 + bucket
		if t < p.from || t > p.to {
			return nil
		}
		var sk *sketch.Sketch
		if needSketch {
			sk = sketch.Decode(row.Sketch)
		}
		var err error
		for _, e := range es {
			rk := redKey{e: e, a: a, b: bb}
			switch e.redField {
			case "calls", "count":
				err = emit(rk, t, calls, true)
			case "errors":
				err = emit(rk, t, errs, true)
			case "sum":
				err = emit(rk, t, durSum/1000, true)
			case "quantile":
				if calls == 0 {
					continue
				}
				for _, qv := range redQuantiles {
					rk.extra = formatLe(qv)
					if err = emit(rk, t, sk.Quantile(qv)/1000, false); err != nil {
						break
					}
				}
			case "bucket":
				for _, le := range redBuckets {
					rk.extra = formatLe(le)
					if err = emit(rk, t, float64(sk.CountAtMost(le*1000)), true); err != nil {
						break
					}
				}
				if err == nil {
					rk.extra = "+Inf"
					err = emit(rk, t, calls, true)
				}
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]*rawSeries, 0, len(series))
	for _, r := range series {
		sortSamples(r.samples)
		out = append(out, r)
	}
	return out, nil
}

// ------------------------------------------------------- series listing ---

// listSeries returns the label sets of series matching ms (nil: every
// series) that have data in [from, to], without reading samples (except a
// histogram's bucket bounds). At most limit sets are returned.
func (q *storeQuerier) listSeries(ctx context.Context, ms []*matcher, from, to int64, limit int) ([]labels, bool, error) {
	all, err := q.entries(ctx)
	if err != nil {
		return nil, false, err
	}
	nm := nameMatchers(ms)
	var out []labels
	full := func() bool { return len(out) >= limit }
	var redEs map[*redFamily][]*entry
	for _, e := range all {
		if full() {
			return out, true, nil
		}
		if !e.matchesName(nm) {
			continue
		}
		switch e.kind {
		case kindRED:
			if redEs == nil {
				redEs = map[*redFamily][]*entry{}
			}
			redEs[e.red] = append(redEs[e.red], e)
			continue
		case kindHistBucket:
			ss, err := q.findSeries(ctx, e, ms, from, "le")
			if err != nil {
				return nil, false, err
			}
			les, err := q.bucketBounds(ctx, ss, from, to)
			if err != nil {
				return nil, false, err
			}
			for _, s := range ss {
				for _, le := range les[s.id] {
					l := s.lbls.with("le", le)
					if l.matches(ms) && !full() {
						out = append(out, l)
					}
				}
			}
		default:
			ss, err := q.findSeries(ctx, e, ms, from)
			if err != nil {
				return nil, false, err
			}
			for _, s := range ss {
				if !full() {
					out = append(out, s.lbls)
				}
			}
		}
	}
	for _, f := range []*redFamily{redService, redEdge} {
		es := redEs[f]
		if len(es) == 0 {
			continue
		}
		pairs, err := q.redPairs(ctx, f, ms, from, to)
		if err != nil {
			return nil, false, err
		}
		for _, e := range es {
			for _, pr := range pairs {
				base := map[string]string{nameLabel: e.prom, f.colA: pr[0], f.colB: pr[1]}
				var extras []string
				var extraLabel string
				switch e.redField {
				case "quantile":
					extraLabel = "quantile"
					for _, qv := range redQuantiles {
						extras = append(extras, formatLe(qv))
					}
				case "bucket":
					extraLabel = "le"
					for _, le := range redBuckets {
						extras = append(extras, formatLe(le))
					}
					extras = append(extras, "+Inf")
				default:
					extras = []string{""}
				}
				for _, x := range extras {
					if extraLabel != "" {
						base[extraLabel] = x
					}
					l := labelsFromMap(base)
					if l.matches(ms) {
						if full() {
							return out, true, nil
						}
						out = append(out, l)
					}
				}
			}
		}
	}
	return out, false, nil
}

// bucketBounds returns each histogram series' bucket bounds as le values,
// from its newest stored point in range.
func (q *storeQuerier) bucketBounds(ctx context.Context, ss []storedSeries, from, to int64) (map[int64][]string, error) {
	out := map[int64][]string{}
	if len(ss) == 0 {
		return out, nil
	}
	ids := make([]int64, 0, len(ss))
	for _, s := range ss {
		ids = append(ids, s.id)
	}
	found, err := q.s.HistogramBounds(ctx, ids, from, to)
	if err != nil {
		return nil, err
	}
	for id, bounds := range found {
		les := make([]string, 0, len(bounds)+1)
		for _, b := range bounds {
			les = append(les, formatLe(b))
		}
		out[id] = append(les, "+Inf")
	}
	return out, nil
}

// redPairs lists distinct (colA, colB) pairs with RED rows in [from, to].
func (q *storeQuerier) redPairs(ctx context.Context, f *redFamily, ms []*matcher, from, to int64) ([][2]string, error) {
	rq := store.REDQuery{Table: f.table, Resolution: store.Res1m, From: floorDiv(from, 1000) - 3600, To: floorDiv(to, 1000) + 1}
	if time.Duration(to-from)*time.Millisecond > 7*24*time.Hour || time.Since(time.UnixMilli(from)) > q.ret.OneMinute {
		rq.Resolution = store.Res1h
	}
	if v, ok := equalValue(ms, f.colA); ok {
		rq.A = &v
	}
	return q.s.REDPairs(ctx, rq)
}
