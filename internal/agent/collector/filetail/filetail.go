// Package filetail follows log files matching configured globs. It handles
// rotation by rename (logrotate's default), copy-truncate, and files that
// appear later, and checkpoints read offsets so a restarted agent resumes
// where it stopped.
package filetail

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/xyz0kRATOS/nex/internal/agent/logparse"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// Sink receives log records (the pipeline implements it).
type Sink interface {
	AddLogs(ctx context.Context, rl []*logspb.ResourceLogs) error
}

const (
	fpBytes      = 1024 // fingerprint: hash of up to this many leading bytes
	readChunk    = 256 << 10
	maxLineBytes = 64 << 10
	idleJoin     = 300 * time.Millisecond
)

var scope = &commonpb.InstrumentationScope{Name: "nex-agent/filelog"}

// Decoded is one log line unwrapped from a container runtime's framing.
type Decoded struct {
	Text   string
	Time   time.Time // source timestamp; zero: when read
	Stream string    // stdout | stderr | ""
}

// Decoder unwraps a container runtime's per-line framing (CRI, Docker
// json-file) and re-joins lines the runtime split. One decoder serves one
// file.
type Decoder interface {
	// Decode consumes one physical line; ok is false while a split line is
	// still incomplete (or the line was malformed and dropped).
	Decode(line string) (d Decoded, ok bool)
	// Flush returns a buffered incomplete line, if any.
	Flush() (Decoded, bool)
	// Pending reports whether a split line is buffered.
	Pending() bool
}

// Dynamic describes files discovered at runtime rather than by globs, e.g.
// Kubernetes pod logs.
type Dynamic struct {
	Name           string // collector name
	CheckpointFile string // under the data dir
	// Discover lists the files to tail; called on every scan.
	Discover func() []string
	// Describe returns a file's resource, log format and extra record
	// attributes. It is called before every read so metadata that arrives
	// after the file was opened is picked up.
	Describe func(path string) (res *resourcepb.Resource, format string, attrs []*commonpb.KeyValue)
	// NewDecoder returns the file's line decoder (nil: plain lines).
	NewDecoder func(path string) Decoder
}

// Collector tails files.
type Collector struct {
	name      string
	dyn       *Dynamic
	cfgs      []config.FileCollector
	sink      Sink
	hostAttrs []*commonpb.KeyValue
	log       *slog.Logger
	ckptPath  string

	// PollInterval is how often open files are read; ScanInterval how often
	// globs are re-evaluated for new files.
	PollInterval time.Duration
	ScanInterval time.Duration

	files   map[string]*tailed
	buf     []byte // read buffer shared by all files (reads happen on one goroutine)
	ckpt    map[string]checkpoint
	initial bool // first scan: pre-existing files without a checkpoint start at the end
}

type checkpoint struct {
	Offset int64  `json:"offset"`
	FP     string `json:"fp"`
	FPLen  int    `json:"fp_len"`
}

type tailed struct {
	path     string
	f        *os.File
	info     os.FileInfo
	offset   int64
	partial  []byte
	joiners  map[string]*logparse.Joiner // by stream ("" for plain files)
	decoder  Decoder
	lastLine time.Time
	resource *resourcepb.Resource
	attrs    []*commonpb.KeyValue
	fp       string
	fpLen    int
	format   string // logparse format
}

// New returns a file collector. dataDir holds offset checkpoints.
func New(cfgs []config.FileCollector, sink Sink, hostAttrs []*commonpb.KeyValue, dataDir string, log *slog.Logger) *Collector {
	return &Collector{
		name: "files", cfgs: cfgs, sink: sink, hostAttrs: hostAttrs, log: log,
		ckptPath:     filepath.Join(dataDir, "filetail.json"),
		PollInterval: 250 * time.Millisecond,
		ScanInterval: 5 * time.Second,
		files:        map[string]*tailed{},
		ckpt:         map[string]checkpoint{},
		initial:      true,
	}
}

