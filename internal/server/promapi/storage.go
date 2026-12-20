package promapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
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
	s   *store.Store
	ret Retention
	now func() time.Time
	cat catalog

	resMu sync.Mutex
	res   map[int64]resourceInfo
}

type resourceInfo struct{ host, container string }

func newStoreQuerier(s *store.Store, ret Retention) *storeQuerier {
	return &storeQuerier{s: s, ret: ret, now: time.Now, res: map[int64]resourceInfo{}}
}

// seriesSlack widens the metric_series first/last-seen filter: last_seen is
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
	where := "name IN (" + placeholders(len(e.otel)) + ") AND last_seen >= ?"
	args := make([]any, 0, len(e.otel)+2)
	for _, o := range e.otel {
		args = append(args, o)
	}
	args = append(args, time.UnixMilli(from).Add(-seriesSlack).UnixNano())
	if svc, ok := equalValue(ms, "service"); ok {
		where += " AND service = ?"
		args = append(args, svc)
	}
	//nolint:gosec // G701: where is built from constant fragments; every value is bound with ?
	rs, err := q.s.Meta.QueryContext(ctx, "SELECT id, type, temporality, monotonic, labels, resource_id, service FROM metric_series WHERE "+where+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	type row struct {
		ss     storedSeries
		labels string
		rid    int64
		svc    string
	}
	var rows []row
	for rs.Next() {
		var r row
		if err := rs.Scan(&r.ss.id, &r.ss.typ, &r.ss.temporality, &r.ss.monotonic, &r.labels, &r.rid, &r.svc); err != nil {
			rs.Close()
			return nil, err
		}
		rows = append(rows, r)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	rids := make([]int64, len(rows))
	for i, r := range rows {
		rids[i] = r.rid
	}
	resources, err := q.resources(ctx, rids)
	if err != nil {
		return nil, err
	}
	filter := otherMatchers(ms, skip...)
	out := make([]storedSeries, 0, len(rows))
	for _, r := range rows {
		var attrs map[string]string
		_ = json.Unmarshal([]byte(r.labels), &attrs)
		m := make(map[string]string, len(attrs)+4)
		keys := make([]string, 0, len(attrs))
		for k := range attrs {
			keys = append(keys, k)
		}
		sort.Strings(keys) // deterministic when two keys sanitize alike
		for _, k := range keys {
			m[promLabel(k)] = attrs[k]
		}
		m["service"] = r.svc
		ri := resources[r.rid]
		if ri.host != "" {
			m["host"] = ri.host
		}
		if ri.container != "" {
			m["container"] = ri.container
		}
		m[nameLabel] = e.prom
		r.ss.lbls = labelsFromMap(m)
		if r.ss.lbls.matches(filter) {
			out = append(out, r.ss)
		}
	}
	return out, nil
}

func (q *storeQuerier) resources(ctx context.Context, ids []int64) (map[int64]resourceInfo, error) {
	out := map[int64]resourceInfo{}
	var missing []any
	q.resMu.Lock()
	for _, id := range ids {
		if r, ok := q.res[id]; ok {
			out[id] = r
		} else if id != 0 {
			missing = append(missing, id)
		}
	}
	q.resMu.Unlock()
	for len(missing) > 0 {
		chunk := missing[:min(len(missing), 500)]
		missing = missing[len(chunk):]
		//nolint:gosec // G701: only ? placeholders are concatenated
		rs, err := q.s.Meta.QueryContext(ctx, "SELECT id, host, container_name FROM resources WHERE id IN ("+placeholders(len(chunk))+")", chunk...)
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var id int64
			var r resourceInfo
			if err := rs.Scan(&id, &r.host, &r.container); err != nil {
				rs.Close()
				return nil, err
			}
			out[id] = r
			q.resMu.Lock()
			if len(q.res) < 100_000 {
				q.res[id] = r // resources never change
			}
			q.resMu.Unlock()
		}
		rs.Close()
	}
	return out, nil
}

