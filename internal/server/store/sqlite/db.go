// Package sqlite is nex-server's SQLite storage backend: it implements
// store.TelemetryStore on embedded SQLite (pure Go, modernc.org/sqlite)
// split into time-partitioned files, so retention is a file delete instead
// of a DELETE + VACUUM that would stall ingest on a small machine. meta.db
// also holds the control-plane tables that other packages reach through
// Store.Meta.
//
//	<data_dir>/meta.db                 resources, services, series, tokens, users, events, fingerprints
//	<data_dir>/logs/logs-YYYYMMDD.db   log records + FTS5 index
//	<data_dir>/spans/spans-YYYYMMDD.db spans + per-trace summaries
//	<data_dir>/metrics/metrics-YYYYMMDD.db  raw metric points
//	<data_dir>/rollup1m/rollup1m-YYYYMMDD.db  1-minute metric rollups, RED and edge totals
//	<data_dir>/rollup1h/rollup1h-YYYYMM.db    1-hour rollups
//
// All telemetry writes come from one store.Writer goroutine (Write, one
// transaction per partition); reads run concurrently (WAL).
package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// openDB opens a SQLite file with settings suited to a small server:
// WAL (readers never block the writer), NORMAL sync (durable at checkpoints,
// safe against corruption), a small page cache, and a busy timeout so an
// out-of-process writer (nexctl) waits instead of failing.
func openDB(path string, maxConns int) (*sql.DB, error) {
	q := url.Values{}
	for _, p := range []string{
		"journal_mode(WAL)", "synchronous(NORMAL)", "busy_timeout(5000)",
		"cache_size(-1024)", "temp_store(MEMORY)", "foreign_keys(0)",
	} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	dsn := "file:" + filepath.ToSlash(path) + "?" + q.Encode()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(1)
	if err := db.PingContext(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return db, nil
}

// migrate applies the schema steps newer than the file's user_version.
func migrate(ctx context.Context, db *sql.DB, steps []string) error {
	var v int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	for i := v; i < len(steps); i++ {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		for _, stmt := range splitSQL(steps[i]) {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("migration %d: %w\n%s", i+1, err, stmt)
			}
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func splitSQL(s string) []string {
	var out []string
	for stmt := range strings.SplitSeq(s, ";\n") {
		if stmt = strings.TrimSpace(stmt); stmt != "" {
			out = append(out, stmt)
		}
	}
	return out
}
