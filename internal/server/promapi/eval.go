package promapi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
)

// sample is one stored value. min and max equal v for raw points; for a
// rollup row they are the bucket's extremes (used by min/max_over_time).
type sample struct {
	t           int64 // unix ms
	v, min, max float64
}

// rawSeries is a selected series with its samples in time order.
type rawSeries struct {
	lbls    labels
	samples []sample
}

// selectParams describes one selector's data needs.
type selectParams struct {
	matchers []*matcher
	from, to int64 // unix ms, inclusive
	step     int64 // query step, ms (0 for instant queries)
	rng      int64 // range of a range selector, ms (0 for instant selectors)
	// maxSeries and maxSamples are what's left of the query's budget.
	maxSeries, maxSamples int
}

// querier loads series for selectors. The nex store implements it; tests
// use an in-memory one.
type querier interface {
	selectSeries(ctx context.Context, p selectParams) ([]*rawSeries, error)
}

// stepSeries is an instant-vector series evaluated at every query step.
type stepSeries struct {
	lbls labels
	vals []float64
	has  []bool
}

type (
	scalarVal []float64
	vectorVal []*stepSeries
	matrixVal []*rawSeries
)

// errLimit is a resource limit hit while evaluating; reported as execution error.
type errLimit struct{ msg string }

func (e *errLimit) Error() string { return e.msg }

// evaluator evaluates an expression at n steps from start.
type evaluator struct {
	ctx              context.Context
	q                querier
	start, end, step int64 // ms
	n                int
	lookback         int64
	maxSeries        int
	maxSamples       int
	series, samples  int
}

const defaultLookback = 5 * 60 * 1000

func (ev *evaluator) ts(i int) int64 { return ev.start + int64(i)*ev.step }

func (ev *evaluator) newSeries(l labels) (*stepSeries, error) {
	ev.samples += ev.n
	if ev.samples > ev.maxSamples {
		return nil, &errLimit{fmt.Sprintf("query processing would load too many samples into memory (limit %d); narrow the selector or use a larger step", ev.maxSamples)}
	}
	return &stepSeries{lbls: l, vals: make([]float64, ev.n), has: make([]bool, ev.n)}, nil
}

func (ev *evaluator) eval(e expr) (any, error) {
	if err := ev.ctx.Err(); err != nil {
		return nil, err
	}
	switch x := e.(type) {
	case numberLit:
		out := make(scalarVal, ev.n)
		for i := range out {
			out[i] = x.val
		}
		return out, nil
	case stringLit:
		return x.val, nil
	case *parenExpr:
		return ev.eval(x.expr)
	case *unaryExpr:
		v, err := ev.eval(x.expr)
		if err != nil {
			return nil, err
		}
		switch v := v.(type) {
		case scalarVal:
			for i := range v {
				v[i] = -v[i]
			}
			return v, nil
		case vectorVal:
			for _, s := range v {
				s.lbls = s.lbls.drop(nameLabel)
				for i := range s.vals {
					s.vals[i] = -s.vals[i]
				}
			}
			return mergeSameLabels(v)
		}
	case *vectorSelector:
		return ev.evalSelector(x)
	case *matrixSelector:
		return ev.loadMatrix(x)
	case *call:
		return ev.evalCall(x)
	case *aggregateExpr:
		return ev.evalAggregate(x)
	case *binaryExpr:
		return ev.evalBinary(x)
	}
	return nil, fmt.Errorf("cannot evaluate %T", e)
}

func (ev *evaluator) load(vs *vectorSelector, from, to, rng int64) ([]*rawSeries, error) {
	ss, err := ev.q.selectSeries(ev.ctx, selectParams{
		matchers: vs.matchers, from: from, to: to, step: ev.step, rng: rng,
		maxSeries: ev.maxSeries - ev.series, maxSamples: ev.maxSamples - ev.samples,
	})
	if err != nil {
		return nil, err
	}
	ev.series += len(ss)
	if ev.series > ev.maxSeries {
		return nil, &errLimit{fmt.Sprintf("query selects too many series (limit %d); add label matchers", ev.maxSeries)}
	}
	for _, s := range ss {
		ev.samples += len(s.samples)
	}
	if ev.samples > ev.maxSamples {
		return nil, &errLimit{fmt.Sprintf("query processing would load too many samples into memory (limit %d); narrow the selector or use a larger step", ev.maxSamples)}
	}
	return ss, nil
}

