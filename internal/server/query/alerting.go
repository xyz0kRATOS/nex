package query

import (
	"context"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

// CountLogs counts log records matching f in [from, to).
func (e *Engine) CountLogs(ctx context.Context, f Filter, from, to time.Time) (int64, error) {
	lf, err := e.logFilter(ctx, f)
	if err != nil {
		return 0, err
	}
	return e.s.CountLogs(ctx, lf, from, to)
}

// REDTotals returns each service's request totals and latency over
// [from, to) from the 1-minute rollups. With service set, only that service
// is returned, and it is present (with zero calls) even without traffic.
// operation optionally narrows to one operation.
func (e *Engine) REDTotals(ctx context.Context, service, operation string, from, to time.Time) (map[string]REDPoint, error) {
	var where redFilter
	if service != "" {
		where.a = &service
	}
	if operation != "" {
		where.b = &operation
	}
	accs := map[string]*redAcc{}
	if service != "" {
		accs[service] = &redAcc{sk: sketch.New()}
	}
	// One-minute rollups regardless of the window: the hour files are built
	// only once an hour, so recent data would be missing from them.
	err := e.redRows(ctx, store.REDServices, where, from, to, time.Minute,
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
