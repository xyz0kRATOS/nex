package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"
)

// LogRow is one stored log record.
type LogRow struct {
	TS, Observed int64
	ResourceID   int64
	Service      string
	Sev          int32
	SevText      string
	Body         string
	FP           int64
	TraceID      []byte
	SpanID       []byte
	Attrs        string // JSON object, or ""
}

// SpanRow is one stored span.
type SpanRow struct {
	TraceID, SpanID, ParentSpanID []byte
	Service, Name                 string
	Kind                          int32
	Start, Dur                    int64
	Status                        int32
	StatusMsg                     string
	HTTPStatus                    int32
	Peer                          string
	ResourceID                    int64
	Attrs, Events                 string
}

// TraceRow is a per-batch trace summary merged into the traces table.
type TraceRow struct {
	TraceID     []byte
	Start, End  int64
	RootService string
	RootName    string
	Spans       int
	Errors      int
}

// PointRow is a numeric metric sample (ts in unix milliseconds).
type PointRow struct {
	SeriesID int64
	TS       int64
	Value    float64
}

// HistRow is a histogram sample (ts in unix milliseconds).
type HistRow struct {
	SeriesID int64
	TS       int64
	Count    int64
	Sum      float64
	Bounds   string // JSON array
	Counts   string // JSON array
}

// EventRow is a lifecycle or deploy event.
type EventRow struct {
	TS         int64
	Kind       string
	Service    string
	ResourceID int64
	Title      string
	Attrs      string
}

// Batch is a unit of work for the writer.
type Batch struct {
	Logs   []LogRow
	Spans  []SpanRow
	Traces []TraceRow
	Points []PointRow
	Hists  []HistRow
	Events []EventRow
}

func (b *Batch) rows() int {
	return len(b.Logs) + len(b.Spans) + len(b.Points) + len(b.Hists) + len(b.Events)
}

func (b *Batch) append(o *Batch) {
	b.Logs = append(b.Logs, o.Logs...)
	b.Spans = append(b.Spans, o.Spans...)
	b.Traces = append(b.Traces, o.Traces...)
	b.Points = append(b.Points, o.Points...)
	b.Hists = append(b.Hists, o.Hists...)
	b.Events = append(b.Events, o.Events...)
}

// ErrBusy means the writer queue is full; the client should retry.
var ErrBusy = errors.New("storage busy")

// Writer serializes all telemetry writes. It coalesces batches that arrive
// within FlushEvery into one transaction per partition, which is what makes
// SQLite fast enough on one vCPU.
type Writer struct {
	s   *Store
	log *slog.Logger
	in  chan *Batch

	FlushEvery time.Duration
	MaxRows    int
	// OnCommit, if set, is called with each committed batch (live tail).
	OnCommit func(*Batch)

	written  atomic.Int64
	failed   atomic.Int64
	lastDur  atomic.Int64
	maxDurNs atomic.Int64
}

// NewWriter creates a writer with a bounded queue.
func NewWriter(s *Store, log *slog.Logger) *Writer {
	return &Writer{s: s, log: log, in: make(chan *Batch, 256), FlushEvery: 200 * time.Millisecond, MaxRows: 20000}
}

// Submit queues b, waiting until ctx is done if the queue is full.
func (w *Writer) Submit(ctx context.Context, b *Batch) error {
	if b.rows() == 0 && len(b.Traces) == 0 {
		return nil
	}
	select {
	case w.in <- b:
		return nil
	case <-ctx.Done():
		return ErrBusy
	}
}

// QueueLen reports queued batches.
func (w *Writer) QueueLen() int { return len(w.in) }

// WriterStats is a snapshot of writer counters.
type WriterStats struct {
	RowsWritten   int64   `json:"rows_written"`
	FailedBatches int64   `json:"failed_batches"`
	QueuedBatches int     `json:"queued_batches"`
	LastCommitMs  float64 `json:"last_commit_ms"`
	MaxCommitMs   float64 `json:"max_commit_ms"`
}

// Stats returns writer counters.
func (w *Writer) Stats() WriterStats {
	return WriterStats{
		RowsWritten: w.written.Load(), FailedBatches: w.failed.Load(), QueuedBatches: len(w.in),
		LastCommitMs: float64(w.lastDur.Load()) / 1e6, MaxCommitMs: float64(w.maxDurNs.Load()) / 1e6,
	}
}

// Run writes until ctx is cancelled, then drains the queue.
func (w *Writer) Run(ctx context.Context) {
	for {
		var first *Batch
		select {
		case first = <-w.in:
		case <-ctx.Done():
			w.drain()
			return
		}
		acc := &Batch{}
		acc.append(first)
		timer := time.NewTimer(w.FlushEvery)
	collect:
		for acc.rows() < w.MaxRows {
			select {
			case b := <-w.in:
				acc.append(b)
			case <-timer.C:
				break collect
			case <-ctx.Done():
				break collect
			}
		}
		timer.Stop()
		w.commit(context.WithoutCancel(ctx), acc)
	}
}

func (w *Writer) drain() {
	acc := &Batch{}
	for {
		select {
		case b := <-w.in:
			acc.append(b)
		default:
			if acc.rows() > 0 || len(acc.Traces) > 0 {
				w.commit(context.Background(), acc)
			}
			return
		}
	}
}

func (w *Writer) commit(ctx context.Context, b *Batch) {
	start := time.Now()
	err := w.write(ctx, b)
	d := time.Since(start)
	w.lastDur.Store(int64(d))
	if int64(d) > w.maxDurNs.Load() {
		w.maxDurNs.Store(int64(d))
	}
	if err != nil {
		w.failed.Add(1)
		w.log.Error("storage write failed; batch lost", "rows", b.rows(), "err", err)
		return
	}
	w.written.Add(int64(b.rows()))
	if w.OnCommit != nil {
		w.OnCommit(b)
	}
}

// write splits b by partition and writes each part in one transaction.
func (w *Writer) write(ctx context.Context, b *Batch) error {
	s := w.s
	var errs []error

	logsBy := map[Key][]LogRow{}
	for _, r := range b.Logs {
		k := s.Logs.KeyFor(time.Unix(0, r.TS))
		logsBy[k] = append(logsBy[k], r)
	}
	for k, rows := range logsBy {
		errs = append(errs, inTx(ctx, s.Logs, k, func(tx *sql.Tx) error { return insertLogs(ctx, tx, rows) }))
	}

	spansBy := map[Key][]SpanRow{}
	for _, r := range b.Spans {
		k := s.Spans.KeyFor(time.Unix(0, r.Start))
		spansBy[k] = append(spansBy[k], r)
	}
	tracesBy := map[Key][]TraceRow{}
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

	pointsBy := map[Key][]PointRow{}
	for _, r := range b.Points {
		k := s.Metrics.KeyFor(time.UnixMilli(r.TS))
		pointsBy[k] = append(pointsBy[k], r)
	}
	histsBy := map[Key][]HistRow{}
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

func insertLogs(ctx context.Context, tx *sql.Tx, rows []LogRow) error {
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

func insertSpans(ctx context.Context, tx *sql.Tx, rows []SpanRow) error {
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

func upsertTraces(ctx context.Context, tx *sql.Tx, rows []TraceRow) error {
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

func insertPoints(ctx context.Context, tx *sql.Tx, rows []PointRow) error {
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

func insertHists(ctx context.Context, tx *sql.Tx, rows []HistRow) error {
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
func (s *Store) InsertEvents(ctx context.Context, rows []EventRow) error {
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
