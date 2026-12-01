package server

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/ingest"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

// jobs runs periodic maintenance.
type jobs struct {
	s   *store.Store
	in  *ingest.Ingester
	agg *ingest.Aggregator
	au  *auth.Auth
	ret config.RetentionConfig
	log *slog.Logger
}

// flushInterval is how often in-memory aggregates reach storage (tests shorten it).
var flushInterval = 15 * time.Second

func (j *jobs) run(ctx context.Context) {
	flush := time.NewTicker(flushInterval)
	defer flush.Stop()
	meta := time.NewTicker(30 * time.Second)
	defer meta.Stop()
	hourly := time.NewTicker(5 * time.Minute) // hourly rollups and retention check often, act when due
	defer hourly.Stop()

	j.maintenance(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-flush.C:
			j.flushAggregates(ctx, false)
		case <-meta.C:
			if err := j.s.FlushMeta(ctx); err != nil {
				j.log.Warn("flush metadata", "err", err)
			}
			if err := j.au.FlushUsage(ctx); err != nil {
				j.log.Warn("flush token usage", "err", err)
			}
		case <-hourly.C:
			j.maintenance(ctx)
		}
	}
}

func (j *jobs) flushAggregates(ctx context.Context, final bool) {
	if err := j.agg.Flush(ctx, final); err != nil {
		j.log.Warn("flush aggregates", "err", err)
	}
	if err := j.in.FlushFingerprints(ctx); err != nil {
		j.log.Warn("flush fingerprints", "err", err)
	}
}

// shutdown persists everything held in memory.
func (j *jobs) shutdown(ctx context.Context) {
	j.flushAggregates(ctx, true)
	_ = j.s.FlushMeta(ctx)
	_ = j.au.FlushUsage(ctx)
}

func (j *jobs) maintenance(ctx context.Context) {
	if err := j.rollupHours(ctx, time.Now()); err != nil {
		j.log.Warn("hourly rollup", "err", err)
	}
	j.retention(ctx, time.Now())
	if err := j.au.PruneSessions(ctx); err != nil {
		j.log.Warn("prune sessions", "err", err)
	}
}

// retention drops partitions past their retention and prunes metadata.
func (j *jobs) retention(ctx context.Context, now time.Time) {
	for _, p := range []struct {
		name string
		p    *store.Partitions
		keep config.Duration
	}{
		{"logs", j.s.Logs, j.ret.Logs},
		{"traces", j.s.Spans, j.ret.Traces},
		{"metrics_raw", j.s.Metrics, j.ret.MetricsRaw},
		{"metrics_1m", j.s.Roll1m, j.ret.Metrics1m},
		{"metrics_1h", j.s.Roll1h, j.ret.Metrics1h},
	} {
		dropped, err := p.p.Drop(now.Add(-p.keep.Std()))
		if err != nil {
			j.log.Warn("retention", "kind", p.name, "err", err)
		}
		for _, k := range dropped {
			j.log.Info("retention: dropped partition", "kind", p.name, "period", k.Start().Format("2006-01-02"))
		}
	}
	logCut := now.Add(-j.ret.Logs.Std()).UnixNano()
	evCut := now.Add(-max(j.ret.Logs.Std(), j.ret.Metrics1m.Std())).UnixNano()
	for _, q := range []struct {
		sql string
		arg int64
	}{
		{"DELETE FROM log_fingerprints WHERE last_seen < ?", logCut},
		{"DELETE FROM events WHERE ts < ?", evCut},
	} {
		if _, err := j.s.Meta.ExecContext(ctx, q.sql, q.arg); err != nil {
			j.log.Warn("retention: prune metadata", "err", err)
		}
	}
}

const rollupKey = "rollup1h_upto"

// rollupHours aggregates complete hours of 1-minute rollups into the 1-hour
// partitions. Progress is stored so restarts neither skip nor repeat hours.
func (j *jobs) rollupHours(ctx context.Context, now time.Time) error {
	v, err := j.s.KV(ctx, rollupKey)
	if err != nil {
		return err
	}
	var upto time.Time
	if v != "" {
		n, _ := strconv.ParseInt(v, 10, 64)
		upto = time.Unix(n, 0).UTC()
	} else if all := j.s.Roll1m.All(); len(all) > 0 {
		upto = all[0].Start()
	} else {
		return nil
	}
	// Leave 10 minutes for late minute flushes before closing an hour.
	last := now.Add(-10 * time.Minute).Truncate(time.Hour)
	for h := upto.Truncate(time.Hour); h.Before(last); h = h.Add(time.Hour) {
		if err := j.rollupHour(ctx, h); err != nil {
			return err
		}
		if err := j.s.SetKV(ctx, rollupKey, strconv.FormatInt(h.Add(time.Hour).Unix(), 10)); err != nil {
			return err
		}
	}
	return nil
}

