package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// SearchLogs implements store.LogReader. It walks the daily partitions newest
// first until the page is full. The cursor is "ts:rowid" of the last record
// returned (rowids are per partition, but records sharing a ts share a
// partition).
func (s *Store) SearchLogs(ctx context.Context, q store.LogSearch) (store.LogPage, error) {
	limit := q.Limit
	var curTS, curID int64
	if q.Cursor != "" {
		ts, id, ok := strings.Cut(q.Cursor, ":")
		var err1, err2 error
		curTS, err1 = strconv.ParseInt(ts, 10, 64)
		curID, err2 = strconv.ParseInt(id, 10, 64)
		if !ok || err1 != nil || err2 != nil {
			return store.LogPage{}, fmt.Errorf("invalid cursor")
		}
	}
	f := q.Filter
	if f.ResourceIDs != nil && len(f.ResourceIDs) == 0 {
		return store.LogPage{}, nil
	}

	to := q.To
	if curTS != 0 && time.Unix(0, curTS+1).Before(to) {
		to = time.Unix(0, curTS+1)
	}
	type raw struct {
		r  store.LogRow
		id int64
	}
	var rows []raw
	for _, k := range s.Logs.Keys(q.From, to) {
		if len(rows) >= limit+1 {
			break
		}
		where := []string{"l.ts >= ?", "l.ts < ?"}
		args := []any{q.From.UnixNano(), to.UnixNano()}
		if curTS != 0 {
			where = append(where, "(l.ts < ? OR (l.ts = ? AND l.id < ?))")
			args = append(args, curTS, curTS, curID)
		}
		w, a := logWhere(f)
		where, args = append(where, w...), append(args, a...)
		args = append(args, limit+1-len(rows))
		sqlText := `SELECT l.id, l.ts, l.observed, l.resource_id, l.service, l.sev, l.sev_text, l.body, l.fp, l.trace_id, l.span_id, l.attrs
			FROM logs l WHERE ` + strings.Join(where, " AND ") + ` ORDER BY l.ts DESC, l.id DESC LIMIT ?`

		err := withPartition(ctx, s.Logs, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, sqlText, args...)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var id int64
				var r store.LogRow
				var attrs sql.NullString
				if err := rs.Scan(&id, &r.TS, &r.Observed, &r.ResourceID, &r.Service, &r.Sev, &r.SevText, &r.Body, &r.FP,
					&r.TraceID, &r.SpanID, &attrs); err != nil {
					return err
				}
				r.Attrs = attrs.String
				rows = append(rows, raw{r, id})
			}
			return rs.Err()
		})
		if err != nil {
			return store.LogPage{}, err
		}
	}
	var page store.LogPage
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		page.Next = strconv.FormatInt(last.r.TS, 10) + ":" + strconv.FormatInt(last.id, 10)
	}
	page.Logs = make([]store.LogRow, len(rows))
	for i, r := range rows {
		page.Logs[i] = r.r
	}
	return page, nil
}

