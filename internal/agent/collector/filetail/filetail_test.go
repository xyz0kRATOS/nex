package filetail

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

type sink struct {
	mu   sync.Mutex
	recs []string
	svc  []string
}

func (s *sink) AddLogs(_ context.Context, rl []*logspb.ResourceLogs) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range rl {
		for _, sl := range r.ScopeLogs {
			for _, lr := range sl.LogRecords {
				s.recs = append(s.recs, lr.Body.GetStringValue())
				s.svc = append(s.svc, otlpx.Get(r.Resource.Attributes, "service.name"))
			}
		}
	}
	return nil
}

func (s *sink) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.recs
	s.recs, s.svc = nil, nil
	return r
}

func write(t *testing.T, p, s string) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
}

func newCollector(t *testing.T, s Sink, dataDir string, cfgs ...config.FileCollector) *Collector {
	t.Helper()
	c := New(cfgs, s, nil, dataDir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.loadCheckpoints()
	return c
}

// step runs one scan + poll cycle with a final flush, like Run does over time.
func step(c *Collector) {
	ctx := context.Background()
	c.scan()
	c.initial = false
	for _, f := range c.files {
		c.poll(ctx, f)
	}
	for _, f := range c.files {
		c.readAll(ctx, f, true)
	}
}

func eq(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestExistingFileStartsAtEndNewFileFromStart(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.log")
	write(t, old, "history 1\nhistory 2\n")
	s := &sink{}
	c := newCollector(t, s, t.TempDir(), config.FileCollector{Include: []string{filepath.Join(dir, "*.log")}, Service: "api"})
	step(c)
	eq(t, s.take()) // pre-existing content is not replayed

	write(t, old, "fresh\n")
	write(t, filepath.Join(dir, "new.log"), "from the start\n")
	step(c)
	got := s.take()
	if len(got) != 2 || !strings.Contains(strings.Join(got, ","), "fresh") || !strings.Contains(strings.Join(got, ","), "from the start") {
		t.Fatalf("got %q", got)
	}
}

func TestMultilineAndPartialLines(t *testing.T) {
	dir := t.TempDir()
	s := &sink{}
	c := newCollector(t, s, t.TempDir(), config.FileCollector{Include: []string{filepath.Join(dir, "*.log")}})
	step(c)
	p := filepath.Join(dir, "app.log")
	write(t, p, "ERROR boom\n\tat a.b(C.java:1)\n\tat d.e(F.java:2)\nINFO ok\npart")
	c.scan()
	for _, f := range c.files {
		c.poll(context.Background(), f) // no final flush: the trailing partial line stays buffered
	}
	eq(t, s.take(), "ERROR boom\n\tat a.b(C.java:1)\n\tat d.e(F.java:2)")
	write(t, p, "ial line\n")
	step(c)
	s.mu.Lock()
	svc := append([]string(nil), s.svc...)
	s.mu.Unlock()
	eq(t, s.take(), "INFO ok", "partial line")
	if len(svc) == 0 || svc[0] != "app" {
		t.Fatalf("default service should be the file name, got %q", svc)
	}
}

func TestRotationByRename(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "svc.log")
	s := &sink{}
	c := newCollector(t, s, t.TempDir(), config.FileCollector{Include: []string{p}})
	step(c) // file doesn't exist yet
	write(t, p, "a\n")
	step(c)
	eq(t, s.take(), "a")

	write(t, p, "b\n") // written just before rotation
	if err := os.Rename(p, p+".1"); err != nil {
		t.Fatalf("rename while tailing (must work on Windows too): %v", err)
	}
	write(t, p, "c\n")
	step(c)
	step(c) // second cycle picks up the replacement if the first only drained the old file
	eq(t, s.take(), "b", "c")
}

func TestCopyTruncate(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "svc.log")
	s := &sink{}
	c := newCollector(t, s, t.TempDir(), config.FileCollector{Include: []string{p}})
	step(c)
	write(t, p, "one\ntwo\n")
	step(c)
	eq(t, s.take(), "one", "two")
	if err := os.Truncate(p, 0); err != nil {
		t.Fatal(err)
	}
	write(t, p, "x\n")
	step(c)
	eq(t, s.take(), "x")
}

