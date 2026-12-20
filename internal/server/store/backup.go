package store

import (
	"context"
	"time"
)

// Backupper is an optional capability of a telemetry backend that keeps its
// data in files: it lists them and writes a consistent copy of each while
// the store is in use (docs/backup.md). Callers type-assert for it, so a
// backend without file-level backups (a future ClickHouse backend) simply
// does not implement it.
type Backupper interface {
	// BackupFiles lists the files a backup of sel contains, meta.db last
	// (it is snapshotted after the telemetry files so every id they refer
	// to exists in it).
	BackupFiles(sel BackupSelection) []BackupFile
	// SnapshotFile writes a transactionally consistent copy of f to dst,
	// which must not exist. It returns an error wrapping fs.ErrNotExist
	// when f was deleted (retention) after it was listed.
	SnapshotFile(ctx context.Context, f BackupFile, dst string) error
	// SchemaVersions are the schema versions this binary writes, per file
	// kind ("meta", "logs", ...).
	SchemaVersions() map[string]int
	// Dir is the data directory (backups stage temporary files in it).
	Dir() string
}

// BackupSelection chooses what a backup contains. meta.db is always
// included; telemetry files are included unless MetaOnly, when their period
// overlaps [Since, Until) (a zero bound is open).
type BackupSelection struct {
	MetaOnly bool
	Since    time.Time
	Until    time.Time
}

// BackupFile is one file of a backup.
type BackupFile struct {
	// Path is slash-separated and relative to the data directory, e.g.
	// "meta.db" or "logs/logs-20261201.db".
	Path string
	// Kind is "meta" or the partition kind ("logs", "spans", "metrics",
	// "rollup1m", "rollup1h").
	Kind string
	// From and To bound the period a partition covers (zero for meta).
	From, To time.Time
}

// KindMeta is the BackupFile kind of meta.db.
const KindMeta = "meta"

// Overlaps reports whether a file covering [from, to) is selected.
func (s BackupSelection) Overlaps(from, to time.Time) bool {
	if s.MetaOnly {
		return false
	}
	if !s.Since.IsZero() && !to.After(s.Since) {
		return false
	}
	if !s.Until.IsZero() && !from.Before(s.Until) {
		return false
	}
	return true
}
