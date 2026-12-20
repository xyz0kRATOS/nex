package sqlite

import (
	"context"
	"database/sql"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// SearchTraces implements store.TraceReader.
func (s *Store) SearchTraces(ctx context.Context, q store.TraceQuery) ([]store.TraceRow, error) {
	limit := q.Limit
	merged := map[string]*store.TraceRow{}
	var order []string
	orderBy := "t.start DESC"
	if q.SortByDuration {
		orderBy = "(t.end - t.start) DESC"
	}
	for _, k := range s.Spans.Keys(q.From, q.To) {
		// Newest-first can stop early; slowest-first needs every partition's top N.
		if len(order) >= limit && !q.SortByDuration {
			break
		}
		where := []string{"t.start >= ?", "t.start < ?"}
		args := []any{q.From.UnixNano(), q.To.UnixNano()}
		if q.RootService != "" {
			where = append(where, "t.root_service = ?")
			args = append(args, q.RootService)
		}
		if q.Name != "" {
			where = append(where, `t.root_name LIKE ? ESCAPE '\'`)
			args = append(args, globToLike(q.Name))
		}
		if q.MinDuration > 0 {
			where = append(where, "(t.end - t.start) >= ?")
			args = append(args, q.MinDuration.Nanoseconds())
		}
		if q.ErrorsOnly {
			where = append(where, "t.errors > 0")
		}
		if q.Service != "" {
			where = append(where, "t.trace_id IN (SELECT trace_id FROM spans WHERE service = ? AND start >= ? AND start < ?)")
			args = append(args, q.Service, q.From.UnixNano(), q.To.UnixNano())
		}
		args = append(args, limit)
		err := withPartition(ctx, s.Spans, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, `SELECT t.trace_id, t.start, t.end, t.root_service, t.root_name, t.spans, t.errors
				FROM traces t WHERE `+strings.Join(where, " AND ")+` ORDER BY `+orderBy+` LIMIT ?`, args...)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var t store.TraceRow
				if err := rs.Scan(&t.TraceID, &t.Start, &t.End, &t.RootService, &t.RootName, &t.Spans, &t.Errors); err != nil {
					return err
				}
				key := string(t.TraceID)
				if m, ok := merged[key]; ok { // trace crossing midnight
					m.Spans += t.Spans
					m.Errors += t.Errors
					continue
				}
				merged[key] = &t
				order = append(order, key)
			}
			return rs.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	out := make([]store.TraceRow, 0, len(order))
	for _, k := range order {
		out = append(out, *merged[k])
	}
	if q.SortByDuration {
		sort.Slice(out, func(i, j int) bool { return out[i].End-out[i].Start > out[j].End-out[j].Start })
	}
	return out[:min(len(out), limit)], nil
}

// TraceSpans implements store.TraceReader.
func (s *Store) TraceSpans(ctx context.Context, traceID []byte) ([]store.SpanRow, error) {
	var spans []store.SpanRow
	for _, k := range s.Spans.All() {
		err := withPartition(ctx, s.Spans, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, `SELECT span_id, parent_span_id, service, name, kind, start, dur, status, status_msg,
				http_status, peer, attrs, events, resource_id FROM spans WHERE trace_id = ?`, traceID)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				sp := store.SpanRow{TraceID: traceID}
				var attrs, events sql.NullString
				if err := rs.Scan(&sp.SpanID, &sp.ParentSpanID, &sp.Service, &sp.Name, &sp.Kind, &sp.Start, &sp.Dur, &sp.Status, &sp.StatusMsg,
					&sp.HTTPStatus, &sp.Peer, &attrs, &events, &sp.ResourceID); err != nil {
					return err
				}
				sp.Attrs, sp.Events = attrs.String, events.String
				spans = append(spans, sp)
			}
			return rs.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	return spans, nil
}

// FailingTraceIDs implements store.TraceReader.
func (s *Store) FailingTraceIDs(ctx context.Context, service string, from, to time.Time, max int) ([][]byte, error) {
	var ids [][]byte
	seen := map[string]bool{}
	for _, k := range s.Spans.Keys(from, to) {
		if len(ids) >= max {
			break
		}
		err := withPartition(ctx, s.Spans, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, `SELECT trace_id FROM spans
				WHERE service = ? AND start >= ? AND start < ? AND (status = 2 OR (http_status >= 500 AND kind IN (2, 3)))
				ORDER BY start DESC LIMIT ?`, service, from.UnixNano(), to.UnixNano(), max*3)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() && len(ids) < max {
				var id []byte
				if err := rs.Scan(&id); err != nil {
					return err
				}
				if !seen[string(id)] {
					seen[string(id)] = true
					ids = append(ids, id)
				}
			}
			return rs.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// jsonAttr is the SQL expression for a span attribute ("" when absent).
func jsonAttr(col, key string) (expr string, arg any) {
	return "coalesce(json_extract(" + col + ", ?), '')", `$."` + strings.ReplaceAll(key, `"`, ``) + `"`
}

// SpanAttrCounts implements store.TraceReader.
func (s *Store) SpanAttrCounts(ctx context.Context, q store.SpanQuery, fn func(values []string, n int64)) error {
	if len(q.Keys) == 0 {
		return nil
	}
	cols := make([]string, len(q.Keys))
	groups := make([]string, len(q.Keys))
	var args []any
	for i, k := range q.Keys {
		var a any
		cols[i], a = jsonAttr("attrs", k)
		args = append(args, a)
		groups[i] = strconv.Itoa(i + 1)
	}
	args = append(args, q.Service, q.Kind, q.From.UnixNano(), q.To.UnixNano())
	stmt := "SELECT " + strings.Join(cols, ", ") + ", count(*) FROM spans WHERE service = ? AND kind = ? AND start >= ? AND start < ? GROUP BY " + strings.Join(groups, ", ")
	for _, k := range s.Spans.Keys(q.From, q.To) {
		err := withPartition(ctx, s.Spans, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, stmt, args...)
			if err != nil {
				return err
			}
			defer rs.Close()
			vals := make([]string, len(q.Keys))
			dst := make([]any, len(q.Keys)+1)
			for i := range vals {
				dst[i] = &vals[i]
			}
			var n int64
			dst[len(vals)] = &n
			for rs.Next() {
				if err := rs.Scan(dst...); err != nil {
					return err
				}
				fn(vals, n)
			}
			return rs.Err()
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// SlowestSpans implements store.TraceReader: the q.Limit slowest of each
// partition.
func (s *Store) SlowestSpans(ctx context.Context, q store.SpanQuery) ([]store.SlowSpan, error) {
	attr, attrArg := jsonAttr("s.attrs", q.AttrKey)
	stmt := `SELECT s.trace_id, s.name, s.start, s.dur, ` + attr + `,
		EXISTS (SELECT 1 FROM spans b WHERE b.trace_id = s.trace_id AND b.service <> s.service)
		FROM spans s WHERE s.service = ? AND s.kind = ? AND s.start >= ? AND s.start < ? ORDER BY s.dur DESC LIMIT ?`
	var out []store.SlowSpan
	for _, k := range s.Spans.Keys(q.From, q.To) {
		err := withPartition(ctx, s.Spans, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, stmt, attrArg, q.Service, q.Kind, q.From.UnixNano(), q.To.UnixNano(), q.Limit)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var sp store.SlowSpan
				if err := rs.Scan(&sp.TraceID, &sp.Name, &sp.Start, &sp.Dur, &sp.Attr, &sp.Linked); err != nil {
					return err
				}
				out = append(out, sp)
			}
			return rs.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
