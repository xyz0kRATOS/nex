package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	msqlite "modernc.org/sqlite"

	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// The SQLite backend supports online file-level backups.
var _ store.Backupper = (*Store)(nil)

// partitionKinds lists the partitioned file kinds in backup order: the
// 1-hour rollups after the 1-minute ones they are computed from.
var partitionKinds = []string{"logs", "spans", "metrics", "rollup1m", "rollup1h"}

// SchemaVersions returns the schema version this binary writes per file kind
// (the length of each append-only migration list).
func SchemaVersions() map[string]int {
	return map[string]int{
		store.KindMeta: len(metaSchema),
		"logs":         len(logsSchema),
		"spans":        len(spansSchema),
		"metrics":      len(metricsSchema),
		"rollup1m":     len(rollupSchema),
		"rollup1h":     len(rollupSchema),
	}
}

// SchemaVersions implements store.Backupper.
func (s *Store) SchemaVersions() map[string]int { return SchemaVersions() }

func (s *Store) partsByName(kind string) *Partitions {
	switch kind {
	case "logs":
		return s.Logs
	case "spans":
		return s.Spans
	case "metrics":
		return s.Metrics
	case "rollup1m":
		return s.Roll1m
	case "rollup1h":
		return s.Roll1h
	}
	return nil
}

// BackupFiles implements store.Backupper.
func (s *Store) BackupFiles(sel store.BackupSelection) []store.BackupFile {
	var out []store.BackupFile
	if !sel.MetaOnly {
		for _, kind := range partitionKinds {
			p := s.partsByName(kind)
			for _, k := range p.All() {
				from, to := k.Start(), p.End(k)
				if !sel.Overlaps(from, to) {
					continue
				}
				name := filepath.Base(p.path(k))
				out = append(out, store.BackupFile{Path: kind + "/" + name, Kind: kind, From: from, To: to})
			}
		}
	}
	return append(out, store.BackupFile{Path: "meta.db", Kind: store.KindMeta})
}

// SnapshotFile implements store.Backupper with SQLite's online backup API.
func (s *Store) SnapshotFile(ctx context.Context, f store.BackupFile, dst string) error {
	if f.Kind == store.KindMeta {
		return snapshotDB(ctx, s.Meta, dst)
	}
	p := s.partsByName(f.Kind)
	if p == nil {
		return fmt.Errorf("unknown file kind %q", f.Kind)
	}
	// The handle keeps retention from deleting the file while it is copied.
	h, err := p.Acquire(ctx, p.KeyFor(f.From), false)
	if err != nil {
		return err
	}
	if h == nil {
		return fmt.Errorf("%s: %w", f.Path, fs.ErrNotExist)
	}
	defer h.Release()
	return snapshotDB(ctx, h.DB, dst)
}

// backupStepPages is how many pages one backup step copies between context
// checks (16 MiB at the default 4 KiB page size).
const backupStepPages = 4096

type backuper interface {
	NewBackup(dstURI string) (*msqlite.Backup, error)
}

// snapshotDB copies db into a new file at dst page by page. Each step reads
// a consistent snapshot (WAL); when a write by another connection restarts
// the copy, the rest is copied in one step, which holds a read transaction
// (writers are not blocked in WAL mode) until done.
func snapshotDB(ctx context.Context, db *sql.DB, dst string) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(dc any) error {
		bc, ok := dc.(backuper)
		if !ok {
			return errors.New("sqlite driver does not support the backup API")
		}
		b, err := bc.NewBackup(dst)
		if err != nil {
			return fmt.Errorf("backup %s: %w", dst, err)
		}
		stepErr := func() error {
			prev := -1
			for {
				if err := ctx.Err(); err != nil {
					return err
				}
				more, err := b.Step(backupStepPages)
				if err != nil || !more {
					return err
				}
				rem := b.Remaining()
				if prev >= 0 && rem >= prev {
					// Restarted by a concurrent write: finish in one step.
					_, err := b.Step(-1)
					return err
				}
				prev = rem
			}
		}()
		// Finish closes the destination connection (and file) in every case.
		return errors.Join(stepErr, b.Finish())
	})
}