func placeholders(n int) string {
	if n <= 0 {
		return "NULL"
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func withPartition(ctx context.Context, p *store.Partitions, k store.Key, fn func(*sql.DB) error) error {
	h, err := p.Acquire(ctx, k, false)
	if err != nil || h == nil {
		return err
	}
	defer h.Release()
	return fn(h.DB)
}

// chunkIDs splits ids for IN (...) lists.
func chunkIDs(ids []any, n int) [][]any {
	var out [][]any
	for len(ids) > 0 {
		c := ids[:min(len(ids), n)]
		ids = ids[len(c):]
		out = append(out, c)
	}
	return out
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
	ids := make([]any, 0, len(ss))
	for _, s := range ss {
		byID[s.id] = &rawSeries{lbls: s.lbls}
		info[s.id] = s
		ids = append(ids, s.id)
	}
	from, to := time.UnixMilli(p.from), time.UnixMilli(p.to)
	acc := map[int64]float64{} // running totals of delta sums
	var parts *store.Partitions
	switch res {
	case resRaw:
		parts = q.s.Metrics
	case res1m:
		parts = q.s.Roll1m
	default:
		parts = q.s.Roll1h
	}
	bucket := res.bucketMs()
	for _, k := range parts.Keys(from.Add(-time.Duration(bucket)*time.Millisecond), to) {
		for _, chunk := range chunkIDs(ids, 500) {
			var stmt string
			var args []any
			if res == resRaw {
				stmt = "SELECT series_id, ts, value, value, value, value, 1 FROM points WHERE series_id IN (" + placeholders(len(chunk)) + ") AND ts >= ? AND ts <= ? ORDER BY ts"
				args = append(append(args, chunk...), p.from, p.to)
			} else {
				// A rollup row at ts covers [ts, ts+bucket); its sample time is the bucket end.
				stmt = "SELECT series_id, ts, min, max, sum, last, count FROM metric_rollup WHERE series_id IN (" + placeholders(len(chunk)) + ") AND ts >= ? AND ts <= ? ORDER BY ts"
				args = append(append(args, chunk...), floorDiv(p.from-bucket, 1000), floorDiv(p.to-bucket, 1000))
			}
			err := withPartition(ctx, parts, k, func(db *sql.DB) error {
				rs, err := db.QueryContext(ctx, stmt, args...)
				if err != nil {
					return err
				}
				defer rs.Close()
				n := 0
				for rs.Next() {
					var id, ts int64
					var mn, mx, sum, last, count float64
					if err := rs.Scan(&id, &ts, &mn, &mx, &sum, &last, &count); err != nil {
						return err
					}
					s, si := byID[id], info[id]
					smp := sample{t: ts, min: mn, max: mx}
					if res != resRaw {
						smp.t = ts*1000 + bucket
						if smp.t < p.from || smp.t > p.to {
							continue
						}
					}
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
						if err := b.addSamples(4096); err != nil {
							return err
						}
					}
				}
				if err := b.addSamples(n % 4096); err != nil {
					return err
				}
				return rs.Err()
			})
			if err != nil {
				return nil, err
			}
		}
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
	ids := make([]any, 0, len(ss))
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
	from, to := time.UnixMilli(p.from), time.UnixMilli(p.to)
	for _, k := range q.s.Metrics.Keys(from, to) {
		for _, chunk := range chunkIDs(ids, 500) {
			err := withPartition(ctx, q.s.Metrics, k, func(db *sql.DB) error {
				rs, err := db.QueryContext(ctx, "SELECT series_id, ts, count, sum, bounds, counts FROM hist_points WHERE series_id IN ("+placeholders(len(chunk))+") AND ts >= ? AND ts <= ? ORDER BY ts",
					append(append([]any{}, chunk...), p.from, p.to)...)
				if err != nil {
					return err
				}
				defer rs.Close()
				var bounds []float64
				var counts []float64
				for rs.Next() {
					var id, ts int64
					var count, sum float64
					var bj, cj string
					if err := rs.Scan(&id, &ts, &count, &sum, &bj, &cj); err != nil {
						return err
					}
					si := info[id]
					delta := si.temporality == 1
					n := 1
					switch e.kind {
					case kindHistSum:
						err = add(key{id, ""}, si.lbls, ts, sum, delta)
					case kindHistCount:
						err = add(key{id, ""}, si.lbls, ts, count, delta)
					default:
						bounds, counts = bounds[:0], counts[:0]
						if json.Unmarshal([]byte(bj), &bounds) != nil || json.Unmarshal([]byte(cj), &counts) != nil {
							continue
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
					if err := b.addSamples(n); err != nil {
						return err
					}
				}
				return rs.Err()
			})
			if err != nil {
				return nil, err
			}
		}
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
	parts := q.s.Roll1m
	if res == res1h {
		parts = q.s.Roll1h
	}
	bucket := res.bucketMs()
	where := "ts >= ? AND ts <= ?"
	args := []any{floorDiv(p.from-bucket, 1000), floorDiv(p.to-bucket, 1000)}
	if v, ok := equalValue(p.matchers, f.colA); ok {
		where += " AND " + f.colA + " = ?"
		args = append(args, v)
	}
	if v, ok := equalValue(p.matchers, f.colB); ok {
		where += " AND " + f.colB + " = ?"
		args = append(args, v)
	}
	needSketch := false
	for _, e := range es {
		if e.redField == "quantile" || e.redField == "bucket" {
			needSketch = true
		}
	}
	cols := "ts, " + f.colA + ", " + f.colB + ", calls, errors, dur_sum"
	if needSketch {
		cols += ", sketch"
	} else {
		cols += ", NULL"
	}
	stmt := "SELECT " + cols + " FROM " + f.table + " WHERE " + where + " ORDER BY ts"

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
	for _, k := range parts.Keys(time.UnixMilli(p.from-bucket), time.UnixMilli(p.to)) {
		err := withPartition(ctx, parts, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, stmt, args...)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var ts int64
				var a, bb string
				var calls, errs, durSum float64
				var blob []byte
				if err := rs.Scan(&ts, &a, &bb, &calls, &errs, &durSum, &blob); err != nil {
					return err
				}
				t := ts*1000 + bucket
				if t < p.from || t > p.to {
					continue
				}
				var sk *sketch.Sketch
				if needSketch {
					sk = sketch.Decode(blob)
				}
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
			}
			return rs.Err()
		})
		if err != nil {
			return nil, err
		}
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
	ids := make([]any, 0, len(ss))
	for _, s := range ss {
		ids = append(ids, s.id)
	}
	keys := q.s.Metrics.Keys(time.UnixMilli(from), time.UnixMilli(to))
	for i := len(keys) - 1; i >= 0 && len(out) < len(ss); i-- {
		for _, chunk := range chunkIDs(ids, 500) {
			err := withPartition(ctx, q.s.Metrics, keys[i], func(db *sql.DB) error {
				rs, err := db.QueryContext(ctx, "SELECT series_id, max(ts), bounds FROM hist_points WHERE series_id IN ("+placeholders(len(chunk))+") GROUP BY series_id", chunk...)
				if err != nil {
					return err
				}
				defer rs.Close()
				for rs.Next() {
					var id, ts int64
					var bj string
					if err := rs.Scan(&id, &ts, &bj); err != nil {
						return err
					}
					if _, done := out[id]; done {
						continue
					}
					var bounds []float64
					if json.Unmarshal([]byte(bj), &bounds) != nil {
						continue
					}
					les := make([]string, 0, len(bounds)+1)
					for _, b := range bounds {
						les = append(les, formatLe(b))
					}
					out[id] = append(les, "+Inf")
				}
				return rs.Err()
			})
			if err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// redPairs lists distinct (colA, colB) pairs with RED rows in [from, to].
func (q *storeQuerier) redPairs(ctx context.Context, f *redFamily, ms []*matcher, from, to int64) ([][2]string, error) {
	parts := q.s.Roll1m
	if time.Duration(to-from)*time.Millisecond > 7*24*time.Hour || time.Since(time.UnixMilli(from)) > q.ret.OneMinute {
		parts = q.s.Roll1h
	}
	where, args := "ts >= ? AND ts <= ?", []any{floorDiv(from, 1000) - 3600, floorDiv(to, 1000)}
	if v, ok := equalValue(ms, f.colA); ok {
		where += " AND " + f.colA + " = ?"
		args = append(args, v)
	}
	seen := map[[2]string]bool{}
	var out [][2]string
	for _, k := range parts.Keys(time.UnixMilli(from).Add(-time.Hour), time.UnixMilli(to)) {
		err := withPartition(ctx, parts, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, "SELECT DISTINCT "+f.colA+", "+f.colB+" FROM "+f.table+" WHERE "+where, args...)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var pr [2]string
				if err := rs.Scan(&pr[0], &pr[1]); err != nil {
					return err
				}
				if !seen[pr] {
					seen[pr] = true
					out = append(out, pr)
				}
			}
			return rs.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return out, nil
}