// NewDynamic returns a collector that tails the files d discovers, with the
// same rotation handling and checkpointing as glob-configured files.
func NewDynamic(d Dynamic, sink Sink, hostAttrs []*commonpb.KeyValue, dataDir string, log *slog.Logger) *Collector {
	c := New(nil, sink, hostAttrs, dataDir, log)
	c.name, c.dyn = d.Name, &d
	c.ckptPath = filepath.Join(dataDir, d.CheckpointFile)
	return c
}

// Name implements the agent collector interface.
func (c *Collector) Name() string { return c.name }

// Run tails until ctx is cancelled.
func (c *Collector) Run(ctx context.Context) error {
	c.loadCheckpoints()
	defer func() {
		// The agent stops collectors before the pipeline, so a short
		// uncancelled context lets the final records through.
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		for _, t := range c.files {
			c.readAll(fctx, t, true)
			_ = t.f.Close()
		}
		c.saveCheckpoints()
	}()

	c.scan()
	c.initial = false
	poll := time.NewTicker(c.PollInterval)
	defer poll.Stop()
	scan := time.NewTicker(c.ScanInterval)
	defer scan.Stop()
	save := time.NewTicker(5 * time.Second)
	defer save.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-scan.C:
			c.scan()
		case <-save.C:
			c.saveCheckpoints()
		case <-poll.C:
			for _, t := range c.files {
				c.poll(ctx, t)
			}
		}
	}
}

// scan opens files that newly match a glob.
func (c *Collector) scan() {
	for _, cfg := range c.cfgs {
		for _, pattern := range cfg.Include {
			matches, err := filepath.Glob(pattern)
			if err != nil {
				c.log.Warn("bad file glob", "pattern", pattern, "err", err)
				continue
			}
			sort.Strings(matches)
			for _, p := range matches {
				if _, ok := c.files[p]; ok || excluded(p, cfg.Exclude) {
					continue
				}
				if err := c.open(p, cfg.Service, cfg.Format, false); err != nil {
					c.log.Debug("open log file", "path", p, "err", err)
				}
			}
		}
	}
	if c.dyn != nil {
		for _, p := range c.dyn.Discover() {
			if _, ok := c.files[p]; ok {
				continue
			}
			if err := c.open(p, "", "", false); err != nil {
				c.log.Debug("open log file", "path", p, "err", err)
			}
		}
	}
}

func excluded(p string, patterns []string) bool {
	for _, x := range patterns {
		if ok, _ := filepath.Match(x, p); ok {
			return true
		}
		if ok, _ := filepath.Match(x, filepath.Base(p)); ok {
			return true
		}
	}
	return false
}

// open starts tailing p. fromStart forces offset 0 (used after rotation).
func (c *Collector) open(p, service, format string, fromStart bool) error {
	f, err := openShared(p)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		_ = f.Close()
		return err
	}
	if service == "" {
		base := filepath.Base(p)
		service = strings.TrimSuffix(base, filepath.Ext(base))
	}
	t := &tailed{
		path: p, f: f, info: info, joiners: map[string]*logparse.Joiner{}, format: format,
		attrs: []*commonpb.KeyValue{otlpx.Str("log.file.path", p), otlpx.Str("log.file.name", filepath.Base(p))},
	}
	if c.dyn != nil {
		c.describe(t)
		if c.dyn.NewDecoder != nil {
			t.decoder = c.dyn.NewDecoder(p)
		}
	} else {
		t.resource = c.resourceFor(service)
	}
	t.fp, t.fpLen = fingerprint(f, info.Size())

	switch cp, ok := c.ckpt[p]; {
	case fromStart:
	case ok && cp.FPLen > 0 && info.Size() >= cp.Offset:
		if fp, _ := fingerprintN(f, cp.FPLen); fp == cp.FP {
			t.offset = cp.Offset // same file as before the restart
		}
	case ok:
		// Checkpointed but empty fingerprint: tiny file; resume if it didn't shrink.
		if info.Size() >= cp.Offset {
			t.offset = cp.Offset
		}
	case c.initial:
		t.offset = info.Size() // existed before the agent's first run: don't replay history
	}
	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		_ = f.Close()
		return err
	}
	c.files[p] = t
	c.log.Info("tailing file", "path", p, "service", otlpx.Get(t.resource.GetAttributes(), "service.name"), "offset", t.offset)
	return nil
}

