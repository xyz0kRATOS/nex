package query

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// MaxLogCountRange bounds a log count query: counting scans matching raw
// records, so long ranges belong in a log-based metric instead.
const MaxLogCountRange = 7 * 24 * time.Hour

// LogCount counts records matching f in [from, to), in buckets of step
// (normalised like RED steps). Points are [unix seconds, count], with empty
// buckets included as 0 so charts show quiet periods.
func (e *Engine) LogCount(ctx context.Context, f Filter, from, to time.Time, step time.Duration) ([][2]float64, float64, error) {
	if to.Sub(from) > MaxLogCountRange {
		return nil, 0, fmt.Errorf("log counts cover at most %s; define a log-based metric for longer ranges", MaxLogCountRange)
	}
	step = normalizeStep(from, to, step)
	lf, err := e.logFilter(ctx, f)
	if err != nil {
		return nil, 0, err
	}
	if lf.ResourceIDs != nil && len(lf.ResourceIDs) == 0 {
		return emptyBuckets(from, to, step, nil), step.Seconds(), nil
	}
	counts, err := e.s.LogHistogram(ctx, lf, from, to, step)
	if err != nil {
		return nil, 0, err
	}
	return emptyBuckets(from, to, step, counts), step.Seconds(), nil
}

// emptyBuckets returns every bucket start in [from, to) with its count.
func emptyBuckets(from, to time.Time, step time.Duration, counts map[int64]float64) [][2]float64 {
	s := int64(step.Seconds())
	out := [][2]float64{}
	for t := from.Unix() / s * s; t < to.Unix(); t += s {
		out = append(out, [2]float64{float64(t), counts[t]})
		delete(counts, t)
	}
	// Anything left (shouldn't happen) is still reported.
	for t, n := range counts {
		out = append(out, [2]float64{float64(t), n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}
