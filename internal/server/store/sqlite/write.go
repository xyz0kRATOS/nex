package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// Write implements store.BatchWriter: it splits b by partition and writes
// each part in one transaction.
func (s *Store) Write(ctx context.Context, b *store.Batch) error {
	var errs []error

	logsBy := map[Key][]store.LogRow{}
	for _, r := range b.Logs {
		k := s.Logs.KeyFor(time.Unix(0, r.TS))
		logsBy[k] = append(logsBy[k], r)
	}
	for k, rows := range logsBy {
		errs = append(errs, inTx(ctx, s.Logs, k, func(tx *sql.Tx) error { return insertLogs(ctx, tx, rows) }))
	}

	spansBy := map[Key][]store.SpanRow{}
	for _, r := range b.Spans {
		k := s.Spans.KeyFor(time.Unix(0, r.Start))
		spansBy[k] = append(spansBy[k], r)
	}
	tracesBy := map[Key][]store.TraceRow{}
	for _, r := range b.Traces {
		k := s.Spans.KeyFor(time.Unix(0, r.Start))
		tracesBy[k] = append(tracesBy[k], r)
	}
	for k := range union(spansBy, tracesBy) {
		sp, tr := spansBy[k], tracesBy[k]
		errs = append(errs, inTx(ctx, s.Spans, k, func(tx *sql.Tx) error {
			if err := insertSpans(ctx, tx, sp); err != nil {
				return err
			}
			return upsertTraces(ctx, tx, tr)
		}))
	}

	pointsBy := map[Key][]store.PointRow{}
	for _, r := range b.Points {
		k := s.Metrics.KeyFor(time.UnixMilli(r.TS))
		pointsBy[k] = append(pointsBy[k], r)
	}
	histsBy := map[Key][]store.HistRow{}
	for _, r := range b.Hists {
		k := s.Metrics.KeyFor(time.UnixMilli(r.TS))
		histsBy[k] = append(histsBy[k], r)
	}
	for k := range union(pointsBy, histsBy) {
		pts, hs := pointsBy[k], histsBy[k]
		errs = append(errs, inTx(ctx, s.Metrics, k, func(tx *sql.Tx) error {
			if err := insertPoints(ctx, tx, pts); err != nil {
				return err
			}
			return insertHists(ctx, tx, hs)
		}))
	}

	if len(b.Events) > 0 {
		errs = append(errs, s.InsertEvents(ctx, b.Events))
	}
	return errors.Join(errs...)
}

func union[A, B any](a map[Key]A, b map[Key]B) map[Key]bool {
	out := map[Key]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

func inTx(ctx context.Context, p *Partitions, k Key, fn func(*sql.Tx) error) error {
	h, err := p.Acquire(ctx, k, true)
	if err != nil {
		return err
	}
	defer h.Release()
	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("%s: %w", p.prefix, err)
	}
	return tx.Commit()
}

func nullBytes(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func insertLogs(ctx context.Context, tx *sql.Tx, rows []store.LogRow) error {
	if len(rows) == 0 {
		return nil
	}
	ins, err := tx.PrepareContext(ctx, `INSERT INTO logs
		(ts, observed, resource_id, service, sev, sev_text, body, fp, trace_id, span_id, attrs)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	fts, err := tx.PrepareContext(ctx, `INSERT INTO logs_fts(rowid, body) VALUES (?, ?)`)
	if err != nil {
		return err
	}
	defer fts.Close()
	for _, r := range rows {
		res, err := ins.ExecContext(ctx, r.TS, r.Observed, r.ResourceID, r.Service, r.Sev, r.SevText, r.Body, r.FP,
			nullBytes(r.TraceID), nullBytes(r.SpanID), nullStr(r.Attrs))
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := fts.ExecContext(ctx, id, r.Body); err != nil {
			return err
		}
	}
	return nil
}

func insertSpans(ctx context.Context, tx *sql.Tx, rows []store.SpanRow) error {
	if len(rows) == 0 {
		return nil
	}
	st, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO spans
		(trace_id, span_id, parent_span_id, service, name, kind, start, dur, status, status_msg, http_status, peer, resource_id, attrs, events)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, r := range rows {
		if _, err := st.ExecContext(ctx, r.TraceID, r.SpanID, nullBytes(r.ParentSpanID), r.Service, r.Name, r.Kind,
			r.Start, r.Dur, r.Status, r.StatusMsg, r.HTTPStatus, r.Peer, r.ResourceID, nullStr(r.Attrs), nullStr(r.Events)); err != nil {
			return err
		}
	}
	return nil
}

func upsertTraces(ctx context.Context, tx *sql.Tx, rows []store.TraceRow) error {
	if len(rows) == 0 {
		return nil
	}
	st, err := tx.PrepareContext(ctx, `INSERT INTO traces (trace_id, start, end, root_service, root_name, spans, errors)
		VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(trace_id) DO UPDATE SET
			start = min(start, excluded.start), end = max(end, excluded.end),
			root_service = CASE WHEN excluded.root_service <> '' THEN excluded.root_service ELSE root_service END,
			root_name    = CASE WHEN excluded.root_service <> '' THEN excluded.root_name ELSE root_name END,
			spans = spans + excluded.spans, errors = errors + excluded.errors`)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, r := range rows {
		if _, err := st.ExecContext(ctx, r.TraceID, r.Start, r.End, r.RootService, r.RootName, r.Spans, r.Errors); err != nil {
			return err
		}
	}
	return nil
}

func insertPoints(ctx context.Context, tx *sql.Tx, rows []store.PointRow) error {
	if len(rows) == 0 {
		return nil
	}
	st, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO points (series_id, ts, value) VALUES (?,?,?)`)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, r := range rows {
		if _, err := st.ExecContext(ctx, r.SeriesID, r.TS, r.Value); err != nil {
			return err
		}
	}
	return nil
}

func insertHists(ctx context.Context, tx *sql.Tx, rows []store.HistRow) error {
	if len(rows) == 0 {
		return nil
	}
	st, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO hist_points (series_id, ts, count, sum, bounds, counts) VALUES (?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, r := range rows {
		if _, err := st.ExecContext(ctx, r.SeriesID, r.TS, r.Count, r.Sum, r.Bounds, r.Counts); err != nil {
			return err
		}
	}
	return nil
}

// InsertEvents stores events in meta.db.
func (s *Store) InsertEvents(ctx context.Context, rows []store.EventRow) error {
	tx, err := s.Meta.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx, `INSERT INTO events (ts, kind, service, resource_id, title, attrs) VALUES (?,?,?,?,?,?)`,
			r.TS, r.Kind, r.Service, r.ResourceID, r.Title, nullStr(r.Attrs)); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}