// describe refreshes a dynamic file's resource, format and attributes.
func (c *Collector) describe(t *tailed) {
	res, format, attrs := c.dyn.Describe(t.path)
	if res == nil {
		res = &resourcepb.Resource{}
	}
	if res == t.resource && format == t.format && len(attrs) == 0 && len(t.attrs) == 1 {
		return // unchanged (the common case: called before every read)
	}
	t.resource, t.format = res, format
	t.attrs = append(t.attrs[:0:0], otlpx.Str("log.file.path", t.path))
	t.attrs = append(t.attrs, attrs...)
}

var streamAttr = map[string]*commonpb.KeyValue{
	"stdout": otlpx.Str("log.iostream", "stdout"),
	"stderr": otlpx.Str("log.iostream", "stderr"),
}

func (t *tailed) joiner(stream string) *logparse.Joiner {
	j := t.joiners[stream]
	if j == nil {
		j = logparse.NewJoiner()
		t.joiners[stream] = j
	}
	return j
}

func (t *tailed) pending() bool {
	if t.decoder != nil && t.decoder.Pending() {
		return true
	}
	for _, j := range t.joiners {
		if j.Pending() {
			return true
		}
	}
	return false
}

func (c *Collector) resourceFor(service string) *resourcepb.Resource {
	r := &resourcepb.Resource{Attributes: []*commonpb.KeyValue{otlpx.Str("service.name", service)}}
	otlpx.SetMissing(r, c.hostAttrs)
	return r
}

// poll reads new data and handles rotation, truncation and deletion.
func (c *Collector) poll(ctx context.Context, t *tailed) {
	c.readAll(ctx, t, false)

	cur, err := os.Stat(t.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// Renamed or deleted: the open handle has been drained; stop tracking
		// and let the next scan pick up a replacement.
		c.readAll(ctx, t, true)
		c.closeFile(t)
	case err != nil:
		return
	case !os.SameFile(t.info, cur):
		// Rotated by rename: finish the old file, then start the new one from 0.
		c.readAll(ctx, t, true)
		service := otlpx.Get(t.resource.Attributes, "service.name")
		c.closeFile(t)
		if err := c.open(t.path, service, t.format, true); err != nil {
			c.log.Debug("reopen rotated file", "path", t.path, "err", err)
		}
	case cur.Size() < t.offset:
		// Truncated in place (copytruncate).
		c.log.Info("log file truncated; reading from start", "path", t.path)
		c.readAll(ctx, t, true)
		t.offset, t.partial = 0, nil
		_, _ = t.f.Seek(0, io.SeekStart)
		t.fp, t.fpLen = "", 0
	}
}

func (c *Collector) closeFile(t *tailed) {
	_ = t.f.Close()
	delete(c.files, t.path)
	delete(c.ckpt, t.path)
}

