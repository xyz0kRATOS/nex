package query

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

// Retention tells the engine which resolution is still available.
type Retention struct {
	Raw, OneMinute time.Duration
}

// MaxPoints caps buckets per series; the step grows to respect it.
const MaxPoints = 1000

// MaxSeries caps series per metric query.
const MaxSeries = 200

// MetricName describes a metric present in storage.
type MetricName struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Unit     string   `json:"unit,omitempty"`
	Services []string `json:"services"`
}

var metricTypes = map[int]string{store.MetricGauge: "gauge", store.MetricSum: "sum", store.MetricHistogram: "histogram"}

// MetricNames lists metrics, optionally for one service.
func (e *Engine) MetricNames(ctx context.Context, service string) ([]MetricName, error) {
	where, args := "", []any{}
	if service != "" {
		where, args = "WHERE service = ?", append(args, service)
	}
	rs, err := e.s.Meta.QueryContext(ctx, "SELECT name, type, unit, group_concat(DISTINCT service) FROM metric_series "+where+" GROUP BY name, type, unit ORDER BY name", args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []MetricName{}
	for rs.Next() {
		var m MetricName
		var typ int
		var svcs sql.NullString
		if err := rs.Scan(&m.Name, &typ, &m.Unit, &svcs); err != nil {
			return nil, err
		}
		m.Type = metricTypes[typ]
		m.Services = strings.Split(svcs.String, ",")
		out = append(out, m)
	}
	return out, rs.Err()
}

// MetricQuery selects and aggregates one metric.
type MetricQuery struct {
	Name     string
	Service  string
	Labels   map[string]string // equality on point labels, or resource fields "host" / "container"
	From, To time.Time
	Step     time.Duration
	// Agg within a bucket: avg (default), min, max, sum, last, rate.
	// rate is per-second increase for counters (resets handled).
	Agg string
	// GroupBy merges series sharing these keys (labels, or service/host/container).
	// Empty keeps every series.
	GroupBy []string
}

// SeriesResult is one returned series.
type SeriesResult struct {
	Labels map[string]string `json:"labels"`
	Points [][2]float64      `json:"points"` // [unix seconds, value]
}

// MetricResult is the answer to a MetricQuery.
type MetricResult struct {
	Name       string         `json:"name"`
	Unit       string         `json:"unit,omitempty"`
	StepSecs   float64        `json:"step_seconds"`
	Resolution string         `json:"resolution"` // raw, 1m, 1h
	Series     []SeriesResult `json:"series"`
	Truncated  bool           `json:"truncated,omitempty"`
}

type seriesInfo struct {
	id          int64
	labels      map[string]string
	unit        string
	temporality int
	monotonic   bool
}

// Metric runs a metric query.
func (e *Engine) Metric(ctx context.Context, q MetricQuery, ret Retention) (MetricResult, error) {
	if q.Name == "" {
		return MetricResult{}, fmt.Errorf("metric name required")
	}
	span := q.To.Sub(q.From)
	if span <= 0 {
		return MetricResult{}, fmt.Errorf("empty time range")
	}
	step := q.Step
	if step <= 0 {
		step = span / 200
	}
	if minStep := span / MaxPoints; step < minStep {
		step = minStep
	}
	if step < time.Second {
		step = time.Second
	}
	res := MetricResult{Name: q.Name, Series: []SeriesResult{}}
	switch {
	case step < time.Minute && time.Since(q.From) <= ret.Raw:
		res.Resolution = "raw"
	case step < time.Hour && time.Since(q.From) <= ret.OneMinute:
		res.Resolution = "1m"
		step = max(step, time.Minute).Truncate(time.Minute)
	default:
		res.Resolution = "1h"
		step = max(step, time.Hour).Truncate(time.Hour)
	}
	res.StepSecs = step.Seconds()

	series, truncated, err := e.selectSeries(ctx, q)
	if err != nil {
		return res, err
	}
	res.Truncated = truncated
	if len(series) == 0 {
		return res, nil
	}
	res.Unit = series[0].unit
	byID := map[int64]*seriesInfo{}
	ids := make([]any, 0, len(series))
	for i := range series {
		byID[series[i].id] = &series[i]
		ids = append(ids, series[i].id)
	}

	// Collect samples per series: for raw, each point; for rollups, one
	// pre-aggregated row per minute/hour.
	type sample struct {
		ts                  float64 // seconds
		min, max, sum, last float64
		count               float64
	}
	samples := map[int64][]sample{}
	var parts *store.Partitions
	var sqlText string
	fromV, toV := q.From.UnixMilli(), q.To.UnixMilli()
	switch res.Resolution {
	case "raw":
		parts = e.s.Metrics
		sqlText = `SELECT series_id, ts, value, value, value, value, 1 FROM points WHERE series_id IN (%s) AND ts >= ? AND ts < ? ORDER BY ts`
	case "1m":
		parts = e.s.Roll1m
		fromV, toV = q.From.Unix(), q.To.Unix()
		sqlText = `SELECT series_id, ts, min, max, sum, last, count FROM metric_rollup WHERE series_id IN (%s) AND ts >= ? AND ts < ? ORDER BY ts`
	default:
		parts = e.s.Roll1h
		fromV, toV = q.From.Unix(), q.To.Unix()
		sqlText = `SELECT series_id, ts, min, max, sum, last, count FROM metric_rollup WHERE series_id IN (%s) AND ts >= ? AND ts < ? ORDER BY ts`
	}
	stmt := fmt.Sprintf(sqlText, placeholders(len(ids)))
	for _, k := range parts.Keys(q.From, q.To) {
		err := withPartition(ctx, parts, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, stmt, append(append([]any{}, ids...), fromV, toV)...)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var id int64
				var ts float64
				var s sample
				if err := rs.Scan(&id, &ts, &s.min, &s.max, &s.sum, &s.last, &s.count); err != nil {
					return err
				}
				if res.Resolution == "raw" {
					ts /= 1000
				}
				s.ts = ts
				samples[id] = append(samples[id], s)
			}
			return rs.Err()
		})
		if err != nil {
			return res, err
		}
	}

	agg := strings.ToLower(q.Agg)
	if agg == "" {
		agg = "avg"
	}
	stepS := step.Seconds()
	bucketOf := func(ts float64) float64 { return math.Floor(ts/stepS) * stepS }

	// Per-series bucket values.
	type bucketVal struct {
		v float64
		n float64
	}
	perSeries := map[int64]map[float64]bucketVal{}
	for id, ss := range samples {
		sort.Slice(ss, func(i, j int) bool { return ss[i].ts < ss[j].ts })
		info := byID[id]
		b := map[float64]bucketVal{}
		if agg == "rate" {
			// Per-bucket increase / step. Cumulative counters: difference of
			// last values with reset detection; deltas: sum.
			var prev float64
			havePrev := false
			for _, s := range ss {
				k := bucketOf(s.ts)
				var inc float64
				if info.temporality == 1 { // delta
					inc = s.sum
				} else {
					if havePrev {
						inc = s.last - prev
						if inc < 0 { // counter reset
							inc = s.last
						}
					}
					prev, havePrev = s.last, true
				}
				cur := b[k]
				cur.v += inc
				cur.n = 1
				b[k] = cur
			}
			for k, v := range b {
				b[k] = bucketVal{v.v / stepS, 1}
			}
		} else {
			for _, s := range ss {
				k := bucketOf(s.ts)
				cur, ok := b[k]
				switch agg {
				case "min":
					if !ok || s.min < cur.v {
						cur.v = s.min
					}
					cur.n = 1
				case "max":
					if !ok || s.max > cur.v {
						cur.v = s.max
					}
					cur.n = 1
				case "sum":
					cur.v += s.sum
					cur.n = 1
				case "last":
					cur.v, cur.n = s.last, 1
				default: // avg
					cur.v += s.sum
					cur.n += s.count
				}
				b[k] = cur
			}
			if agg == "avg" {
				for k, v := range b {
					if v.n > 0 {
						b[k] = bucketVal{v.v / v.n, 1}
					}
				}
			}
		}
		perSeries[id] = b
	}

	// Group series.
	type group struct {
		labels  map[string]string
		buckets map[float64][]float64
	}
	groups := map[string]*group{}
	var keys []string
	for i := range series {
		info := &series[i]
		b := perSeries[info.id]
		if len(b) == 0 {
			continue
		}
		labels := info.labels
		if len(q.GroupBy) > 0 {
			labels = map[string]string{}
			for _, gk := range q.GroupBy {
				labels[gk] = info.labels[gk]
			}
		}
		lk, _ := json.Marshal(labels)
		g := groups[string(lk)]
		if g == nil {
			g = &group{labels: labels, buckets: map[float64][]float64{}}
			groups[string(lk)] = g
			keys = append(keys, string(lk))
		}
		for ts, v := range b {
			g.buckets[ts] = append(g.buckets[ts], v.v)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		g := groups[k]
		sr := SeriesResult{Labels: g.labels, Points: make([][2]float64, 0, len(g.buckets))}
		for ts, vals := range g.buckets {
			sr.Points = append(sr.Points, [2]float64{ts, combine(agg, vals)})
		}
		sort.Slice(sr.Points, func(i, j int) bool { return sr.Points[i][0] < sr.Points[j][0] })
		res.Series = append(res.Series, sr)
	}
	return res, nil
}

