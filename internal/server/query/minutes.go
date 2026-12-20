package query

import (
	"context"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

// MinuteStats is one service's request and error-log totals for one minute.
type MinuteStats struct {
	Calls, Errors uint64
	P95           float64 // ms; 0 without requests
	LogErrors     float64 // warning+ log records
	Fingerprints  map[int64]float64
}

// ServiceMinutes returns per-service, per-minute request totals (from the
// 1-minute RED rollups) and warning+ log counts (from error_counts) for
// [from, to). It feeds anomaly detection.
func (e *Engine) ServiceMinutes(ctx context.Context, from, to time.Time) (map[string]map[int64]*MinuteStats, error) {
	out := map[string]map[int64]*MinuteStats{}
	get := func(svc string, ts int64) *MinuteStats {
		m := out[svc]
		if m == nil {
			m = map[int64]*MinuteStats{}
			out[svc] = m
		}
		st := m[ts]
		if st == nil {
			st = &MinuteStats{}
			m[ts] = st
		}
		return st
	}
	sketches := map[string]map[int64]*sketch.Sketch{}
	err := e.redRows(ctx, store.REDServices, redFilter{}, from, to, time.Minute, func(ts int64, svc, _ string, calls, errs uint64, sk *sketch.Sketch) {
		ts = ts / 60 * 60
		st := get(svc, ts)
		st.Calls += calls
		st.Errors += errs
		if sketches[svc] == nil {
			sketches[svc] = map[int64]*sketch.Sketch{}
		}
		if acc := sketches[svc][ts]; acc != nil {
			acc.Merge(sk)
		} else {
			sketches[svc][ts] = sk
		}
	})
	if err != nil {
		return nil, err
	}
	for svc, byTS := range sketches {
		for ts, sk := range byTS {
			if out[svc][ts].Calls > 0 {
				out[svc][ts].P95 = sk.Quantile(0.95)
			}
		}
	}
	err = e.s.ErrorCounts(ctx, store.ErrorCountQuery{Resolution: store.Res1m, From: from.Unix(), To: to.Unix()}, func(r store.ErrorCountRow) error {
		st := get(r.Service, r.TS/60*60)
		st.LogErrors += float64(r.Count)
		if st.Fingerprints == nil {
			st.Fingerprints = map[int64]float64{}
		}
		st.Fingerprints[r.FP] += float64(r.Count)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
