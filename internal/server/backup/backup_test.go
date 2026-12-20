package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/gzip"

	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

var day0 = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

func openStore(t *testing.T, dir string) *sqlite.Store {
	t.Helper()
	s, err := sqlite.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// seed writes n logs per day for days days from day0, a metric point per
// log, and a KV value. It returns the resource id.
func seed(t *testing.T, s *sqlite.Store, days, n int) int64 {
	t.Helper()
	ctx := context.Background()
	rid, err := s.ResourceID(ctx, store.Resource{Service: "api", Attrs: map[string]string{"service.name": "api"}})
	if err != nil {
		t.Fatal(err)
	}
	for d := range days {
		b := &store.Batch{}
		for i := range n {
			ts := day0.AddDate(0, 0, d).Add(time.Duration(i) * time.Second)
			b.Logs = append(b.Logs, store.LogRow{TS: ts.UnixNano(), Observed: ts.UnixNano(), ResourceID: rid, Service: "api", Sev: 9, Body: fmt.Sprintf("request %d served", i)})
			b.Points = append(b.Points, store.PointRow{SeriesID: 1, TS: ts.UnixMilli(), Value: float64(i)})
		}
		if err := s.Write(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetKV(ctx, "backup-test", "hello"); err != nil {
		t.Fatal(err)
	}
	return rid
}

func countDay(t *testing.T, s *sqlite.Store, d int) int64 {
	t.Helper()
	from := day0.AddDate(0, 0, d)
	n, err := s.CountLogs(context.Background(), store.LogFilter{}, from, from.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func restoreFile(t *testing.T, archive, dir string, opt RestoreOptions) (*RestoreResult, error) {
	t.Helper()
	if opt.SchemaVersions == nil {
		opt.SchemaVersions = sqlite.SchemaVersions()
	}
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return Restore(context.Background(), f, dir, opt)
}

func noLeftovers(t *testing.T, dir string) {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".backup-tmp-") || strings.HasPrefix(e.Name(), ".restore-") || strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("leftover %s in %s", e.Name(), dir)
		}
	}
}

func TestRoundTripWhileWriting(t *testing.T) {
	src := openStore(t, t.TempDir())
	rid := seed(t, src, 3, 200)

	// Keep writing to a fourth day while the backup runs.
	ctx := context.Background()
	stop := make(chan struct{})
	done := make(chan error, 1)
	var written atomic.Int64
	go func() {
		live := day0.AddDate(0, 0, 3)
		for i := 0; ; i++ {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			ts := live.Add(time.Duration(i) * time.Millisecond)
			if err := src.Write(ctx, &store.Batch{Logs: []store.LogRow{{TS: ts.UnixNano(), Observed: ts.UnixNano(), ResourceID: rid, Service: "api", Sev: 9, Body: "live"}}}); err != nil {
				done <- err
				return
			}
			written.Add(1)
		}
	}()
	// Make sure the live partition exists before the backup lists files.
	deadline := time.Now().Add(10 * time.Second)
	for written.Load() < 10 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	out := filepath.Join(t.TempDir(), "b.tar.gz")
	m, size, err := (&Runner{B: src}).WriteFile(ctx, out, Options{})
	close(stop)
	if werr := <-done; werr != nil {
		t.Fatal(werr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if size <= 0 || m.Files[len(m.Files)-1].Path != "meta.db" {
		t.Fatalf("size %d, files %+v", size, m.Files)
	}
	noLeftovers(t, src.Dir())
	noLeftovers(t, filepath.Dir(out))

	// Verify reads the same manifest back.
	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	vm, err := Verify(ctx, f)
	_ = f.Close()
	if err != nil || len(vm.Files) != len(m.Files) {
		t.Fatalf("verify: %v", err)
	}

	dst := filepath.Join(t.TempDir(), "restored")
	res, err := restoreFile(t, out, dst, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.MovedAside != "" {
		t.Errorf("moved aside %q from an empty dir", res.MovedAside)
	}
	noLeftovers(t, dst)
	got := openStore(t, dst)
	for d := range 3 {
		if a, b := countDay(t, src, d), countDay(t, got, d); a != b || a != 200 {
			t.Errorf("day %d: source %d, restored %d", d, a, b)
		}
	}
	if live := countDay(t, got, 3); live <= 0 || live > written.Load() {
		t.Errorf("live day restored %d rows (written %d)", live, written.Load())
	}
	if v, _ := got.KV(ctx, "backup-test"); v != "hello" {
		t.Errorf("kv = %q", v)
	}
	res2, err := got.Resources(ctx, []int64{rid})
	if err != nil || res2[rid].Service != "api" {
		t.Errorf("resource %d: %+v %v", rid, res2, err)
	}
}

func TestMetaOnlyAndSelection(t *testing.T) {
	src := openStore(t, t.TempDir())
	seed(t, src, 3, 10)
	ctx := context.Background()

	var buf bytes.Buffer
	m, err := Write(ctx, src, &buf, Options{MetaOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Files) != 1 || m.Files[0].Path != "meta.db" || !m.Options.MetaOnly {
		t.Fatalf("meta-only files: %+v", m.Files)
	}
	dst := t.TempDir()
	if _, err := Restore(ctx, bytes.NewReader(buf.Bytes()), dst, RestoreOptions{SchemaVersions: sqlite.SchemaVersions()}); err != nil {
		t.Fatal(err)
	}
	got := openStore(t, dst)
	if n := countDay(t, got, 0); n != 0 {
		t.Errorf("meta-only restore has %d logs", n)
	}
	if v, _ := got.KV(ctx, "backup-test"); v != "hello" {
		t.Errorf("kv = %q", v)
	}

	// --since day1 --until day2 selects day 1's daily partitions and the
	// monthly 1-hour rollups overlapping it.
	buf.Reset()
	m, err = Write(ctx, src, &buf, Options{Since: day0.AddDate(0, 0, 1), Until: day0.AddDate(0, 0, 2)})
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range m.Files {
		paths = append(paths, f.Path)
	}
	want := []string{"logs/logs-20261102.db", "metrics/metrics-20261102.db", "meta.db"}
	if !slices.Equal(paths, want) {
		t.Errorf("selected %v, want %v", paths, want)
	}
	if m.Options.Since == nil || !m.Options.Since.Equal(day0.AddDate(0, 0, 1)) {
		t.Errorf("options not recorded: %+v", m.Options)
	}
	dst = t.TempDir()
	if _, err := Restore(ctx, bytes.NewReader(buf.Bytes()), dst, RestoreOptions{SchemaVersions: sqlite.SchemaVersions()}); err != nil {
		t.Fatal(err)
	}
	got = openStore(t, dst)
	if a, b, c := countDay(t, got, 0), countDay(t, got, 1), countDay(t, got, 2); a != 0 || b != 10 || c != 0 {
		t.Errorf("selected restore counts %d %d %d, want 0 10 0", a, b, c)
	}
}

type entry struct {
	name string
	typ  byte
	body []byte
	link string
}

func pack(t *testing.T, entries []entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: e.name, Typeflag: typ, Mode: 0o600, Size: int64(len(e.body)), Linkname: e.link, ModTime: time.Now()}
		if typ != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func unpack(t *testing.T, archive []byte) []entry {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var out []entry
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		out = append(out, entry{name: h.Name, body: b})
	}
}

func metaOnlyArchive(t *testing.T) []byte {
	t.Helper()
	src := openStore(t, t.TempDir())
	seed(t, src, 1, 5)
	var buf bytes.Buffer
	if _, err := Write(context.Background(), src, &buf, Options{MetaOnly: true}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestRestoreRejectsBadArchives(t *testing.T) {
	good := metaOnlyArchive(t)
	entries := unpack(t, good)
	if len(entries) != 2 || entries[0].name != "meta.db" || entries[1].name != ManifestName {
		t.Fatalf("unexpected layout %v", entries)
	}
	meta, manifest := entries[0], entries[1]
	flipped := slices.Clone(meta.body)
	flipped[len(flipped)/2] ^= 0xff

	cases := map[string][]byte{
		"checksum":       pack(t, []entry{{name: "meta.db", body: flipped}, manifest}),
		"truncated":      good[:len(good)/2],
		"no manifest":    pack(t, []entry{meta}),
		"after manifest": pack(t, []entry{meta, manifest, {name: "logs/logs-20261101.db", body: []byte("x")}}),
		"traversal":      pack(t, []entry{{name: "../evil.db", body: []byte("x")}, meta, manifest}),
		"nested dots":    pack(t, []entry{{name: "logs/../../evil.db", body: []byte("x")}, meta, manifest}),
		"absolute":       pack(t, []entry{{name: "/etc/evil.db", body: []byte("x")}, meta, manifest}),
		"drive":          pack(t, []entry{{name: "C:/evil.db", body: []byte("x")}, meta, manifest}),
		"backslash":      pack(t, []entry{{name: `logs\..\..\evil.db`, body: []byte("x")}, meta, manifest}),
		"unknown file":   pack(t, []entry{{name: "config.yaml", body: []byte("x")}, meta, manifest}),
		"symlink":        pack(t, []entry{{name: "logs/logs-20261101.db", typ: tar.TypeSymlink, link: "/etc/passwd"}, meta, manifest}),
		"hardlink":       pack(t, []entry{{name: "logs/logs-20261101.db", typ: tar.TypeLink, link: "meta.db"}, meta, manifest}),
		"directory":      pack(t, []entry{{name: "logs/", typ: tar.TypeDir}, meta, manifest}),
		"extra file":     pack(t, []entry{{name: "logs/logs-20261101.db", body: meta.body}, meta, manifest}),
		"duplicate":      pack(t, []entry{meta, meta, manifest}),
		"not gzip":       []byte("hello"),
	}
	for name, archive := range cases {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dst := filepath.Join(parent, "data")
			_, err := Restore(context.Background(), bytes.NewReader(archive), dst, RestoreOptions{SchemaVersions: sqlite.SchemaVersions()})
			if err == nil {
				t.Fatal("accepted")
			}
			left, _ := os.ReadDir(dst)
			if len(left) != 0 {
				t.Errorf("data dir not empty after failed restore: %v", left)
			}
			if _, err := os.Stat(filepath.Join(parent, "evil.db")); err == nil {
				t.Error("file written outside the data dir")
			}
		})
	}
	// The untouched archive still restores.
	if _, err := Restore(context.Background(), bytes.NewReader(good), t.TempDir(), RestoreOptions{SchemaVersions: sqlite.SchemaVersions()}); err != nil {
		t.Fatalf("good archive: %v", err)
	}
}

func TestRestoreRefusesNewerSchema(t *testing.T) {
	archive := metaOnlyArchive(t)
	older := sqlite.SchemaVersions()
	older[store.KindMeta]-- // this "binary" predates the archive
	dst := t.TempDir()
	_, err := Restore(context.Background(), bytes.NewReader(archive), dst, RestoreOptions{SchemaVersions: older})
	if !errors.Is(err, ErrNewerSchema) {
		t.Fatalf("err = %v, want ErrNewerSchema", err)
	}
	if left, _ := os.ReadDir(dst); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

func TestRestoreNonEmptyAndForce(t *testing.T) {
	archive := metaOnlyArchive(t)
	ctx := context.Background()
	dst := t.TempDir()
	old := openStore(t, dst)
	if err := old.SetKV(ctx, "backup-test", "old"); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	// Ignored entries alone don't make a directory "in use".
	if err := os.MkdirAll(filepath.Join(dst, "backups"), 0o750); err != nil {
		t.Fatal(err)
	}
	opt := RestoreOptions{SchemaVersions: sqlite.SchemaVersions()}
	if _, err := Restore(ctx, bytes.NewReader(archive), dst, opt); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("err = %v, want ErrNotEmpty", err)
	}
	opt.Force = true
	res, err := Restore(ctx, bytes.NewReader(archive), dst, opt)
	if err != nil {
		t.Fatal(err)
	}
	if res.MovedAside == "" {
		t.Fatal("nothing moved aside")
	}
	if _, err := os.Stat(filepath.Join(res.MovedAside, "meta.db")); err != nil {
		t.Errorf("old meta.db not kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "backups")); err != nil {
		t.Errorf("ignored entry moved: %v", err)
	}
	got := openStore(t, dst)
	if v, _ := got.KV(ctx, "backup-test"); v != "hello" {
		t.Errorf("kv = %q, want the restored value", v)
	}
}

// cancelAfter cancels the backup once the first snapshot is written.
type cancelAfter struct {
	store.Backupper
	cancel context.CancelFunc
}

func (c cancelAfter) SnapshotFile(ctx context.Context, f store.BackupFile, dst string) error {
	err := c.Backupper.SnapshotFile(ctx, f, dst)
	c.cancel()
	return err
}

func TestCancellationCleansUp(t *testing.T) {
	src := openStore(t, t.TempDir())
	seed(t, src, 3, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := filepath.Join(t.TempDir(), "b.tar.gz")
	_, _, err := WriteFile(ctx, cancelAfter{src, cancel}, out, Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("output written despite cancellation")
	}
	noLeftovers(t, src.Dir())
	noLeftovers(t, filepath.Dir(out))

	// A cancelled restore leaves the data directory empty.
	var buf bytes.Buffer
	if _, err := Write(context.Background(), src, &buf, Options{}); err != nil {
		t.Fatal(err)
	}
	rctx, rcancel := context.WithCancel(context.Background())
	dst := t.TempDir()
	r := &cancelReader{r: bytes.NewReader(buf.Bytes()), after: int64(buf.Len() / 2), cancel: rcancel}
	if _, err := Restore(rctx, r, dst, RestoreOptions{SchemaVersions: sqlite.SchemaVersions()}); err == nil {
		t.Fatal("cancelled restore succeeded")
	}
	if left, _ := os.ReadDir(dst); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

type cancelReader struct {
	r      io.Reader
	n      int64
	after  int64
	cancel context.CancelFunc
}

func (c *cancelReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.n >= c.after {
		c.cancel()
	}
	return n, err
}

func TestRunnerBusy(t *testing.T) {
	src := openStore(t, t.TempDir())
	r := &Runner{B: src}
	r.mu.Lock()
	_, err := r.Write(context.Background(), io.Discard, Options{})
	r.mu.Unlock()
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
}

func TestRotate(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	var names []string
	for i := range 5 {
		n := FileName(base.Add(time.Duration(i)*24*time.Hour), i == 3)
		names = append(names, n)
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"notes.txt", names[4] + ".tmp"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := Rotate(dir, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 4 {
		t.Errorf("removed %v", removed)
	}
	left, _ := List(dir)
	if !slices.Equal(left, names[3:]) {
		t.Errorf("kept %v, want %v", left, names[3:])
	}
	if _, err := os.Stat(filepath.Join(dir, "notes.txt")); err != nil {
		t.Error("unrelated file removed")
	}
}

func TestParseTime(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Time{
		"":                          {},
		"2026-12-01":                time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		"2026-12-01T10:00:00+02:00": time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC),
		"7d":                        now.AddDate(0, 0, -7),
		"36h":                       now.Add(-36 * time.Hour),
	} {
		got, err := ParseTime(in, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("ParseTime(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := ParseTime("yesterday", now); err == nil {
		t.Error("accepted junk")
	}
}
