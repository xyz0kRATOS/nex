package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

func (s *Store) rollupParts(res store.Resolution) *Partitions {
	if res == store.Res1h {
		return s.Roll1h
	}
	return s.Roll1m
}

func redTable(t store.REDTable) (table, colA, colB string) {
	if t == store.REDEdges {
		return "service_edges", "parent", "child"
	}
	return "service_red", "service", "operation"
}

// rollupsBy groups rollup rows by the partition holding their timestamp.
func rollupsBy(p *Partitions, r *store.Rollups) map[Key]*store.Rollups {
	by := map[Key]*store.Rollups{}
	get := func(ts int64) *store.Rollups {
		k := p.KeyFor(time.Unix(ts, 0))
		w := by[k]
		if w == nil {
			w = &store.Rollups{}
			by[k] = w
		}
		return w
	}
	for _, c := range r.RED {
		w := get(c.TS)
		w.RED = append(w.RED, c)
	}
	for _, c := range r.Edges {
		w := get(c.TS)
		w.Edges = append(w.Edges, c)
	}
	for _, c := range r.Metrics {
		w := get(c.TS)
		w.Metrics = append(w.Metrics, c)
	}
	for _, c := range r.Errors {
		w := get(c.TS)
		w.Errors = append(w.Errors, c)
	}
	return by
}

// MergeRollups implements store.TelemetryWriter: one transaction per
// 1-minute partition; a failing partition doesn't stop the others.
func (s *Store) MergeRollups(ctx context.Context, r *store.Rollups) error {
	var errs []error
	for k, w := range rollupsBy(s.Roll1m, r) {
		h, err := s.Roll1m.Acquire(ctx, k, true)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		err = withTx(ctx, h.DB, func(tx *sql.Tx) error {
			for _, c := range w.RED {
				if err := mergeRED(ctx, tx, store.REDServices, c); err != nil {
					return err
				}
			}
			for _, c := range w.Edges {
				if err := mergeRED(ctx, tx, store.REDEdges, c); err != nil {
					return err
				}
			}
			for _, c := range w.Metrics {
				if _, err := tx.ExecContext(ctx, `INSERT INTO metric_rollup (series_id, ts, min, max, sum, count, last) VALUES (?,?,?,?,?,?,?)
					ON CONFLICT(series_id, ts) DO UPDATE SET min = min(min, excluded.min), max = max(max, excluded.max),
					sum = sum + excluded.sum, count = count + excluded.count, last = excluded.last`,
					c.SeriesID, c.TS, c.Min, c.Max, c.Sum, c.Count, c.Last); err != nil {
					return err
				}
			}
			for _, c := range w.Errors {
				if _, err := tx.ExecContext(ctx, `INSERT INTO error_counts (ts, service, fp, sev, count) VALUES (?,?,?,?,?)
					ON CONFLICT(service, fp, ts) DO UPDATE SET count = count + excluded.count, sev = max(sev, excluded.sev)`,
					c.TS, c.Service, c.FP, c.Sev, c.Count); err != nil {
					return err
				}
			}
			return nil
		})
		h.Release()
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// mergeRED adds c into its row of service_red or service_edges.
func mergeRED(ctx context.Context, tx *sql.Tx, t store.REDTable, c store.REDCell) error {
	table, colA, colB := redTable(t)
	var calls, errs uint64
	var durSum float64
	var blob []byte
	err := tx.QueryRowContext(ctx, "SELECT calls, errors, dur_sum, sketch FROM "+table+" WHERE "+colA+" = ? AND "+colB+" = ? AND ts = ?", c.A, c.B, c.TS).
		Scan(&calls, &errs, &durSum, &blob)
	sk := c.Sketch
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	default:
		prev := sketch.Decode(blob)
		prev.Merge(sk)
		sk = prev
		c.Calls, c.Errors, c.DurSum = c.Calls+calls, c.Errors+errs, c.DurSum+durSum
	}
	enc, _ := sk.MarshalBinary()
	_, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO "+table+" (ts, "+colA+", "+colB+", calls, errors, dur_sum, sketch) VALUES (?,?,?,?,?,?,?)",
		c.TS, c.A, c.B, c.Calls, c.Errors, c.DurSum, enc)
	return err
}

// PutRollups implements store.TelemetryWriter: one transaction per partition.
func (s *Store) PutRollups(ctx context.Context, res store.Resolution, r *store.Rollups) error {
	parts := s.rollupParts(res)
	var errs []error
	for k, w := range rollupsBy(parts, r) {
		errs = append(errs, inTx(ctx, parts, k, func(tx *sql.Tx) error {
			for _, c := range w.Metrics {
				if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO metric_rollup (series_id, ts, min, max, sum, count, last) VALUES (?,?,?,?,?,?,?)`,
					c.SeriesID, c.TS, c.Min, c.Max, c.Sum, c.Count, c.Last); err != nil {
					return err
				}
			}
			put := func(t store.REDTable, cells []store.REDCell) error {
				table, colA, colB := redTable(t)
				for _, c := range cells {
					enc, _ := c.Sketch.MarshalBinary()
					if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO "+table+" (ts, "+colA+", "+colB+", calls, errors, dur_sum, sketch) VALUES (?,?,?,?,?,?,?)",
						c.TS, c.A, c.B, c.Calls, c.Errors, c.DurSum, enc); err != nil {
						return err
					}
				}
				return nil
			}
			if err := put(store.REDServices, w.RED); err != nil {
				return err
			}
			if err := put(store.REDEdges, w.Edges); err != nil {
				return err
			}
			for _, c := range w.Errors {
				if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO error_counts (ts, service, fp, sev, count) VALUES (?,?,?,?,?)`,
					c.TS, c.Service, c.FP, c.Sev, c.Count); err != nil {
					return err
				}
			}
			return nil
		}))
	}
	return errors.Join(errs...)
}

func withTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ScanRED implements store.RollupReader.
func (s *Store) ScanRED(ctx context.Context, q store.REDQuery, fn func(store.REDRow) error) error {
	parts := s.rollupParts(q.Resolution)
	table, colA, colB := redTable(q.Table)
	sk := "NULL"
	if q.WithSketch {
		sk = "sketch"
	}
	stmt := "SELECT ts, " + colA + ", " + colB + ", calls, errors, dur_sum, " + sk + " FROM " + table + " WHERE ts >= ? AND ts < ?"
	args := []any{q.From, q.To}
	if q.A != nil {
		stmt += " AND " + colA + " = ?"
		args = append(args, *q.A)
	}
	if q.B != nil {
		stmt += " AND " + colB + " = ?"
		args = append(args, *q.B)
	}
	if q.Ordered {
		stmt += " ORDER BY ts"
	}
	for _, k := range parts.Keys(time.Unix(q.From, 0), time.Unix(q.To, 0)) {
		err := withPartition(ctx, parts, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, stmt, args...)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var r store.REDRow
				if err := rs.Scan(&r.TS, &r.A, &r.B, &r.Calls, &r.Errors, &r.DurSum, &r.Sketch); err != nil {
					return err
				}
				if err := fn(r); err != nil {
					return err
				}
			}
			return rs.Err()
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// REDPairs implements store.RollupReader.
func (s *Store) REDPairs(ctx context.Context, q store.REDQuery) ([][2]string, error) {
	parts := s.rollupParts(q.Resolution)
	table, colA, colB := redTable(q.Table)
	stmt := "SELECT DISTINCT " + colA + ", " + colB + " FROM " + table + " WHERE ts >= ? AND ts < ?"
	args := []any{q.From, q.To}
	if q.A != nil {
		stmt += " AND " + colA + " = ?"
		args = append(args, *q.A)
	}
	if q.B != nil {
		stmt += " AND " + colB + " = ?"
		args = append(args, *q.B)
	}
	seen := map[[2]string]bool{}
	var out [][2]string
	for _, k := range parts.Keys(time.Unix(q.From, 0), time.Unix(q.To, 0)) {
		err := withPartition(ctx, parts, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, stmt, args...)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var pr [2]string
				if err := rs.Scan(&pr[0], &pr[1]); err != nil {
					return err
				}
				if !seen[pr] {
					seen[pr] = true
					out = append(out, pr)
				}
			}
			return rs.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return out, nil
}

// ScanMetricRollups implements store.RollupReader.
func (s *Store) ScanMetricRollups(ctx context.Context, q store.MetricRollupQuery, fn func(store.MetricRollupRow) error) error {
	parts := s.rollupParts(q.Resolution)
	order := ""
	if q.Ordered {
		order = " ORDER BY ts"
	}
	ids := idArgs(q.SeriesIDs)
	idChunks := chunks(ids, idChunk)
	if q.AllSeries {
		idChunks = [][]any{nil}
	}
	for _, k := range parts.Keys(time.Unix(q.From, 0), time.Unix(q.To, 0)) {
		for _, chunk := range idChunks {
			cond := "series_id IN (" + placeholders(len(chunk)) + ") AND "
			if q.AllSeries {
				cond = ""
			}
			stmt := "SELECT series_id, ts, min, max, sum, last, count FROM metric_rollup WHERE " + cond + "ts >= ? AND ts < ?" + order
			args := append(append(make([]any, 0, len(chunk)+2), chunk...), q.From, q.To)
			err := withPartition(ctx, parts, k, func(db *sql.DB) error {
				rs, err := db.QueryContext(ctx, stmt, args...)
				if err != nil {
					return err
				}
				defer rs.Close()
				for rs.Next() {
					var r store.MetricRollupRow
					if err := rs.Scan(&r.SeriesID, &r.TS, &r.Min, &r.Max, &r.Sum, &r.Last, &r.Count); err != nil {
						return err
					}
					if err := fn(r); err != nil {
						return err
					}
				}
				return rs.Err()
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// ErrorCounts implements store.RollupReader.
func (s *Store) ErrorCounts(ctx context.Context, q store.ErrorCountQuery, fn func(store.ErrorCountRow) error) error {
	parts := s.rollupParts(q.Resolution)
	where, args := "ts >= ? AND ts < ?", []any{q.From, q.To}
	if q.Service != "" {
		where += " AND service = ?"
		args = append(args, q.Service)
	}
	stmt := "SELECT ts, ts, service, fp, sev, count FROM error_counts WHERE " + where
	if q.Totals {
		stmt = "SELECT min(ts), max(ts), service, fp, max(sev), sum(count) FROM error_counts WHERE " + where + " GROUP BY fp, service"
	}
	for _, k := range parts.Keys(time.Unix(q.From, 0), time.Unix(q.To, 0)) {
		err := withPartition(ctx, parts, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, stmt, args...)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var r store.ErrorCountRow
				if err := rs.Scan(&r.TS, &r.LastTS, &r.Service, &r.FP, &r.Sev, &r.Count); err != nil {
					return err
				}
				if err := fn(r); err != nil {
					return err
				}
			}
			return rs.Err()
		})
		if err != nil {
			return err
		}
	}
	return nil
}
