package query

import (
	"context"
	"database/sql"
	"sort"
	"strconv"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

// rollup1hUptoKey is the kv entry where the hourly rollup job records the
// end of the last hour it has built (see server/jobs.go).
const rollup1hUptoKey = "rollup1h_upto"

// SLOBucket holds good and total request counts for [Start, Start+Dur).
type SLOBucket struct {
	Start time.Time
	Dur   time.Duration
	Good  float64
	Total float64
}

// SLOCounts returns good and total request counts for a service (and
// optionally one operation) in [from, to), oldest first. With latencyMs > 0
// a request is good when it took at most latencyMs (estimated from the
// latency sketches, ±1%); otherwise good means "not an error".
//
// The last 24 hours come from 1-minute rollups (so short burn-rate windows
// are exact); older complete hours come from the much smaller 1-hour
// rollups when they have been built.
func (e *Engine) SLOCounts(ctx context.Context, service, operation string, latencyMs float64, from, to time.Time) ([]SLOBucket, error) {
	split := from
	if v, err := e.s.KV(ctx, rollup1hUptoKey); err == nil && v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			upto := time.Unix(n, 0)
			recent := to.Add(-24 * time.Hour).Truncate(time.Hour)
			split = upto
			if recent.Before(split) {
				split = recent
			}
			if split.Before(from) {
				split = from
			}
		}
	}
	var out []SLOBucket
	if split.After(from) {
		b, err := e.sloRows(ctx, e.s.Roll1h, time.Hour, service, operation, latencyMs, from, split)
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	b, err := e.sloRows(ctx, e.s.Roll1m, time.Minute, service, operation, latencyMs, split, to)
	if err != nil {
		return nil, err
	}
	return append(out, b...), nil
}

func (e *Engine) sloRows(ctx context.Context, parts *store.Partitions, dur time.Duration, service, operation string,
	latencyMs float64, from, to time.Time,
) ([]SLOBucket, error) {
	cols := "ts, calls, errors"
	if latencyMs > 0 {
		cols += ", sketch"
	}
	q := "SELECT " + cols + " FROM service_red WHERE service = ? AND ts >= ? AND ts < ?"
	args := []any{service, from.Unix(), to.Unix()}
	if operation != "" {
		q += " AND operation = ?"
		args = append(args, operation)
	}
	byTS := map[int64]*SLOBucket{}
	for _, k := range parts.Keys(from, to) {
		err := withPartition(ctx, parts, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, q, args...)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var ts int64
				var calls, errs uint64
				var blob []byte
				dst := []any{&ts, &calls, &errs}
				if latencyMs > 0 {
					dst = append(dst, &blob)
				}
				if err := rs.Scan(dst...); err != nil {
					return err
				}
				good := float64(calls - min(errs, calls))
				if latencyMs > 0 {
					good = float64(sketch.Decode(blob).CountAtMost(latencyMs))
				}
				b := byTS[ts]
				if b == nil {
					b = &SLOBucket{Start: time.Unix(ts, 0).UTC(), Dur: dur}
					byTS[ts] = b
				}
				b.Good += good
				b.Total += float64(calls)
			}
			return rs.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	out := make([]SLOBucket, 0, len(byTS))
	for _, b := range byTS {
		out = append(out, *b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	return out, nil
}