func (j *jobs) rollupHour(ctx context.Context, h time.Time) error {
	from, to := h.Unix(), h.Add(time.Hour).Unix()
	src, err := j.s.Roll1m.Acquire(ctx, j.s.Roll1m.KeyFor(h), false)
	if err != nil || src == nil {
		return err // nothing recorded that day
	}
	defer src.Release()

	type metricAgg struct {
		min, max, sum, last float64
		count               int64
	}
	metrics := map[int64]*metricAgg{}
	rs, err := src.DB.QueryContext(ctx, `SELECT series_id, min, max, sum, count, last FROM metric_rollup WHERE ts >= ? AND ts < ? ORDER BY ts`, from, to)
	if err != nil {
		return err
	}
	for rs.Next() {
		var id, n int64
		var mn, mx, sm, last float64
		if err := rs.Scan(&id, &mn, &mx, &sm, &n, &last); err != nil {
			rs.Close()
			return err
		}
		a := metrics[id]
		if a == nil {
			metrics[id] = &metricAgg{mn, mx, sm, last, n}
			continue
		}
		a.min, a.max, a.sum, a.count, a.last = min(a.min, mn), max(a.max, mx), a.sum+sm, a.count+n, last
	}
	rs.Close()

	type redAgg struct {
		calls, errs uint64
		dur         float64
		sk          *sketch.Sketch
	}
	collect := func(table, a, b string) (map[[2]string]*redAgg, error) {
		out := map[[2]string]*redAgg{}
		rows, err := src.DB.QueryContext(ctx, "SELECT "+a+", "+b+", calls, errors, dur_sum, sketch FROM "+table+" WHERE ts >= ? AND ts < ?", from, to)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var x, y string
			var calls, errs uint64
			var dur float64
			var blob []byte
			if err := rows.Scan(&x, &y, &calls, &errs, &dur, &blob); err != nil {
				return nil, err
			}
			k := [2]string{x, y}
			r := out[k]
			if r == nil {
				r = &redAgg{sk: sketch.New()}
				out[k] = r
			}
			r.calls += calls
			r.errs += errs
			r.dur += dur
			r.sk.Merge(sketch.Decode(blob))
		}
		return out, rows.Err()
	}
	red, err := collect("service_red", "service", "operation")
	if err != nil {
		return err
	}
	edges, err := collect("service_edges", "parent", "child")
	if err != nil {
		return err
	}
	type errAgg struct {
		sev   int32
		count int64
	}
	errCounts := map[[2]string]*errAgg{}
	erows, err := src.DB.QueryContext(ctx, `SELECT service, fp, max(sev), sum(count) FROM error_counts WHERE ts >= ? AND ts < ? GROUP BY service, fp`, from, to)
	if err != nil {
		return err
	}
	for erows.Next() {
		var svc, fp string
		var a errAgg
		if err := erows.Scan(&svc, &fp, &a.sev, &a.count); err != nil {
			erows.Close()
			return err
		}
		errCounts[[2]string{svc, fp}] = &a
	}
	erows.Close()
	if len(metrics)+len(red)+len(edges)+len(errCounts) == 0 {
		return nil
	}

	dst, err := j.s.Roll1h.Acquire(ctx, j.s.Roll1h.KeyFor(h), true)
	if err != nil {
		return err
	}
	defer dst.Release()
	tx, err := dst.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	fail := func(err error) error { _ = tx.Rollback(); return err }
	for id, a := range metrics {
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO metric_rollup (series_id, ts, min, max, sum, count, last) VALUES (?,?,?,?,?,?,?)`,
			id, from, a.min, a.max, a.sum, a.count, a.last); err != nil {
			return fail(err)
		}
	}
	write := func(table, a, b string, m map[[2]string]*redAgg) error {
		for k, r := range m {
			enc, _ := r.sk.MarshalBinary()
			if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO "+table+" (ts, "+a+", "+b+", calls, errors, dur_sum, sketch) VALUES (?,?,?,?,?,?,?)",
				from, k[0], k[1], r.calls, r.errs, r.dur, enc); err != nil {
				return err
			}
		}
		return nil
	}
	if err := write("service_red", "service", "operation", red); err != nil {
		return fail(err)
	}
	if err := write("service_edges", "parent", "child", edges); err != nil {
		return fail(err)
	}
	for k, a := range errCounts {
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO error_counts (ts, service, fp, sev, count) VALUES (?,?,?,?,?)`,
			from, k[0], k[1], a.sev, a.count); err != nil {
			return fail(err)
		}
	}
	return tx.Commit()
}
