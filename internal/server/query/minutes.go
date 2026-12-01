package query

import (
	"context"
	"database/sql"
	"time"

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
	err := e.redRows(ctx, "service_red", "", nil, from, to, time.Minute, func(ts int64, svc, _ string, calls, errs uint64, sk *sketch.Sketch) {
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
	for _, k := range e.s.Roll1m.Keys(from, to) {
		err := withPartition(ctx, e.s.Roll1m, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, "SELECT ts, service, fp, count FROM error_counts WHERE ts >= ? AND ts < ?", from.Unix(), to.Unix())
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var ts, fp, n int64
				var svc string
				if err := rs.Scan(&ts, &svc, &fp, &n); err != nil {
					return err
				}
				st := get(svc, ts/60*60)
				st.LogErrors += float64(n)
				if st.Fingerprints == nil {
					st.Fingerprints = map[int64]float64{}
				}
				st.Fingerprints[fp] += float64(n)
			}
			return rs.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
