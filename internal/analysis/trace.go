// Package analysis computes explanations from raw telemetry: for traces,
// the critical path (the chain of work that determined how long the
// request took), each span's self time, and where errors originated as
// opposed to where they surfaced. The dashboard shows these, and incident
// root-cause analysis builds on them.
package analysis

import (
	"sort"
)

// Span is the minimal span shape the analysis needs. Times are unix nanos.
type Span struct {
	ID, Parent string
	Service    string
	Name       string
	Kind       string // server, client, producer, consumer, internal
	Start, End int64
	Error      bool
	Peer       string // remote name for client spans (db, external API)
}

// Segment is a stretch of the critical path attributed to one span.
type Segment struct {
	SpanID     string `json:"span_id"`
	Start, End int64  `json:"-"`
	// Offsets from the trace start, in milliseconds, for display.
	StartMs float64 `json:"start_ms"`
	EndMs   float64 `json:"end_ms"`
}

// Trace is the analysis of one trace.
type Trace struct {
	Start, End int64   `json:"-"`
	DurationMs float64 `json:"duration_ms"`
	// CriticalPath is ordered by time; consecutive segments may belong to the
	// same span (a parent's self time around a child's call).
	CriticalPath []Segment `json:"critical_path"`
	// CriticalMs is each span's total time on the critical path.
	CriticalMs map[string]float64 `json:"critical_ms"`
	// SelfMs is each span's duration not covered by its children.
	SelfMs map[string]float64 `json:"self_ms"`
	// ErrorOrigins are failing spans with no failing descendants: where an
	// error started rather than every span it propagated through.
	ErrorOrigins []string `json:"error_origins"`
	// Roots are spans without a parent in the trace (normally one; several
	// when parent spans were not received).
	Roots []string `json:"roots"`
	// Slowest is the span with the most self time (the "hot spot").
	Slowest string `json:"slowest,omitempty"`
}

type tree struct {
	byID     map[string]*Span
	children map[string][]*Span
	roots    []*Span
}

func buildTree(spans []Span) tree {
	t := tree{byID: make(map[string]*Span, len(spans)), children: map[string][]*Span{}}
	for i := range spans {
		t.byID[spans[i].ID] = &spans[i]
	}
	for i := range spans {
		s := &spans[i]
		if s.Parent != "" && s.Parent != s.ID && t.byID[s.Parent] != nil {
			t.children[s.Parent] = append(t.children[s.Parent], s)
		} else {
			t.roots = append(t.roots, s)
		}
	}
	sort.Slice(t.roots, func(i, j int) bool { return t.roots[i].Start < t.roots[j].Start })
	return t
}

// Analyze computes the critical path, self times and error origins.
func Analyze(spans []Span) Trace {
	out := Trace{CriticalMs: map[string]float64{}, SelfMs: map[string]float64{}, CriticalPath: []Segment{}, ErrorOrigins: []string{}, Roots: []string{}}
	if len(spans) == 0 {
		return out
	}
	// Copy: we normalise End < Start without touching the caller's data.
	cp := make([]Span, len(spans))
	copy(cp, spans)
	for i := range cp {
		if cp[i].End < cp[i].Start {
			cp[i].End = cp[i].Start
		}
	}
	t := buildTree(cp)
	out.Start, out.End = cp[0].Start, cp[0].End
	for _, s := range cp {
		out.Start, out.End = min(out.Start, s.Start), max(out.End, s.End)
	}
	out.DurationMs = ms(out.End - out.Start)
	for _, r := range t.roots {
		out.Roots = append(out.Roots, r.ID)
	}

	// Critical path from the root that finishes last (the request's end).
	root := t.roots[0]
	for _, r := range t.roots {
		if r.End > root.End {
			root = r
		}
	}
	var segs []Segment
	t.critical(root, root.Start, root.End, &segs, 0)
	sort.Slice(segs, func(i, j int) bool { return segs[i].Start < segs[j].Start })
	for i := range segs {
		segs[i].StartMs, segs[i].EndMs = ms(segs[i].Start-out.Start), ms(segs[i].End-out.Start)
		out.CriticalMs[segs[i].SpanID] += ms(segs[i].End - segs[i].Start)
	}
	out.CriticalPath = segs

	// Self time: duration minus the union of children's intervals (clamped).
	var slowest float64 = -1
	for i := range cp {
		s := &cp[i]
		self := s.End - s.Start - coveredBy(t.children[s.ID], s.Start, s.End)
		out.SelfMs[s.ID] = ms(self)
		if out.SelfMs[s.ID] > slowest {
			slowest, out.Slowest = out.SelfMs[s.ID], s.ID
		}
	}

	// Error origins: failing spans none of whose descendants fail.
	var failsBelow func(*Span) bool
	memo := map[string]bool{}
	failsBelow = func(s *Span) bool {
		if v, ok := memo[s.ID]; ok {
			return v
		}
		memo[s.ID] = false // cycle guard
		res := false
		for _, c := range t.children[s.ID] {
			if c.Error || failsBelow(c) {
				res = true
				break
			}
		}
		memo[s.ID] = res
		return res
	}
	for i := range cp {
		if cp[i].Error && !failsBelow(&cp[i]) {
			out.ErrorOrigins = append(out.ErrorOrigins, cp[i].ID)
		}
	}
	sort.Slice(out.ErrorOrigins, func(i, j int) bool {
		return t.byID[out.ErrorOrigins[i]].Start < t.byID[out.ErrorOrigins[j]].Start
	})
	return out
}

// critical walks backwards from end: the child finishing last (before the
// current point) is on the critical path; the gaps between children are the
// parent's own work. Children that outlive the parent (async work, clock
// skew) are clamped to the window.
func (t tree) critical(s *Span, start, end int64, out *[]Segment, depth int) {
	if depth > 200 || end <= start {
		return
	}
	cur := end
	used := map[string]bool{}
	for {
		var next *Span
		var nextEnd int64
		for _, c := range t.children[s.ID] {
			if used[c.ID] || c.Start >= cur || c.End <= start {
				continue
			}
			ce := min(c.End, cur)
			if next == nil || ce > nextEnd {
				next, nextEnd = c, ce
			}
		}
		if next == nil {
			break
		}
		used[next.ID] = true
		if nextEnd < cur {
			*out = append(*out, Segment{SpanID: s.ID, Start: nextEnd, End: cur})
		}
		cs := max(next.Start, start)
		t.critical(next, cs, nextEnd, out, depth+1)
		cur = cs
	}
	if cur > start {
		*out = append(*out, Segment{SpanID: s.ID, Start: start, End: cur})
	}
}

// coveredBy returns how much of [start, end) the spans cover (union).
func coveredBy(spans []*Span, start, end int64) int64 {
	type iv struct{ a, b int64 }
	ivs := make([]iv, 0, len(spans))
	for _, c := range spans {
		a, b := max(c.Start, start), min(c.End, end)
		if b > a {
			ivs = append(ivs, iv{a, b})
		}
	}
	sort.Slice(ivs, func(i, j int) bool { return ivs[i].a < ivs[j].a })
	var total, curA, curB int64
	first := true
	for _, v := range ivs {
		if first || v.a > curB {
			if !first {
				total += curB - curA
			}
			curA, curB, first = v.a, v.b, false
			continue
		}
		curB = max(curB, v.b)
	}
	if !first {
		total += curB - curA
	}
	return total
}

func ms(ns int64) float64 { return float64(ns) / 1e6 }