// CountLogs implements store.LogReader.
func (s *Store) CountLogs(ctx context.Context, f store.LogFilter, from, to time.Time) (int64, error) {
	if f.ResourceIDs != nil && len(f.ResourceIDs) == 0 {
		return 0, nil
	}
	where := []string{"l.ts >= ?", "l.ts < ?"}
	args := []any{from.UnixNano(), to.UnixNano()}
	cw, ca := logWhere(f)
	where, args = append(where, cw...), append(args, ca...)
	q := "SELECT count(*) FROM logs l WHERE " + strings.Join(where, " AND ")
	var total int64
	for _, k := range s.Logs.Keys(from, to) {
		err := withPartition(ctx, s.Logs, k, func(db *sql.DB) error {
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

// LogHistogram implements store.LogReader.
func (s *Store) LogHistogram(ctx context.Context, f store.LogFilter, from, to time.Time, step time.Duration) (map[int64]float64, error) {
	counts := map[int64]float64{}
	if f.ResourceIDs != nil && len(f.ResourceIDs) == 0 {
		return counts, nil
	}
	w, a := logWhere(f)
	where := append([]string{"l.ts >= ?", "l.ts < ?"}, w...)
	stepNs := step.Nanoseconds()
	args := append([]any{stepNs, from.UnixNano(), to.UnixNano()}, a...)
	sqlText := `SELECT l.ts / ? AS b, count(*) FROM logs l WHERE ` + strings.Join(where, " AND ") + ` GROUP BY b`
	for _, k := range s.Logs.Keys(from, to) {
		err := withPartition(ctx, s.Logs, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, sqlText, args...)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var b int64
				var n float64
				if err := rs.Scan(&b, &n); err != nil {
					return err
				}
				counts[b*int64(step.Seconds())] += n
			}
			return rs.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	return counts, nil
}

// logWhere builds the SQL conditions (on alias l) for a filter, except the
// time range.
func logWhere(f store.LogFilter) (where []string, args []any) {
	if expr, ok := ftsExpr(f.Words, f.NotWords); ok {
		where = append(where, "l.id IN (SELECT rowid FROM logs_fts WHERE logs_fts MATCH ?)")
		args = append(args, expr)
	} else {
		for _, w := range f.NotWords {
			where = append(where, `l.body NOT LIKE ? ESCAPE '\'`)
			args = append(args, "%"+globToLike(w)+"%")
		}
	}
	if len(f.Services) > 0 {
		where = append(where, "("+likeAny("l.service", f.Services, &args)+")")
	}
	if len(f.NotServices) > 0 {
		where = append(where, "NOT ("+likeAny("l.service", f.NotServices, &args)+")")
	}
	if f.MinSev > 0 {
		where = append(where, "l.sev >= ?")
		args = append(args, f.MinSev)
	}
	if f.MaxSev > 0 {
		where = append(where, "l.sev <= ?")
		args = append(args, f.MaxSev)
	}
	if f.TraceID != nil {
		where = append(where, "l.trace_id = ?")
		args = append(args, f.TraceID)
	}
	if f.SpanID != nil {
		where = append(where, "l.span_id = ?")
		args = append(args, f.SpanID)
	}
	if f.FP != 0 {
		// "fp <> 0" lets SQLite use the partial fingerprint index.
		where = append(where, "l.fp <> 0 AND l.fp = ?")
		args = append(args, f.FP)
	}
	if f.ResourceIDs != nil {
		where = append(where, "l.resource_id IN ("+placeholders(len(f.ResourceIDs))+")")
		for _, id := range f.ResourceIDs {
			args = append(args, id)
		}
	}
	for _, a := range f.Attrs {
		op := "="
		if a.Neg {
			op = "IS NOT"
		}
		where = append(where, "json_extract(l.attrs, ?) "+op+" ?")
		args = append(args, `$."`+strings.ReplaceAll(a.Key, `"`, ``)+`"`, a.Value)
	}
	return where, args
}

// ftsExpr returns an FTS5 MATCH expression for the positive words (each
// quoted so user input can't inject FTS syntax), plus NOT clauses when there
// is at least one positive word. ok is false when there are no positive words.
func ftsExpr(words, notWords []string) (expr string, ok bool) {
	if len(words) == 0 {
		return "", false
	}
	q := func(w string) string { return `"` + strings.ReplaceAll(w, `"`, `""`) + `"` }
	parts := make([]string, len(words))
	for i, w := range words {
		parts[i] = q(w)
	}
	expr = strings.Join(parts, " AND ")
	for _, w := range notWords {
		expr += " NOT " + q(w)
	}
	return expr, true
}

// FingerprintTemplate implements store.LogReader.
func (s *Store) FingerprintTemplate(ctx context.Context, fp int64, service string) (string, error) {
	var t string
	err := s.Meta.QueryRowContext(ctx, "SELECT template FROM log_fingerprints WHERE fp = ? AND service = ?", fp, service).Scan(&t)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return t, err
}

// UpsertFingerprints implements store.TelemetryWriter.
func (s *Store) UpsertFingerprints(ctx context.Context, rows []store.FingerprintRow) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := s.Meta.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx, `INSERT INTO log_fingerprints (fp, service, template, sev, first_seen, last_seen, count)
			VALUES (?,?,?,?,?,?,?)
			ON CONFLICT(fp, service) DO UPDATE SET sev = max(sev, excluded.sev),
			first_seen = min(first_seen, excluded.first_seen), last_seen = max(last_seen, excluded.last_seen),
			count = count + excluded.count`,
			r.FP, r.Service, r.Template, r.Sev, r.First, r.Last, r.Count); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// PruneFingerprints implements store.Maintenance.
func (s *Store) PruneFingerprints(ctx context.Context, before int64) error {
	_, err := s.Meta.ExecContext(ctx, "DELETE FROM log_fingerprints WHERE last_seen < ?", before)
	return err
}

// ------------------------------------------------------------- helpers ---

func likeAny(col string, patterns []string, args *[]any) string {
	parts := make([]string, len(patterns))
	for i, p := range patterns {
		if strings.Contains(p, "*") {
			parts[i] = col + ` LIKE ? ESCAPE '\'`
			*args = append(*args, globToLike(p))
		} else {
			parts[i] = col + " = ?"
			*args = append(*args, p)
		}
	}
	return strings.Join(parts, " OR ")
}

// globToLike converts a * glob to a SQL LIKE pattern (escape char \).
func globToLike(p string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`, `*`, `%`)
	return r.Replace(p)
}

func placeholders(n int) string {
	if n <= 0 {
		return "NULL"
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// withPartition runs fn against an existing partition (no-op if absent).
func withPartition(ctx context.Context, p *Partitions, k Key, fn func(*sql.DB) error) error {
	h, err := p.Acquire(ctx, k, false)
	if err != nil || h == nil {
		return err
	}
	defer h.Release()
	return fn(h.DB)
}

// idArgs converts ids to query arguments.
func idArgs(ids []int64) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

// chunks splits ids for IN (...) lists.
func chunks(ids []any, n int) [][]any {
	var out [][]any
	for len(ids) > 0 {
		c := ids[:min(len(ids), n)]
		ids = ids[len(c):]
		out = append(out, c)
	}
	return out
}
