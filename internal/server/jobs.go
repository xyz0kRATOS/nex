package server

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/audit"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/backup"
	"github.com/xyz0kRATOS/nex/internal/server/ingest"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

// jobs runs periodic maintenance.
type jobs struct {
	s   store.TelemetryStore
	in  *ingest.Ingester
	agg *ingest.Aggregator
	au  *auth.Auth
	ret config.RetentionConfig
	log *slog.Logger
	// audit, when set, is pruned to auditKeep (server.audit.retention).
	audit     *audit.Log
	auditKeep time.Duration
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

// retention drops data past its retention and prunes metadata.
func (j *jobs) retention(ctx context.Context, now time.Time) {
	for _, p := range []struct {
		name string
		kind store.Kind
		keep config.Duration
	}{
		{"logs", store.KindLogs, j.ret.Logs},
		{"traces", store.KindSpans, j.ret.Traces},
		{"metrics_raw", store.KindPoints, j.ret.MetricsRaw},
		{"metrics_1m", store.KindRollup1m, j.ret.Metrics1m},
		{"metrics_1h", store.KindRollup1h, j.ret.Metrics1h},
	} {
		dropped, err := j.s.DropExpired(ctx, p.kind, now.Add(-p.keep.Std()))
		if err != nil {
			j.log.Warn("retention", "kind", p.name, "err", err)
		}
		for _, start := range dropped {
			j.log.Info("retention: dropped partition", "kind", p.name, "period", start.Format("2006-01-02"))
		}
	}
	logCut := now.Add(-j.ret.Logs.Std()).UnixNano()
	evCut := now.Add(-max(j.ret.Logs.Std(), j.ret.Metrics1m.Std())).UnixNano()
	for _, prune := range []func() error{
		func() error { return j.s.PruneFingerprints(ctx, logCut) },
		func() error { return j.s.PruneEvents(ctx, evCut) },
	} {
		if err := prune(); err != nil {
			j.log.Warn("retention: prune metadata", "err", err)
		}
	}
	j.pruneAudit(ctx, now)
}

// pruneAudit deletes audit entries older than server.audit.retention.
func (j *jobs) pruneAudit(ctx context.Context, now time.Time) {
	if j.audit == nil || j.auditKeep <= 0 {
		return
	}
	n, err := j.audit.Prune(ctx, now.Add(-j.auditKeep))
	if err != nil {
		j.log.Warn("retention: prune audit log", "err", err)
		return
	}
	if n > 0 {
		j.log.Info("retention: pruned audit log", "entries", n)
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
	} else if oldest, ok := j.s.Oldest(store.KindRollup1m); ok {
		upto = oldest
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

	type metricAgg struct {
		min, max, sum, last float64
		count               int64
	}
	metrics := map[int64]*metricAgg{}
	err := j.s.ScanMetricRollups(ctx, store.MetricRollupQuery{Resolution: store.Res1m, AllSeries: true, From: from, To: to, Ordered: true},
		func(r store.MetricRollupRow) error {
			a := metrics[r.SeriesID]
			if a == nil {
				metrics[r.SeriesID] = &metricAgg{r.Min, r.Max, r.Sum, r.Last, r.Count}
				return nil
			}
			a.min, a.max, a.sum, a.count, a.last = min(a.min, r.Min), max(a.max, r.Max), a.sum+r.Sum, a.count+r.Count, r.Last
			return nil
		})
	if err != nil {
		return err
	}

	type redAgg struct {
		calls, errs uint64
		dur         float64
		sk          *sketch.Sketch
	}
	collect := func(table store.REDTable) (map[[2]string]*redAgg, error) {
		out := map[[2]string]*redAgg{}
		err := j.s.ScanRED(ctx, store.REDQuery{Table: table, Resolution: store.Res1m, From: from, To: to, WithSketch: true}, func(row store.REDRow) error {
			k := [2]string{row.A, row.B}
			r := out[k]
			if r == nil {
				r = &redAgg{sk: sketch.New()}
				out[k] = r
			}
			r.calls += row.Calls
			r.errs += row.Errors
			r.dur += row.DurSum
			r.sk.Merge(sketch.Decode(row.Sketch))
			return nil
		})
		return out, err
	}
	red, err := collect(store.REDServices)
	if err != nil {
		return err
	}
	edges, err := collect(store.REDEdges)
	if err != nil {
		return err
	}
	type errKey struct {
		svc string
		fp  int64
	}
	type errAgg struct {
		sev   int32
		count int64
	}
	errCounts := map[errKey]*errAgg{}
	err = j.s.ErrorCounts(ctx, store.ErrorCountQuery{Resolution: store.Res1m, From: from, To: to, Totals: true}, func(r store.ErrorCountRow) error {
		k := errKey{r.Service, r.FP}
		if a := errCounts[k]; a != nil { // one row per key unless the hour spans partitions
			a.sev, a.count = max(a.sev, r.Sev), a.count+r.Count
			return nil
		}
		errCounts[k] = &errAgg{r.Sev, r.Count}
		return nil
	})
	if err != nil {
		return err
	}
	if len(metrics)+len(red)+len(edges)+len(errCounts) == 0 {
		return nil
	}

	out := &store.Rollups{}
	for id, a := range metrics {
		out.Metrics = append(out.Metrics, store.MetricCell{TS: from, SeriesID: id, Min: a.min, Max: a.max, Sum: a.sum, Count: a.count, Last: a.last})
	}
	for k, r := range red {
		out.RED = append(out.RED, store.REDCell{TS: from, A: k[0], B: k[1], Calls: r.calls, Errors: r.errs, DurSum: r.dur, Sketch: r.sk})
	}
	for k, r := range edges {
		out.Edges = append(out.Edges, store.REDCell{TS: from, A: k[0], B: k[1], Calls: r.calls, Errors: r.errs, DurSum: r.dur, Sketch: r.sk})
	}
	for k, a := range errCounts {
		out.Errors = append(out.Errors, store.ErrorCell{TS: from, Service: k.svc, FP: k.fp, Sev: a.sev, Count: a.count})
	}
	return j.s.PutRollups(ctx, store.Res1h, out)
}

// ------------------------------------------------------------- backups ---

// backupStartDelay is how long after startup the first scheduled backup
// runs when none is due earlier (tests shorten it).
var backupStartDelay = time.Minute

// backupJob writes scheduled backups (server.backup, docs/backup.md). It
// runs on its own goroutine so a long backup never delays flushes.
type backupJob struct {
	cfg    config.BackupConfig
	dir    string
	runner *backup.Runner
	log    *slog.Logger

	mu sync.Mutex
	st backupStatus
}

type backupStatus struct {
	Enabled        bool       `json:"enabled"`
	Dir            string     `json:"dir,omitempty"`
	Interval       string     `json:"interval,omitempty"`
	Keep           int        `json:"keep,omitempty"`
	MetaOnly       bool       `json:"meta_only"`
	Running        bool       `json:"running"`
	NextAt         *time.Time `json:"next_at,omitempty"`
	LastStartedAt  *time.Time `json:"last_started_at,omitempty"`
	LastSuccessAt  *time.Time `json:"last_success_at,omitempty"`
	LastFile       string     `json:"last_file,omitempty"`
	LastBytes      int64      `json:"last_bytes,omitempty"`
	LastDurationMS int64      `json:"last_duration_ms,omitempty"`
	LastError      string     `json:"last_error,omitempty"`
	Kept           int        `json:"kept"`
}

func newBackupJob(cfg config.ServerConfig, runner *backup.Runner, log *slog.Logger) *backupJob {
	b := &backupJob{cfg: cfg.Backup, dir: cfg.BackupDir(), runner: runner, log: log}
	b.st = backupStatus{Enabled: cfg.Backup.Enabled && runner != nil}
	if b.st.Enabled {
		b.st.Dir, b.st.Interval, b.st.Keep, b.st.MetaOnly = b.dir, cfg.Backup.Interval.String(), cfg.Backup.Keep, cfg.Backup.MetaOnly
		names, _ := backup.List(b.dir)
		b.st.Kept = len(names)
	}
	return b
}

func (b *backupJob) status() backupStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.st
}

// firstRun is when the first scheduled backup is due: an interval after the
// newest existing one, but not before backupStartDelay.
func (b *backupJob) firstRun(now time.Time) time.Time {
	next := now.Add(backupStartDelay)
	if names, _ := backup.List(b.dir); len(names) > 0 {
		if t, ok := backup.FileTime(names[len(names)-1]); ok && t.Add(b.cfg.Interval.Std()).After(next) {
			next = t.Add(b.cfg.Interval.Std())
		}
	}
	return next
}

func (b *backupJob) run(ctx context.Context) {
	next := b.firstRun(time.Now())
	for {
		b.mu.Lock()
		b.st.NextAt = &next
		b.mu.Unlock()
		t := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		next = time.Now().Add(b.cfg.Interval.Std())
		if err := b.once(ctx); errors.Is(err, backup.ErrBusy) {
			next = time.Now().Add(time.Minute) // an API download is running
		}
	}
}

// once writes one scheduled backup and rotates old ones.
func (b *backupJob) once(ctx context.Context) error {
	start := time.Now()
	b.mu.Lock()
	b.st.Running, b.st.LastStartedAt = true, &start
	b.mu.Unlock()

	name := backup.FileName(start, b.cfg.MetaOnly)
	err := os.MkdirAll(b.dir, 0o750)
	var m *backup.Manifest
	var size int64
	if err == nil {
		m, size, err = b.runner.WriteFile(ctx, filepath.Join(b.dir, name), backup.Options{MetaOnly: b.cfg.MetaOnly})
	}
	var removed []string
	if err == nil {
		var rerr error
		if removed, rerr = backup.Rotate(b.dir, b.cfg.Keep); rerr != nil {
			b.log.Warn("backup rotation", "err", rerr)
		}
	}
	kept, _ := backup.List(b.dir)

	b.mu.Lock()
	defer b.mu.Unlock()
	b.st.Running, b.st.Kept = false, len(kept)
	if err != nil {
		if ctx.Err() == nil {
			b.st.LastError = err.Error()
			b.log.Error("scheduled backup failed", "err", err)
		}
		return err
	}
	end := time.Now()
	b.st.LastSuccessAt, b.st.LastFile, b.st.LastBytes, b.st.LastError = &end, name, size, ""
	b.st.LastDurationMS = end.Sub(start).Milliseconds()
	b.log.Info("scheduled backup written", "file", name, "files", len(m.Files), "data_bytes", m.Bytes(),
		"bytes", size, "duration", end.Sub(start).Round(time.Millisecond).String(), "rotated", len(removed))
	return nil
}
