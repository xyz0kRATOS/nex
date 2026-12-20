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
	"time"
)

// RestoreOptions control Restore.
type RestoreOptions struct {
	// SchemaVersions are the schema versions this binary supports per file
	// kind; files with a newer version (or an unknown kind) are refused.
	SchemaVersions map[string]int
	// Force restores into a data directory that already holds data: the
	// existing entries are moved aside into pre-restore-<time>/ (not
	// deleted).
	Force bool
	// Ignore lists data directory entry names that are neither checked nor
	// moved (e.g. a backup directory inside the data directory).
	Ignore []string
}

// RestoreResult describes a completed restore.
type RestoreResult struct {
	Manifest *Manifest
	// MovedAside is the directory the previous contents were moved to
	// ("" when the data directory was empty).
	MovedAside string
}

// ErrNewerSchema means the archive was written by a newer nex.
var ErrNewerSchema = errors.New("backup was made by a newer nex version")

// ErrNotEmpty means the data directory holds data and Force was not set.
var ErrNotEmpty = errors.New("data directory is not empty")

// alwaysIgnored are data directory entries that are not data: the lock
// file, a volume's lost+found, the default backup directory, and leftovers
// of backups and restores.
func ignored(name string, extra []string) bool {
	switch name {
	case "nex.lock", "lost+found", "backups":
		return true
	}
	for _, p := range []string{".restore-", ".backup-tmp-", "pre-restore-"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return slices.Contains(extra, name)
}

// existingData lists the data directory entries a restore would replace.
func existingData(dir string, extra []string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !ignored(e.Name(), extra) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// Restore extracts the archive r into dataDir, which must not be in use (the
// caller holds its lock). Every file is written into a staging directory
// inside dataDir and checked (SHA-256 against the manifest, schema version
// against this binary) before anything in dataDir changes; then any
// existing data is moved aside (Force) and the files are renamed into place.
// A failed restore leaves dataDir as it was.
func Restore(ctx context.Context, r io.Reader, dataDir string, opt RestoreOptions) (*RestoreResult, error) {
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, err
	}
	existing, err := existingData(dataDir, opt.Ignore)
	if err != nil {
		return nil, err
	}
	if len(existing) > 0 && !opt.Force {
		return nil, fmt.Errorf("%w: %s holds %s; restore into an empty directory or use --force to move the current data aside",
			ErrNotEmpty, dataDir, summarize(existing))
	}

	staging, err := os.MkdirTemp(dataDir, ".restore-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staging) // empty after a successful restore

	m, err := read(ctx, r, func(name string) (io.WriteCloser, error) {
		p := filepath.Join(staging, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // name validated by kindOf
		if err != nil {
			return nil, err
		}
		return syncCloser{f}, nil
	})
	if err != nil {
		return nil, err
	}
	if err := checkSchemas(m, staging, opt.SchemaVersions); err != nil {
		return nil, err
	}
	if err := matchOwner(dataDir, staging); err != nil {
		return nil, fmt.Errorf("set the owner of the restored files: %w", err)
	}

	res := &RestoreResult{Manifest: m}
	if len(existing) > 0 {
		aside := filepath.Join(dataDir, "pre-restore-"+time.Now().UTC().Format("20060102T150405Z"))
		if err := os.Mkdir(aside, 0o750); err != nil {
			return nil, err
		}
		for i, name := range existing {
			if err := os.Rename(filepath.Join(dataDir, name), filepath.Join(aside, name)); err != nil {
				// Put back what was moved so the directory is unchanged.
				for _, back := range existing[:i] {
					_ = os.Rename(filepath.Join(aside, back), filepath.Join(dataDir, back))
				}
				_ = os.Remove(aside)
				return nil, fmt.Errorf("move %s aside (is a file in use?): %w", name, err)
			}
		}
		res.MovedAside = aside
	}
	staged, err := os.ReadDir(staging)
	if err != nil {
		return nil, err
	}
	for _, e := range staged {
		if err := os.Rename(filepath.Join(staging, e.Name()), filepath.Join(dataDir, e.Name())); err != nil {
			return nil, fmt.Errorf("move %s into place: %w (the archive was verified; previous data, if any, is in %s)", e.Name(), err, res.MovedAside)
		}
	}
	return res, nil
}

// checkSchemas refuses files written by a newer schema. Older files are
// fine: nex-server migrates them when it opens them.
func checkSchemas(m *Manifest, staging string, supported map[string]int) error {
	for _, f := range m.Files {
		maxV, ok := supported[f.Kind]
		if !ok {
			return fmt.Errorf("%w: %s has unknown kind %q", ErrNewerSchema, f.Path, f.Kind)
		}
		fh, err := os.Open(filepath.Join(staging, filepath.FromSlash(f.Path))) //nolint:gosec // validated path
		if err != nil {
			return err
		}
		v, err := readUserVersion(fh)
		_ = fh.Close()
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrCorrupt, f.Path, err)
		}
		if v != f.SchemaVersion {
			return fmt.Errorf("%w: %s: schema version %d does not match the manifest (%d)", ErrCorrupt, f.Path, v, f.SchemaVersion)
		}
		if v > maxV {
			return fmt.Errorf("%w (%s): %s has schema version %d, this binary supports up to %d; upgrade nex-server and restore again",
				ErrNewerSchema, m.NexVersion, f.Path, v, maxV)
		}
	}
	return nil
}

func summarize(names []string) string {
	if len(names) > 3 {
		return strings.Join(names[:3], ", ") + fmt.Sprintf(" and %d more", len(names)-3)
	}
	return strings.Join(names, ", ")
}

// syncCloser flushes a restored file to disk before closing it.
type syncCloser struct{ f *os.File }

func (s syncCloser) Write(p []byte) (int, error) { return s.f.Write(p) }

func (s syncCloser) Close() error {
	return errors.Join(s.f.Sync(), s.f.Close())
}
