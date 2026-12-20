package query

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/xyz0kRATOS/nex/internal/sketch"
)

// CountLogs counts log records matching f in [from, to).
func (e *Engine) CountLogs(ctx context.Context, f Filter, from, to time.Time) (int64, error) {
	var resIDs []int64
	if len(f.Hosts)+len(f.Containers) > 0 {
		ids, err := e.ResourceIDs(ctx, f.Hosts, f.Containers)
		if err != nil || len(ids) == 0 {
			return 0, err
		}
		resIDs = ids
	}
	where := []string{"l.ts >= ?", "l.ts < ?"}
	args := []any{from.UnixNano(), to.UnixNano()}
	cw, ca := logConditions(f, resIDs)
	where, args = append(where, cw...), append(args, ca...)
	q := "SELECT count(*) FROM logs l WHERE " + strings.Join(where, " AND ")
	var total int64
	for _, k := range e.s.Logs.Keys(from, to) {
		err := withPartition(ctx, e.s.Logs, k, func(db *sql.DB) error {
			var n int64
			if err := db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
				return err
			}
			total += n
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}

// REDTotals returns each service's request totals and latency over
// [from, to) from the 1-minute rollups. With service set, only that service
// is returned, and it is present (with zero calls) even without traffic.
// operation optionally narrows to one operation.
func (e *Engine) REDTotals(ctx context.Context, service, operation string, from, to time.Time) (map[string]REDPoint, error) {
	var where []string
	var args []any
	if service != "" {
		where, args = append(where, "service = ?"), append(args, service)
	}
	if operation != "" {
		where, args = append(where, "operation = ?"), append(args, operation)
	}
	accs := map[string]*redAcc{}
	if service != "" {
		accs[service] = &redAcc{sk: sketch.New()}
	}
	// One-minute rollups regardless of the window: the hour files are built
	// only once an hour, so recent data would be missing from them.
	err := e.redRows(ctx, "service_red", strings.Join(where, " AND "), args, from, to, time.Minute,
		func(_ int64, svc, _ string, calls, errs uint64, sk *sketch.Sketch) {
			a := accs[svc]
			if a == nil {
				a = &redAcc{sk: sketch.New()}
				accs[svc] = a
			}
			a.calls += calls
			a.errors += errs
			a.sk.Merge(sk)
		})
	if err != nil {
		return nil, err
	}
	out := make(map[string]REDPoint, len(accs))
	secs := to.Sub(from).Seconds()
	for svc, a := range accs {
		out[svc] = a.point(from, secs)
	}
	return out, nil
}