func TestResumeFromCheckpoint(t *testing.T) {
	dir, data := t.TempDir(), t.TempDir()
	p := filepath.Join(dir, "svc.log")
	cfg := config.FileCollector{Include: []string{p}}

	s1 := &sink{}
	c1 := newCollector(t, s1, data, cfg)
	step(c1)
	write(t, p, strings.Repeat("padding line to exceed the fingerprint size\n", 40)+"first\n")
	step(c1)
	if n := len(s1.take()); n != 41 {
		t.Fatalf("first run read %d lines", n)
	}
	for _, f := range c1.files {
		_ = f.f.Close()
	}
	c1.saveCheckpoints()

	write(t, p, "second\n") // written while the agent was down
	s2 := &sink{}
	c2 := newCollector(t, s2, data, cfg)
	step(c2)
	eq(t, s2.take(), "second")
}

func TestExclude(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a.log"), "")
	write(t, filepath.Join(dir, "a.log.gz"), "")
	s := &sink{}
	c := newCollector(t, s, t.TempDir(), config.FileCollector{Include: []string{filepath.Join(dir, "*")}, Exclude: []string{"*.gz"}})
	c.scan()
	if len(c.files) != 1 {
		t.Fatalf("tracking %d files, want 1", len(c.files))
	}
	for _, f := range c.files {
		_ = f.f.Close()
	}
}

// prefixDecoder is a toy container-runtime framing: "<stream> <P|F> <text>"
// (stdout only buffers partial lines; enough for the test).
type prefixDecoder struct{ partial string }

func (d *prefixDecoder) Decode(line string) (Decoded, bool) {
	stream, rest, _ := strings.Cut(line, " ")
	tag, text, _ := strings.Cut(rest, " ")
	if stream != "stdout" {
		return Decoded{Text: text, Stream: stream}, true
	}
	if tag == "P" {
		d.partial += text
		return Decoded{}, false
	}
	text, d.partial = d.partial+text, ""
	return Decoded{Text: text, Stream: stream}, true
}

func (d *prefixDecoder) Flush() (Decoded, bool) {
	if d.partial == "" {
		return Decoded{}, false
	}
	t := d.partial
	d.partial = ""
	return Decoded{Text: t, Stream: "stdout"}, true
}

func (d *prefixDecoder) Pending() bool { return d.partial != "" }

func TestDynamicFilesWithDecoder(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "app.log")
	write(t, p, "")
	s := &sink{}
	described := 0
	c := NewDynamic(Dynamic{
		Name:           "dyn",
		CheckpointFile: "dyn.json",
		Discover:       func() []string { return []string{p} },
		Describe: func(path string) (*resourcepb.Resource, string, []*commonpb.KeyValue) {
			described++
			return &resourcepb.Resource{Attributes: []*commonpb.KeyValue{otlpx.Str("service.name", "dyn-svc")}}, "", nil
		},
		NewDecoder: func(string) Decoder { return &prefixDecoder{} },
	}, s, nil, dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if c.Name() != "dyn" {
		t.Fatal(c.Name())
	}
	step(c)
	write(t, p, "stdout P hel\nstderr F oops\nstdout F lo\nstdout P tail")
	step(c)
	s.mu.Lock()
	svc := append([]string(nil), s.svc...)
	s.mu.Unlock()
	// Per-stream joining: stdout's split line is re-joined around stderr's.
	eq(t, s.take(), "hello", "oops", "tail")
	if described == 0 || len(svc) == 0 || svc[0] != "dyn-svc" {
		t.Fatalf("Describe not used: %v", svc)
	}
	c.saveCheckpoints()
	if _, err := os.Stat(filepath.Join(dir, "dyn.json")); err != nil {
		t.Fatalf("checkpoint file: %v", err)
	}
}