// readAll reads everything currently available. final flushes a trailing line
// without newline and any pending multi-line record.
func (c *Collector) readAll(ctx context.Context, t *tailed, final bool) {
	var out []*logspb.LogRecord
	now := time.Now()
	if c.dyn != nil {
		c.describe(t)
	}
	emit := func(stream string, lines []logparse.Line) {
		attrs := t.attrs
		if a := streamAttr[stream]; a != nil {
			attrs = append(attrs[:len(attrs):len(attrs)], a)
		}
		for _, l := range lines {
			ts := time.Time{}
			if t.decoder != nil {
				ts = l.Time // the runtime's timestamp beats one parsed from the text
			}
			out = append(out, logparse.ParseAs(t.format, l.Text).ToOTLP(ts, now, attrs...))
		}
	}
	add := func(line string) {
		if t.decoder == nil {
			emit("", t.joiner("").Add(logparse.Line{Text: line, Time: now}))
			return
		}
		d, ok := t.decoder.Decode(line)
		if !ok {
			return
		}
		if d.Time.IsZero() {
			d.Time = now
		}
		emit(d.Stream, t.joiner(d.Stream).Add(logparse.Line{Text: d.Text, Time: d.Time}))
	}
	if c.buf == nil {
		c.buf = make([]byte, readChunk)
	}
	buf := c.buf
	for {
		n, err := t.f.Read(buf)
		if n > 0 {
			t.offset += int64(n)
			t.partial = append(t.partial, buf[:n]...)
			data := t.partial
			for {
				i := bytes.IndexByte(data, '\n')
				if i < 0 {
					break
				}
				line := strings.TrimRight(string(data[:i]), "\r")
				data = data[i+1:]
				if len(line) > maxLineBytes {
					line = line[:maxLineBytes]
				}
				t.lastLine = now
				add(line)
			}
			if len(data) > maxLineBytes { // runaway line
				add(string(data[:maxLineBytes]))
				data = nil
			}
			t.partial = append(t.partial[:0], data...)
		}
		if err != nil || n < len(buf) {
			break
		}
	}
	if final && len(t.partial) > 0 {
		add(string(t.partial))
		t.partial = nil
	}
	if final && t.decoder != nil {
		if d, ok := t.decoder.Flush(); ok {
			if d.Time.IsZero() {
				d.Time = now
			}
			emit(d.Stream, t.joiner(d.Stream).Add(logparse.Line{Text: d.Text, Time: d.Time}))
		}
	}
	for _, stream := range slices.Sorted(maps.Keys(t.joiners)) {
		if j := t.joiners[stream]; final || (j.Pending() && now.Sub(t.lastLine) >= idleJoin) {
			emit(stream, j.Flush())
		}
	}
	if t.fpLen < fpBytes {
		t.fp, t.fpLen = fingerprint(t.f, t.offset)
	}
	if len(out) > 0 {
		err := c.sink.AddLogs(ctx, []*logspb.ResourceLogs{{
			Resource: t.resource, ScopeLogs: []*logspb.ScopeLogs{{Scope: scope, LogRecords: out}},
		}})
		if err != nil {
			// Keep the old checkpoint: after a restart these lines are re-read
			// (a duplicate is better than a gap).
			c.log.Warn("file log records not accepted", "path", t.path, "err", err)
			return
		}
	}
	// Only checkpoint bytes that are fully emitted (not a buffered partial line
	// or a pending multi-line record).
	pending := int64(len(t.partial))
	if t.pending() {
		return
	}
	c.ckpt[t.path] = checkpoint{Offset: t.offset - pending, FP: t.fp, FPLen: t.fpLen}
}

func fingerprint(f *os.File, size int64) (string, int) {
	n := int(min(size, fpBytes))
	fp, err := fingerprintN(f, n)
	if err != nil {
		return "", 0
	}
	return fp, n
}

func fingerprintN(f *os.File, n int) (string, error) {
	if n <= 0 {
		return "", nil
	}
	b := make([]byte, n)
	if _, err := f.ReadAt(b, 0); err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8]), nil
}

func (c *Collector) loadCheckpoints() {
	b, err := os.ReadFile(c.ckptPath)
	if err != nil {
		return
	}
	if err := json.Unmarshal(b, &c.ckpt); err != nil {
		c.log.Warn("file checkpoints unreadable; starting fresh", "err", err)
		c.ckpt = map[string]checkpoint{}
	}
}

func (c *Collector) saveCheckpoints() {
	b, err := json.Marshal(c.ckpt)
	if err != nil {
		return
	}
	tmp := c.ckptPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		c.log.Warn("save file checkpoints", "err", err)
		return
	}
	_ = os.Rename(tmp, c.ckptPath)
}
