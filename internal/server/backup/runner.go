package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// ErrBusy means another backup is running in this process.
var ErrBusy = errors.New("a backup is already running")

// Runner runs one backup at a time against a store (the API and scheduled
// backups share it, so they never stage snapshots concurrently).
type Runner struct {
	B  store.Backupper
	mu sync.Mutex
}

// Write streams a backup to w; ErrBusy if one is running.
func (r *Runner) Write(ctx context.Context, w io.Writer, opt Options) (*Manifest, error) {
	if !r.mu.TryLock() {
		return nil, ErrBusy
	}
	defer r.mu.Unlock()
	return Write(ctx, r.B, w, opt)
}

// WriteFile writes a backup to path atomically (path.tmp, then rename) and
// returns its manifest and size. Nothing is left behind on error.
func (r *Runner) WriteFile(ctx context.Context, path string, opt Options) (*Manifest, int64, error) {
	if !r.mu.TryLock() {
		return nil, 0, ErrBusy
	}
	defer r.mu.Unlock()
	return WriteFile(ctx, r.B, path, opt)
}

// WriteFile writes a backup of b to path atomically.
func WriteFile(ctx context.Context, b store.Backupper, path string, opt Options) (*Manifest, int64, error) {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // operator-chosen output path
	if err != nil {
		return nil, 0, err
	}
	cw := &countingWriter{w: f}
	m, err := Write(ctx, b, cw, opt)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return nil, 0, err
	}
	return m, cw.n, nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// ----------------------------------------------------- scheduled files ---

const (
	filePrefix = "nex-backup-"
	fileSuffix = ".tar.gz"
	stampFmt   = "20060102T150405Z"
)

// FileName is the name of a scheduled backup taken at t.
func FileName(t time.Time, metaOnly bool) string {
	name := filePrefix + t.UTC().Format(stampFmt)
	if metaOnly {
		name += "-meta"
	}
	return name + fileSuffix
}

// FileTime parses the time from a FileName ("" or false if not one).
func FileTime(name string) (time.Time, bool) {
	if !strings.HasPrefix(name, filePrefix) || !strings.HasSuffix(name, fileSuffix) {
		return time.Time{}, false
	}
	stamp := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(name, filePrefix), fileSuffix), "-meta")
	t, err := time.Parse(stampFmt, stamp)
	return t, err == nil
}

// List returns the scheduled backups in dir, oldest first.
func List(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if _, ok := FileTime(e.Name()); ok && e.Type().IsRegular() {
			out = append(out, e.Name())
		}
	}
	slices.SortFunc(out, func(a, b string) int {
		ta, _ := FileTime(a)
		tb, _ := FileTime(b)
		return ta.Compare(tb)
	})
	return out, nil
}

// Rotate deletes the oldest scheduled backups in dir beyond keep, plus
// leftover temporary files of interrupted ones, and returns what it
// removed. Other files in dir are never touched.
func Rotate(dir string, keep int) ([]string, error) {
	names, err := List(dir)
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	if keep > 0 && len(names) > keep {
		for _, n := range names[:len(names)-keep] {
			if err := os.Remove(filepath.Join(dir, n)); err != nil {
				errs = append(errs, err)
				continue
			}
			removed = append(removed, n)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if n := e.Name(); strings.HasPrefix(n, filePrefix) && strings.HasSuffix(n, fileSuffix+".tmp") {
			if err := os.Remove(filepath.Join(dir, n)); err == nil {
				removed = append(removed, n)
			}
		}
	}
	return removed, errors.Join(errs...)
}

// ParseTime parses a --since/--until value: RFC 3339, a UTC date
// (2006-01-02), or a duration ago ("7d", "36h"). "" is the zero time.
func ParseTime(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.ParseInLocation(time.DateOnly, s, time.UTC); err == nil {
		return t, nil
	}
	if d, err := config.ParseDuration(s); err == nil && d > 0 {
		return now.Add(-d.Std()).UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid time %q: use RFC 3339, YYYY-MM-DD or a duration ago such as 7d", s)
}