// combine merges values of grouped series in one bucket.
func combine(agg string, vals []float64) float64 {
	switch agg {
	case "sum", "rate":
		s := 0.0
		for _, v := range vals {
			s += v
		}
		return s
	case "max":
		m := math.Inf(-1)
		for _, v := range vals {
			m = math.Max(m, v)
		}
		return m
	case "min":
		m := math.Inf(1)
		for _, v := range vals {
			m = math.Min(m, v)
		}
		return m
	default:
		s := 0.0
		for _, v := range vals {
			s += v
		}
		return s / float64(len(vals))
	}
}

// selectSeries finds series matching name, service and label filters. The
// returned labels include service/host/container for grouping and display.
func (e *Engine) selectSeries(ctx context.Context, q MetricQuery) ([]seriesInfo, bool, error) {
	where, args := "name = ?", []any{q.Name}
	if q.Service != "" {
		where += " AND service = ?"
		args = append(args, q.Service)
	}
	rs, err := e.s.Meta.QueryContext(ctx, "SELECT id, labels, unit, temporality, monotonic, resource_id, service FROM metric_series WHERE "+where, args...)
	if err != nil {
		return nil, false, err
	}
	type row struct {
		info seriesInfo
		rid  int64
		svc  string
	}
	var rows []row
	for rs.Next() {
		var r row
		var labels string
		if err := rs.Scan(&r.info.id, &labels, &r.info.unit, &r.info.temporality, &r.info.monotonic, &r.rid, &r.svc); err != nil {
			rs.Close()
			return nil, false, err
		}
		_ = json.Unmarshal([]byte(labels), &r.info.labels)
		if r.info.labels == nil {
			r.info.labels = map[string]string{}
		}
		rows = append(rows, r)
	}
	rs.Close()
	rids := make([]int64, len(rows))
	for i, r := range rows {
		rids[i] = r.rid
	}
	rmap, err := e.resources(ctx, rids)
	if err != nil {
		return nil, false, err
	}
	var out []seriesInfo
	truncated := false
	for _, r := range rows {
		res := rmap[r.rid]
		l := r.info.labels
		l["service"] = r.svc
		if res.Host != "" {
			l["host"] = res.Host
		}
		if res.ContainerName != "" {
			l["container"] = res.ContainerName
		}
		ok := true
		for k, v := range q.Labels {
			if !Glob(v, l[k]) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if len(out) >= MaxSeries {
			truncated = true
			break
		}
		out = append(out, r.info)
	}
	return out, truncated, nil
}

// ------------------------------------------------------------ RED, edges ---

// REDPoint is one bucket of request rate, errors and latency.
type REDPoint struct {
	Time      time.Time `json:"time"`
	Calls     uint64    `json:"calls"`
	Errors    uint64    `json:"errors"`
	Rate      float64   `json:"rate_per_sec"`
	ErrorRate float64   `json:"error_rate"`
	P50       float64   `json:"p50_ms"`
	P95       float64   `json:"p95_ms"`
	P99       float64   `json:"p99_ms"`
}

type redAcc struct {
	calls, errors uint64
	sk            *sketch.Sketch
}

func (a *redAcc) point(t time.Time, secs float64) REDPoint {
	p := REDPoint{Time: t, Calls: a.calls, Errors: a.errors}
	if secs > 0 {
		p.Rate = float64(a.calls) / secs
	}
	if a.calls > 0 {
		p.ErrorRate = float64(a.errors) / float64(a.calls)
	}
	p.P50, p.P95, p.P99 = a.sk.Quantile(0.5), a.sk.Quantile(0.95), a.sk.Quantile(0.99)
	return p
}

// redRows scans service_red/service_edges rows in [from, to) from the
// resolution appropriate for step, calling fn for each.
func (e *Engine) redRows(ctx context.Context, table, where string, args []any, from, to time.Time, step time.Duration,
	fn func(ts int64, a, b string, calls, errs uint64, sk *sketch.Sketch),
) error {
	parts := e.s.Roll1m
	if step >= time.Hour {
		parts = e.s.Roll1h
	}
	colA, colB := "service", "operation"
	if table == "service_edges" {
		colA, colB = "parent", "child"
	}
	q := "SELECT ts, " + colA + ", " + colB + ", calls, errors, sketch FROM " + table + " WHERE ts >= ? AND ts < ?"
	if where != "" {
		q += " AND " + where
	}
	all := append([]any{from.Unix(), to.Unix()}, args...)
	for _, k := range parts.Keys(from, to) {
		err := withPartition(ctx, parts, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, q, all...)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var ts int64
				var a, b string
				var calls, errs uint64
				var blob []byte
				if err := rs.Scan(&ts, &a, &b, &calls, &errs, &blob); err != nil {
					return err
				}
				fn(ts, a, b, calls, errs, sketch.Decode(blob))
			}
			return rs.Err()
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// RED returns request rate, error rate and latency over time for a service
// (optionally one operation).
func (e *Engine) RED(ctx context.Context, service, operation string, from, to time.Time, step time.Duration) ([]REDPoint, error) {
	step = normalizeStep(from, to, step)
	where, args := "service = ?", []any{service}
	if operation != "" {
		where += " AND operation = ?"
		args = append(args, operation)
	}
	buckets := map[int64]*redAcc{}
	err := e.redRows(ctx, "service_red", where, args, from, to, step, func(ts int64, _, _ string, calls, errs uint64, sk *sketch.Sketch) {
		k := ts / int64(step.Seconds()) * int64(step.Seconds())
		a := buckets[k]
		if a == nil {
			a = &redAcc{sk: sketch.New()}
			buckets[k] = a
		}
		a.calls += calls
		a.errors += errs
		a.sk.Merge(sk)
	})
	if err != nil {
		return nil, err
	}
	out := make([]REDPoint, 0, len(buckets))
	now := time.Now()
	for k, a := range buckets {
		start := time.Unix(k, 0).UTC()
		secs := step.Seconds()
		// The newest bucket is still filling: divide by the time elapsed so far,
		// otherwise its rate looks like a sudden drop.
		if elapsed := now.Sub(start).Seconds(); elapsed > 0 && elapsed < secs {
			secs = elapsed
		}
		out = append(out, a.point(start, secs))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out, nil
}

func normalizeStep(from, to time.Time, step time.Duration) time.Duration {
	if step <= 0 {
		step = to.Sub(from) / 120
	}
	if min := to.Sub(from) / MaxPoints; step < min {
		step = min
	}
	if step < time.Minute {
		step = time.Minute
	}
	if step >= time.Hour {
		return step.Truncate(time.Hour)
	}
	return step.Truncate(time.Minute)
}

// ServiceSummary is a service with its totals over a window.
type ServiceSummary struct {
	Name       string    `json:"name"`
	Namespace  string    `json:"namespace,omitempty"`
	FirstSeen  time.Time `json:"first_seen"`
	LastSeen   time.Time `json:"last_seen"`
	Calls      uint64    `json:"calls"`
	Errors     uint64    `json:"errors"`
	Rate       float64   `json:"rate_per_sec"`
	ErrorRate  float64   `json:"error_rate"`
	P50        float64   `json:"p50_ms"`
	P95        float64   `json:"p95_ms"`
	P99        float64   `json:"p99_ms"`
	Operations []string  `json:"operations,omitempty"`
}

// Services lists known services with RED totals over [from, to).
func (e *Engine) Services(ctx context.Context, from, to time.Time) ([]ServiceSummary, error) {
	byName := map[string]*ServiceSummary{}
	var order []string
	for _, si := range e.s.ServiceList() {
		byName[si.Name] = &ServiceSummary{
			Name: si.Name, Namespace: si.Namespace,
			FirstSeen: time.Unix(0, si.First).UTC(), LastSeen: time.Unix(0, si.Last).UTC(),
		}
		order = append(order, si.Name)
	}

	accs := map[string]*redAcc{}
	ops := map[string]map[string]bool{}
	err := e.redRows(ctx, "service_red", "", nil, from, to, time.Minute, func(_ int64, svc, op string, calls, errs uint64, sk *sketch.Sketch) {
		a := accs[svc]
		if a == nil {
			a = &redAcc{sk: sketch.New()}
			accs[svc] = a
			ops[svc] = map[string]bool{}
		}
		a.calls += calls
		a.errors += errs
		a.sk.Merge(sk)
		ops[svc][op] = true
	})
	if err != nil {
		return nil, err
	}
	out := make([]ServiceSummary, 0, len(order))
	secs := to.Sub(from).Seconds()
	for _, name := range order {
		s := byName[name]
		if a := accs[name]; a != nil {
			p := a.point(time.Time{}, secs)
			s.Calls, s.Errors, s.Rate, s.ErrorRate, s.P50, s.P95, s.P99 = p.Calls, p.Errors, p.Rate, p.ErrorRate, p.P50, p.P95, p.P99
			for op := range ops[name] {
				s.Operations = append(s.Operations, op)
			}
			sort.Strings(s.Operations)
		}
		out = append(out, *s)
	}
	return out, nil
}

// Edge is a call relationship between two services over a window.
type Edge struct {
	Parent    string  `json:"parent"`
	Child     string  `json:"child"`
	Calls     uint64  `json:"calls"`
	Errors    uint64  `json:"errors"`
	Rate      float64 `json:"rate_per_sec"`
	ErrorRate float64 `json:"error_rate"`
	P50       float64 `json:"p50_ms"`
	P95       float64 `json:"p95_ms"`
	P99       float64 `json:"p99_ms"`
}

// Edges returns service-to-service call totals over [from, to).
func (e *Engine) Edges(ctx context.Context, from, to time.Time) ([]Edge, error) {
	type key struct{ p, c string }
	accs := map[key]*redAcc{}
	err := e.redRows(ctx, "service_edges", "", nil, from, to, time.Minute, func(_ int64, p, c string, calls, errs uint64, sk *sketch.Sketch) {
		k := key{p, c}
		a := accs[k]
		if a == nil {
			a = &redAcc{sk: sketch.New()}
			accs[k] = a
		}
		a.calls += calls
		a.errors += errs
		a.sk.Merge(sk)
	})
	if err != nil {
		return nil, err
	}
	out := make([]Edge, 0, len(accs))
	secs := to.Sub(from).Seconds()
	for k, a := range accs {
		p := a.point(time.Time{}, secs)
		out = append(out, Edge{Parent: k.p, Child: k.c, Calls: p.Calls, Errors: p.Errors, Rate: p.Rate, ErrorRate: p.ErrorRate, P50: p.P50, P95: p.P95, P99: p.P99})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Parent != out[j].Parent {
			return out[i].Parent < out[j].Parent
		}
		return out[i].Child < out[j].Child
	})
	return out, nil
}

// ErrorGroup is a log fingerprint with its count in a window.
type ErrorGroup struct {
	Fingerprint string    `json:"fingerprint"`
	Service     string    `json:"service"`
	Template    string    `json:"template"`
	Severity    int32     `json:"severity_number"`
	Count       int64     `json:"count"`
	FirstSeen   time.Time `json:"first_seen"`
	LastSeen    time.Time `json:"last_seen"`
}

// TopErrors returns the most frequent warning+ log signatures in [from, to),
// from the per-minute error_counts rollups (hourly ones for ranges over two days).
func (e *Engine) TopErrors(ctx context.Context, from, to time.Time, service string, limit int) ([]ErrorGroup, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	parts := e.s.Roll1m
	if to.Sub(from) > 48*time.Hour {
		parts = e.s.Roll1h
	}
	type key struct {
		fp  int64
		svc string
	}
	counts := map[key]*ErrorGroup{}
	where, args := "ts >= ? AND ts < ?", []any{from.Unix(), to.Unix()}
	if service != "" {
		where += " AND service = ?"
		args = append(args, service)
	}
	for _, k := range parts.Keys(from, to) {
		err := withPartition(ctx, parts, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, "SELECT fp, service, max(sev), sum(count), min(ts), max(ts) FROM error_counts WHERE "+where+" GROUP BY fp, service", args...)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var fp, n, first, last int64
				var svc string
				var sev int32
				if err := rs.Scan(&fp, &svc, &sev, &n, &first, &last); err != nil {
					return err
				}
				g := counts[key{fp, svc}]
				if g == nil {
					g = &ErrorGroup{Fingerprint: strconv.FormatInt(fp, 10), Service: svc, FirstSeen: time.Unix(first, 0).UTC()}
					counts[key{fp, svc}] = g
				}
				g.Count += n
				g.Severity = max(g.Severity, sev)
				if t := time.Unix(first, 0).UTC(); t.Before(g.FirstSeen) {
					g.FirstSeen = t
				}
				if t := time.Unix(last, 0).UTC(); t.After(g.LastSeen) {
					g.LastSeen = t
				}
			}
			return rs.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	out := make([]ErrorGroup, 0, len(counts))
	for _, g := range counts {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Fingerprint < out[j].Fingerprint
	})
	out = out[:min(len(out), limit)]
	for i := range out {
		_ = e.s.Meta.QueryRowContext(ctx, "SELECT template FROM log_fingerprints WHERE fp = ? AND service = ?", out[i].Fingerprint, out[i].Service).Scan(&out[i].Template)
	}
	return out, nil
}
