// Package backup writes, verifies and restores nex-server backups
// (docs/backup.md).
//
// A backup is a gzip-compressed tar archive of consistent per-file
// snapshots of the data directory: the telemetry partitions selected, then
// meta.db, then manifest.json describing every file (size, SHA-256, schema
// version, partition period). The manifest comes last so the archive can be
// written as a stream without staging more than one file on disk; readers
// hash files as they go and check them against it at the end.
package backup

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/klauspost/compress/gzip"

	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/version"
)

// FormatVersion is the archive layout version this binary writes and reads.
const FormatVersion = 1

// ManifestName is the archive entry holding the manifest (always last).
const ManifestName = "manifest.json"

// maxManifest bounds the manifest entry read into memory.
const maxManifest = 16 << 20

// compressionLevel trades CPU for size; level 1 keeps a 1-vCPU server
// mostly free for ingest while still shrinking SQLite pages ~3-5x.
var compressionLevel = gzip.BestSpeed

// Manifest describes an archive.
type Manifest struct {
	Format     int       `json:"format"`
	NexVersion string    `json:"nex_version"`
	CreatedAt  time.Time `json:"created_at"`
	// SchemaVersions are the schema versions of the binary that wrote the
	// backup, per file kind.
	SchemaVersions map[string]int  `json:"schema_versions"`
	Options        ManifestOptions `json:"options"`
	Files          []FileEntry     `json:"files"`
}

// ManifestOptions records the selection a backup was made with.
type ManifestOptions struct {
	MetaOnly bool       `json:"meta_only"`
	Since    *time.Time `json:"since,omitempty"`
	Until    *time.Time `json:"until,omitempty"`
}

// FileEntry is one file of the archive.
type FileEntry struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
	// From and To bound a partition's period (absent for meta.db).
	From          *time.Time `json:"from,omitempty"`
	To            *time.Time `json:"to,omitempty"`
	Size          int64      `json:"size"`
	SHA256        string     `json:"sha256"`
	SchemaVersion int        `json:"schema_version"`
}

// Bytes is the total size of the files (uncompressed).
func (m *Manifest) Bytes() int64 {
	var n int64
	for _, f := range m.Files {
		n += f.Size
	}
	return n
}

// Options selects what a backup contains.
type Options struct {
	MetaOnly     bool
	Since, Until time.Time // zero = open
	// TempDir holds one snapshot at a time while it is archived (default:
	// the data directory, which is on the same disk and sized for it).
	TempDir string
}

// Write streams a backup of b to w. Telemetry files deleted by retention
// while the backup runs are skipped. On error or cancellation the snapshot
// staging directory is removed; w has received a truncated archive, which
// fails verification.
func Write(ctx context.Context, b store.Backupper, w io.Writer, opt Options) (*Manifest, error) {
	tmpRoot := opt.TempDir
	if tmpRoot == "" {
		tmpRoot = b.Dir()
	}
	tmp, err := os.MkdirTemp(tmpRoot, ".backup-tmp-")
	if err != nil {
		return nil, fmt.Errorf("backup staging directory: %w", err)
	}
	defer os.RemoveAll(tmp)

	now := time.Now().UTC()
	m := &Manifest{
		Format: FormatVersion, NexVersion: version.Version, CreatedAt: now,
		SchemaVersions: b.SchemaVersions(),
		Options:        ManifestOptions{MetaOnly: opt.MetaOnly, Since: timePtr(opt.Since), Until: timePtr(opt.Until)},
		Files:          []FileEntry{},
	}
	gz, err := gzip.NewWriterLevel(w, compressionLevel)
	if err != nil {
		return nil, err
	}
	tw := tar.NewWriter(gz)

	files := b.BackupFiles(store.BackupSelection{MetaOnly: opt.MetaOnly, Since: opt.Since, Until: opt.Until})
	for i, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dst := filepath.Join(tmp, fmt.Sprintf("%d.db", i))
		if err := b.SnapshotFile(ctx, f, dst); err != nil {
			_ = os.Remove(dst)
			if errors.Is(err, fs.ErrNotExist) && f.Kind != store.KindMeta {
				continue // dropped by retention since it was listed
			}
			return nil, fmt.Errorf("snapshot %s: %w", f.Path, err)
		}
		e, err := addFile(ctx, tw, dst, f, now)
		// The snapshot is removed right away: at most one is on disk.
		if rerr := os.Remove(dst); err == nil && rerr != nil {
			err = rerr
		}
		if err != nil {
			return nil, err
		}
		m.Files = append(m.Files, e)
	}

	mb, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := tw.WriteHeader(&tar.Header{Name: ManifestName, Mode: 0o600, Size: int64(len(mb)), ModTime: now, Typeflag: tar.TypeReg}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(mb); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return m, nil
}

func addFile(ctx context.Context, tw *tar.Writer, src string, f store.BackupFile, now time.Time) (FileEntry, error) {
	fh, err := os.Open(src) //nolint:gosec // our own staging file
	if err != nil {
		return FileEntry{}, err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return FileEntry{}, err
	}
	sv, err := readUserVersion(fh)
	if err != nil {
		return FileEntry{}, fmt.Errorf("%s: %w", f.Path, err)
	}
	if _, err := fh.Seek(0, io.SeekStart); err != nil {
		return FileEntry{}, err
	}
	if err := tw.WriteHeader(&tar.Header{Name: f.Path, Mode: 0o600, Size: st.Size(), ModTime: now, Typeflag: tar.TypeReg}); err != nil {
		return FileEntry{}, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tw, h), ctxReader{ctx, fh})
	if err != nil {
		return FileEntry{}, fmt.Errorf("archive %s: %w", f.Path, err)
	}
	e := FileEntry{Path: f.Path, Kind: f.Kind, Size: n, SHA256: hex.EncodeToString(h.Sum(nil)), SchemaVersion: sv}
	if f.Kind != store.KindMeta {
		e.From, e.To = timePtr(f.From), timePtr(f.To)
	}
	return e, nil
}