func (ev *evaluator) evalSelector(vs *vectorSelector) (vectorVal, error) {
	from := ev.start - vs.offset - ev.lookback + 1
	to := ev.end - vs.offset
	raw, err := ev.load(vs, from, to, 0)
	if err != nil {
		return nil, err
	}
	out := make(vectorVal, 0, len(raw))
	for _, r := range raw {
		s, err := ev.newSeries(r.lbls)
		if err != nil {
			return nil, err
		}
		j := 0
		found := false
		for i := 0; i < ev.n; i++ {
			t := ev.ts(i) - vs.offset
			for j < len(r.samples) && r.samples[j].t <= t {
				j++
			}
			if j > 0 && r.samples[j-1].t > t-ev.lookback {
				s.vals[i], s.has[i], found = r.samples[j-1].v, true, true
			}
		}
		if found {
			out = append(out, s)
		}
	}
	return out, nil
}

func (ev *evaluator) loadMatrix(m *matrixSelector) (matrixVal, error) {
	from := ev.start - m.vs.offset - m.rng + 1
	to := ev.end - m.vs.offset
	raw, err := ev.load(m.vs, from, to, m.rng)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func (ev *evaluator) scalarArg(e expr) (scalarVal, error) {
	v, err := ev.eval(e)
	if err != nil {
		return nil, err
	}
	s, ok := v.(scalarVal)
	if !ok {
		return nil, fmt.Errorf("expected scalar")
	}
	return s, nil
}

func (ev *evaluator) vectorArg(e expr) (vectorVal, error) {
	v, err := ev.eval(e)
	if err != nil {
		return nil, err
	}
	s, ok := v.(vectorVal)
	if !ok {
		return nil, fmt.Errorf("expected instant vector")
	}
	return s, nil
}

func (ev *evaluator) evalCall(c *call) (any, error) {
	fn := c.fn
	switch fn.name {
	case "time":
		out := make(scalarVal, ev.n)
		for i := range out {
			out[i] = float64(ev.ts(i)) / 1000
		}
		return out, nil
	case "vector":
		sc, err := ev.scalarArg(c.args[0])
		if err != nil {
			return nil, err
		}
		s, err := ev.newSeries(labels{})
		if err != nil {
			return nil, err
		}
		copy(s.vals, sc)
		for i := range s.has {
			s.has[i] = true
		}
		return vectorVal{s}, nil
	case "scalar":
		v, err := ev.vectorArg(c.args[0])
		if err != nil {
			return nil, err
		}
		out := make(scalarVal, ev.n)
		for i := range out {
			n := 0
			for _, s := range v {
				if s.has[i] {
					n++
					out[i] = s.vals[i]
				}
			}
			if n != 1 {
				out[i] = math.NaN()
			}
		}
		return out, nil
	case "histogram_quantile":
		return ev.histogramQuantile(c)
	}
	if fn.rangeFn != nil {
		ms, ok := c.args[0].(*matrixSelector)
		if !ok {
			return nil, fmt.Errorf("%s() needs a range selector such as x[5m] (subqueries are not supported)", fn.name)
		}
		raw, err := ev.loadMatrix(ms)
		if err != nil {
			return nil, err
		}
		out := make(vectorVal, 0, len(raw))
		for _, r := range raw {
			l := r.lbls
			if !fn.keepName {
				l = l.drop(nameLabel)
			}
			s, err := ev.newSeries(l)
			if err != nil {
				return nil, err
			}
			lo, hi := 0, 0
			found := false
			for i := 0; i < ev.n; i++ {
				end := ev.ts(i) - ms.vs.offset
				start := end - ms.rng
				for hi < len(r.samples) && r.samples[hi].t <= end {
					hi++
				}
				for lo < hi && r.samples[lo].t <= start {
					lo++
				}
				if v, ok := fn.rangeFn(r.samples[lo:hi], start, end); ok {
					s.vals[i], s.has[i], found = v, true, true
				}
			}
			if found {
				out = append(out, s)
			}
		}
		return mergeSameLabels(out)
	}
	// math function over a vector with scalar parameters
	v, err := ev.vectorArg(c.args[0])
	if err != nil {
		return nil, err
	}
	params := make([]scalarVal, 0, len(c.args)-1)
	for _, a := range c.args[1:] {
		p, err := ev.scalarArg(a)
		if err != nil {
			return nil, err
		}
		params = append(params, p)
	}
	ps := make([]float64, len(params))
	for _, s := range v {
		s.lbls = s.lbls.drop(nameLabel)
		for i := range s.vals {
			if !s.has[i] {
				continue
			}
			for k, p := range params {
				ps[k] = p[i]
			}
			s.vals[i] = fn.mathFn(s.vals[i], ps)
		}
	}
	return mergeSameLabels(v)
}

// mergeSameLabels fails when dropping the metric name made two series
// identical at the same step, as Prometheus does.
func mergeSameLabels(v vectorVal) (vectorVal, error) {
	seen := make(map[string]*stepSeries, len(v))
	out := v[:0]
	for _, s := range v {
		k := s.lbls.key()
		prev, ok := seen[k]
		if !ok {
			seen[k] = s
			out = append(out, s)
			continue
		}
		for i := range s.has {
			if s.has[i] {
				if prev.has[i] {
					return nil, &errLimit{"vector cannot contain metrics with the same labelset"}
				}
				prev.vals[i], prev.has[i] = s.vals[i], true
			}
		}
	}
	return out, nil
}

func (ev *evaluator) histogramQuantile(c *call) (vectorVal, error) {
	qs, err := ev.scalarArg(c.args[0])
	if err != nil {
		return nil, err
	}
	v, err := ev.vectorArg(c.args[1])
	if err != nil {
		return nil, err
	}
	type grp struct {
		lbls    labels
		members []*stepSeries
		les     []float64
	}
	groups := map[string]*grp{}
	var order []string
	for _, s := range v {
		leS := s.lbls.get("le")
		if leS == "" {
			continue
		}
		le, err := strconv.ParseFloat(leS, 64)
		if err != nil {
			continue
		}
		l := s.lbls.drop("le", nameLabel)
		k := l.key()
		g := groups[k]
		if g == nil {
			g = &grp{lbls: l}
			groups[k] = g
			order = append(order, k)
		}
		g.members = append(g.members, s)
		g.les = append(g.les, le)
	}
	out := make(vectorVal, 0, len(groups))
	var bs []bucket
	for _, k := range order {
		g := groups[k]
		s, err := ev.newSeries(g.lbls)
		if err != nil {
			return nil, err
		}
		found := false
		for i := 0; i < ev.n; i++ {
			bs = bs[:0]
			for j, m := range g.members {
				if m.has[i] {
					bs = append(bs, bucket{g.les[j], m.vals[i]})
				}
			}
			if len(bs) == 0 {
				continue
			}
			s.vals[i], s.has[i], found = bucketQuantile(qs[i], bs), true, true
		}
		if found {
			out = append(out, s)
		}
	}
	return out, nil
}

// ------------------------------------------------------------ aggregation ---

func (ev *evaluator) evalAggregate(a *aggregateExpr) (vectorVal, error) {
	var param scalarVal
	if a.param != nil {
		p, err := ev.scalarArg(a.param)
		if err != nil {
			return nil, err
		}
		param = p
	}
	in, err := ev.vectorArg(a.expr)
	if err != nil {
		return nil, err
	}
	type grp struct {
		lbls    labels
		members []*stepSeries
	}
	groups := map[string]*grp{}
	var order []string
	for _, s := range in {
		var l labels
		switch {
		case a.without:
			l = s.lbls.drop(append([]string{nameLabel}, a.grouping...)...)
		default:
			l = s.lbls.keep(a.grouping...)
		}
		k := l.key()
		g := groups[k]
		if g == nil {
			g = &grp{lbls: l}
			groups[k] = g
			order = append(order, k)
		}
		g.members = append(g.members, s)
	}

	if a.op == "topk" || a.op == "bottomk" {
		return ev.topk(a.op == "topk", param, in, func(yield func([]*stepSeries)) {
			for _, k := range order {
				yield(groups[k].members)
			}
		})
	}

	out := make(vectorVal, 0, len(groups))
	vals := make([]float64, 0, 16)
	for _, k := range order {
		g := groups[k]
		s, err := ev.newSeries(g.lbls)
		if err != nil {
			return nil, err
		}
		found := false
		for i := 0; i < ev.n; i++ {
			vals = vals[:0]
			for _, m := range g.members {
				if m.has[i] {
					vals = append(vals, m.vals[i])
				}
			}
			if len(vals) == 0 {
				continue
			}
			var p float64
			if param != nil {
				p = param[i]
			}
			s.vals[i], s.has[i], found = aggregate(a.op, vals, p), true, true
		}
		if found {
			out = append(out, s)
		}
	}
	return out, nil
}

func aggregate(op string, vals []float64, param float64) float64 {
	switch op {
	case "sum":
		s := 0.0
		for _, v := range vals {
			s += v
		}
		return s
	case "avg":
		s := 0.0
		for _, v := range vals {
			s += v
		}
		return s / float64(len(vals))
	case "count":
		return float64(len(vals))
	case "group":
		return 1
	case "min":
		m := vals[0]
		for _, v := range vals[1:] {
			if v < m || math.IsNaN(m) {
				m = v
			}
		}
		return m
	case "max":
		m := vals[0]
		for _, v := range vals[1:] {
			if v > m || math.IsNaN(m) {
				m = v
			}
		}
		return m
	case "stddev", "stdvar":
		mean := aggregate("avg", vals, 0)
		sq := 0.0
		for _, v := range vals {
			sq += (v - mean) * (v - mean)
		}
		variance := sq / float64(len(vals))
		if op == "stddev" {
			return math.Sqrt(variance)
		}
		return variance
	case "quantile":
		return quantile(param, vals)
	}
	return math.NaN()
}

// quantile is Prometheus's quantile aggregation (linear interpolation).
func quantile(q float64, vals []float64) float64 {
	switch {
	case math.IsNaN(q):
		return math.NaN()
	case q < 0:
		return math.Inf(-1)
	case q > 1:
		return math.Inf(1)
	}
	vs := append([]float64(nil), vals...)
	sort.Float64s(vs)
	rank := q * float64(len(vs)-1)
	lo := math.Max(0, math.Floor(rank))
	hi := math.Min(float64(len(vs)-1), lo+1)
	w := rank - lo
	return vs[int(lo)]*(1-w) + vs[int(hi)]*w
}

func (ev *evaluator) topk(top bool, k scalarVal, in vectorVal, groups func(func([]*stepSeries))) (vectorVal, error) {
	outBy := map[*stepSeries]*stepSeries{}
	var order []*stepSeries
	idx := make([]int, 0, 16)
	var err error
	groups(func(members []*stepSeries) {
		if err != nil {
			return
		}
		for i := 0; i < ev.n; i++ {
			n := int(k[i])
			if n < 1 {
				continue
			}
			idx = idx[:0]
			for j, m := range members {
				if m.has[i] {
					idx = append(idx, j)
				}
			}
			sort.SliceStable(idx, func(a, b int) bool {
				va, vb := members[idx[a]].vals[i], members[idx[b]].vals[i]
				if math.IsNaN(va) {
					return false
				}
				if math.IsNaN(vb) {
					return true
				}
				if top {
					return va > vb
				}
				return va < vb
			})
			for _, j := range idx[:min(n, len(idx))] {
				m := members[j]
				o := outBy[m]
				if o == nil {
					o, err = ev.newSeries(m.lbls)
					if err != nil {
						return
					}
					outBy[m] = o
					order = append(order, m)
				}
				o.vals[i], o.has[i] = m.vals[i], true
			}
		}
	})
	if err != nil {
		return nil, err
	}
	out := make(vectorVal, 0, len(order))
	for _, m := range order {
		out = append(out, outBy[m])
	}
	return out, nil
}

// ------------------------------------------------------------ binary ops ---

func (ev *evaluator) evalBinary(b *binaryExpr) (any, error) {
	op := string(b.op)
	lv, err := ev.eval(b.lhs)
	if err != nil {
		return nil, err
	}
	rv, err := ev.eval(b.rhs)
	if err != nil {
		return nil, err
	}
	ls, lScalar := lv.(scalarVal)
	rs, rScalar := rv.(scalarVal)
	switch {
	case lScalar && rScalar:
		out := make(scalarVal, ev.n)
		for i := range out {
			v, keep := binop(op, ls[i], rs[i])
			if isComparison(op) {
				v = boolVal(keep)
			}
			out[i] = v
		}
		return out, nil
	case lScalar || rScalar:
		var vec vectorVal
		var sc scalarVal
		if lScalar {
			vec, sc = rv.(vectorVal), ls
		} else {
			vec, sc = lv.(vectorVal), rs
		}
		out := vec[:0]
		for _, s := range vec {
			if !isComparison(op) || b.returnBool {
				s.lbls = s.lbls.drop(nameLabel)
			}
			found := false
			for i := range s.vals {
				if !s.has[i] {
					continue
				}
				l, r := s.vals[i], sc[i]
				if lScalar {
					l, r = r, l
				}
				v, keep := binop(op, l, r)
				switch {
				case b.returnBool:
					v, keep = boolVal(keep), true
				case isComparison(op):
					v = s.vals[i] // keep the vector's value even when it is on the right
				}
				s.vals[i], s.has[i] = v, keep
				found = found || keep
			}
			if found {
				out = append(out, s)
			}
		}
		return mergeSameLabels(out)
	}
	lvec, rvec := lv.(vectorVal), rv.(vectorVal)
	if isSetOp(op) {
		return ev.setOp(op, b.matching, lvec, rvec), nil
	}
	return ev.vectorBinop(b, lvec, rvec)
}

func boolVal(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// binop applies op; keep is the comparison result (always true for arithmetic).
func binop(op string, l, r float64) (float64, bool) {
	switch op {
	case "+":
		return l + r, true
	case "-":
		return l - r, true
	case "*":
		return l * r, true
	case "/":
		return l / r, true
	case "%":
		return math.Mod(l, r), true
	case "^":
		return math.Pow(l, r), true
	case "==":
		return l, l == r
	case "!=":
		return l, l != r
	case "<":
		return l, l < r
	case ">":
		return l, l > r
	case "<=":
		return l, l <= r
	case ">=":
		return l, l >= r
	}
	return math.NaN(), false
}

func signature(l labels, m *vectorMatching) string {
	if m == nil {
		return l.drop(nameLabel).key()
	}
	if m.on {
		return l.keep(m.labels...).key()
	}
	return l.drop(append([]string{nameLabel}, m.labels...)...).key()
}

func (ev *evaluator) vectorBinop(b *binaryExpr, lvec, rvec vectorVal) (vectorVal, error) {
	op := string(b.op)
	rsig := make([]string, len(rvec))
	bySig := map[string][]int{}
	for j, s := range rvec {
		rsig[j] = signature(s.lbls, b.matching)
		bySig[rsig[j]] = append(bySig[rsig[j]], j)
	}
	results := map[string]*stepSeries{}
	var order []string
	for _, ls := range lvec {
		sig := signature(ls.lbls, b.matching)
		cands := bySig[sig]
		if len(cands) == 0 {
			continue
		}
		rl := ls.lbls
		if !isComparison(op) || b.returnBool {
			rl = rl.drop(nameLabel)
		}
		if b.matching != nil {
			if b.matching.on {
				rl = rl.keep(b.matching.labels...)
			} else {
				rl = rl.drop(b.matching.labels...)
			}
		}
		rk := rl.key()
		for i := 0; i < ev.n; i++ {
			if !ls.has[i] {
				continue
			}
			var rs *stepSeries
			for _, j := range cands {
				if rvec[j].has[i] {
					if rs != nil {
						return nil, &errLimit{"found duplicate series for the match group on the right hand-side of the operation; many-to-many matching is not supported"}
					}
					rs = rvec[j]
				}
			}
			if rs == nil {
				continue
			}
			v, keep := binop(op, ls.vals[i], rs.vals[i])
			if b.returnBool {
				v, keep = boolVal(keep), true
			}
			if !keep {
				continue
			}
			out := results[rk]
			if out == nil {
				var err error
				if out, err = ev.newSeries(rl); err != nil {
					return nil, err
				}
				results[rk] = out
				order = append(order, rk)
			} else if out.has[i] {
				return nil, &errLimit{"multiple matches for labels: many-to-one matching is not supported (group_left/group_right)"}
			}
			out.vals[i], out.has[i] = v, true
		}
	}
	out := make(vectorVal, 0, len(order))
	for _, k := range order {
		out = append(out, results[k])
	}
	return out, nil
}

func (ev *evaluator) setOp(op string, m *vectorMatching, lvec, rvec vectorVal) vectorVal {
	sigsAt := func(vec vectorVal, i int) map[string]bool {
		out := map[string]bool{}
		for _, s := range vec {
			if s.has[i] {
				out[signature(s.lbls, m)] = true
			}
		}
		return out
	}
	lsig := make([]string, len(lvec))
	for j, s := range lvec {
		lsig[j] = signature(s.lbls, m)
	}
	rsig := make([]string, len(rvec))
	for j, s := range rvec {
		rsig[j] = signature(s.lbls, m)
	}
	switch op {
	case "and", "unless":
		for i := 0; i < ev.n; i++ {
			present := sigsAt(rvec, i)
			for j, s := range lvec {
				if s.has[i] && present[lsig[j]] != (op == "and") {
					s.has[i] = false
				}
			}
		}
		return nonEmpty(lvec)
	default: // or
		for i := 0; i < ev.n; i++ {
			present := sigsAt(lvec, i)
			for j, s := range rvec {
				if s.has[i] && present[rsig[j]] {
					s.has[i] = false
				}
			}
		}
		return nonEmpty(append(lvec, rvec...))
	}
}

func nonEmpty(v vectorVal) vectorVal {
	out := v[:0]
	for _, s := range v {
		for _, h := range s.has {
			if h {
				out = append(out, s)
				break
			}
		}
	}
	return out
}

// isLimit reports whether err is a resource limit or a matching error
// (reported as "execution" errors rather than internal ones).
func isLimit(err error) bool {
	var l *errLimit
	return errors.As(err, &l)
}
