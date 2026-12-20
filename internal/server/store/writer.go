package store

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// Writer serializes all telemetry writes. It coalesces batches that arrive
// within FlushEvery into one call to the backend's Write (for SQLite, one
// transaction per partition), which is what makes small machines fast
// enough. It is the only goroutine that writes telemetry rows.
type Writer struct {
	dst BatchWriter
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

// NewWriter creates a writer with a bounded queue in front of dst.
func NewWriter(dst BatchWriter, log *slog.Logger) *Writer {
	return &Writer{dst: dst, log: log, in: make(chan *Batch, 256), FlushEvery: 200 * time.Millisecond, MaxRows: 20000}
}

// Submit queues b, waiting until ctx is done if the queue is full.
func (w *Writer) Submit(ctx context.Context, b *Batch) error {
	if b.empty() {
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
		for acc.Rows() < w.MaxRows {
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
			if !acc.empty() {
				w.commit(context.Background(), acc)
			}
			return
		}
	}
}

func (w *Writer) commit(ctx context.Context, b *Batch) {
	start := time.Now()
	err := w.dst.Write(ctx, b)
	d := time.Since(start)
	w.lastDur.Store(int64(d))
	if int64(d) > w.maxDurNs.Load() {
		w.maxDurNs.Store(int64(d))
	}
	if err != nil {
		w.failed.Add(1)
		w.log.Error("storage write failed; batch lost", "rows", b.Rows(), "err", err)
		return
	}
	w.written.Add(int64(b.Rows()))
	if w.OnCommit != nil {
		w.OnCommit(b)
	}
}