// readUserVersion reads PRAGMA user_version from a SQLite file header.
func readUserVersion(r io.Reader) (int, error) {
	var hdr [100]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, fmt.Errorf("not a SQLite database: %w", err)
	}
	if string(hdr[:16]) != "SQLite format 3\x00" {
		return 0, errors.New("not a SQLite database")
	}
	return int(binary.BigEndian.Uint32(hdr[60:64])), nil
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

// ctxReader stops a copy when ctx is cancelled.
type ctxReader struct {
	ctx context.Context //nolint:containedctx // scoped to one copy
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// ------------------------------------------------------------- reading ---

// partitionPath is the only shape of telemetry file path accepted in an
// archive: "<kind>/<kind>-<YYYYMM or YYYYMMDD>.db". With "meta.db" and the
// manifest it is an allowlist, so absolute paths, "..", backslashes, drive
// letters and unexpected files are all rejected.
var partitionPath = regexp.MustCompile(`^([a-z0-9]{1,32})/([a-z0-9]{1,32})-(?:[0-9]{6}|[0-9]{8})\.db$`)

// kindOf validates an archive path and returns its file kind.
func kindOf(name string) (string, error) {
	if name == "meta.db" {
		return store.KindMeta, nil
	}
	if m := partitionPath.FindStringSubmatch(name); m != nil && m[1] == m[2] {
		return m[1], nil
	}
	return "", fmt.Errorf("archive entry %q is not a nex data file (absolute paths, \"..\" and other files are refused)", name)
}

// ErrCorrupt marks an archive that is truncated, tampered with or not a nex
// backup.
var ErrCorrupt = errors.New("backup archive is corrupt or incomplete")

type seenFile struct {
	size int64
	sum  string
}

// sink receives one archive file; create returns where to write it.
type sink func(name string) (io.WriteCloser, error)

// read walks an archive, hashing every file (written to create when it is
// not nil), and returns the manifest after checking every file against it.
func read(ctx context.Context, r io.Reader, create sink) (*Manifest, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	seen := map[string]seenFile{}
	var m *Manifest
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
		}
		if m != nil {
			return nil, fmt.Errorf("%w: entry %q after the manifest", ErrCorrupt, hdr.Name)
		}
		if hdr.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("%w: entry %q is not a regular file (links and directories are refused)", ErrCorrupt, hdr.Name)
		}
		if hdr.Name == ManifestName {
			b, err := io.ReadAll(io.LimitReader(tr, maxManifest+1))
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
			}
			if len(b) > maxManifest {
				return nil, fmt.Errorf("%w: manifest too large", ErrCorrupt)
			}
			m = &Manifest{}
			if err := json.Unmarshal(b, m); err != nil {
				return nil, fmt.Errorf("%w: manifest: %w", ErrCorrupt, err)
			}
			continue
		}
		if _, err := kindOf(hdr.Name); err != nil {
			return nil, err
		}
		if _, dup := seen[hdr.Name]; dup {
			return nil, fmt.Errorf("%w: duplicate entry %q", ErrCorrupt, hdr.Name)
		}
		var dst io.WriteCloser = nopCloser{io.Discard}
		if create != nil {
			if dst, err = create(hdr.Name); err != nil {
				return nil, err
			}
		}
		h := sha256.New()
		n, err := io.Copy(io.MultiWriter(dst, h), ctxReader{ctx, tr})
		if cerr := dst.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: %s: %w", ErrCorrupt, hdr.Name, err)
		}
		seen[hdr.Name] = seenFile{n, hexSum(h)}
	}
	// Read to the end so the gzip checksum is verified.
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	if m == nil {
		return nil, fmt.Errorf("%w: no manifest (the archive is truncated)", ErrCorrupt)
	}
	if m.Format < 1 || m.Format > FormatVersion {
		return nil, fmt.Errorf("archive format %d is not supported by this nex version (supports up to %d); use a newer nex", m.Format, FormatVersion)
	}
	if len(m.Files) != len(seen) {
		return nil, fmt.Errorf("%w: manifest lists %d files, archive holds %d", ErrCorrupt, len(m.Files), len(seen))
	}
	hasMeta := false
	for _, f := range m.Files {
		kind, err := kindOf(f.Path)
		if err != nil {
			return nil, err
		}
		if kind != f.Kind {
			return nil, fmt.Errorf("%w: %s: kind %q does not match its path", ErrCorrupt, f.Path, f.Kind)
		}
		s, ok := seen[f.Path]
		if !ok {
			return nil, fmt.Errorf("%w: %s is in the manifest but not the archive", ErrCorrupt, f.Path)
		}
		if s.size != f.Size || s.sum != f.SHA256 {
			return nil, fmt.Errorf("%w: %s: checksum mismatch", ErrCorrupt, f.Path)
		}
		hasMeta = hasMeta || kind == store.KindMeta
	}
	if !hasMeta {
		return nil, fmt.Errorf("%w: meta.db is missing", ErrCorrupt)
	}
	return m, nil
}

func hexSum(h hash.Hash) string { return hex.EncodeToString(h.Sum(nil)) }

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

// Verify reads a whole archive and checks every file against the manifest.
func Verify(ctx context.Context, r io.Reader) (*Manifest, error) {
	return read(ctx, r, nil)
}
