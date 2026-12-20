package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"

	"github.com/xyz0kRATOS/nex/internal/agent/logparse"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

const (
	flushEvery   = 250 * time.Millisecond
	idleJoin     = 300 * time.Millisecond // a pending multi-line record is complete after this much silence
	maxBatch     = 500
	maxLineBytes = 64 << 10
)

type rawLine struct {
	stream string // stdout | stderr
	ts     time.Time
	text   string
}

var streamAttr = map[string]*commonpb.KeyValue{
	"stdout": otlpx.Str("log.iostream", "stdout"),
	"stderr": otlpx.Str("log.iostream", "stderr"),
}

// follow tails one container's logs until ctx is cancelled or the stream ends.
func (c *Collector) follow(ctx context.Context, ct *container) {
	since := c.since(ct)
	body, err := c.cli.Logs(ctx, ct.id, since)
	if err != nil {
		if ctx.Err() == nil {
			c.log.Debug("container logs", "container", ct.name, "err", err)
		}
		return
	}
	defer body.Close()

	lines := make(chan rawLine, 256)
	go func() {
		defer close(lines)
		var rerr error
		if ct.tty {
			rerr = readRaw(body, "stdout", lines)
		} else {
			rerr = readMultiplexed(body, lines)
		}
		if rerr != nil && ctx.Err() == nil && !errors.Is(rerr, io.EOF) {
			c.log.Debug("container log stream ended", "container", ct.name, "err", rerr)
		}
	}()

	joiners := map[string]*logparse.Joiner{"stdout": logparse.NewJoiner(), "stderr": logparse.NewJoiner()}
	lastLine := map[string]time.Time{}
	var batch []*logspb.LogRecord
	var newest time.Time

	emit := func(stream string, done []logparse.Line) {
		now := time.Now()
		for _, l := range done {
			batch = append(batch, logparse.ParseAs(ct.format, l.Text).ToOTLP(l.Time, now, streamAttr[stream]))
			if l.Time.After(newest) {
				newest = l.Time
			}
		}
	}
	flush := func() {
		if len(batch) == 0 {
			return
		}
		rl := []*logspb.ResourceLogs{{Resource: ct.resource, ScopeLogs: []*logspb.ScopeLogs{{Scope: logScope, LogRecords: batch}}}}
		batch = nil
		// Blocks under backpressure; Docker buffers the container's output meanwhile.
		if err := c.sink.AddLogs(ctx, rl); err == nil {
			c.ckpt.set(ct.id, newest)
		}
	}

	tick := time.NewTicker(flushEvery)
	defer tick.Stop()
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				for s, j := range joiners {
					emit(s, j.Flush())
				}
				flush()
				return
			}
			if !since.IsZero() && !l.ts.After(since) {
				continue // already shipped before a restart
			}
			lastLine[l.stream] = time.Now()
			emit(l.stream, joiners[l.stream].Add(logparse.Line{Text: l.text, Time: l.ts}))
			if len(batch) >= maxBatch {
				flush()
			}
		case <-tick.C:
			for s, j := range joiners {
				if j.Pending() && time.Since(lastLine[s]) >= idleJoin {
					emit(s, j.Flush())
				}
			}
			flush()
		case <-ctx.Done():
			return
		}
	}
}

// since decides where to resume: the checkpoint if there is one; the
// container's start if it started after the agent (capture startup logs);
// otherwise now (don't replay history on first install).
func (c *Collector) since(ct *container) time.Time {
	if t, ok := c.ckpt.get(ct.id); ok {
		return t
	}
	if !ct.startedAt.IsZero() && ct.startedAt.After(c.started.Add(-10*time.Second)) {
		return ct.startedAt.Add(-time.Second)
	}
	return time.Now()
}

// readMultiplexed demultiplexes Docker's stdout/stderr framing: each frame is
// an 8-byte header (stream type, 3 zero bytes, big-endian payload length)
// followed by the payload.
func readMultiplexed(r io.Reader, out chan<- rawLine) error {
	br := bufio.NewReaderSize(r, 32<<10)
	var hdr [8]byte
	partial := map[string]*bytes.Buffer{"stdout": {}, "stderr": {}}
	buf := make([]byte, 0, 4096)
	for {
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return err
		}
		stream := "stdout"
		if hdr[0] == 2 {
			stream = "stderr"
		}
		n := binary.BigEndian.Uint32(hdr[4:])
		if n > 16<<20 {
			return fmt.Errorf("log frame too large: %d bytes", n)
		}
		if cap(buf) < int(n) {
			buf = make([]byte, n)
		}
		buf = buf[:n]
		if _, err := io.ReadFull(br, buf); err != nil {
			return err
		}
		splitLines(partial[stream], buf, stream, out)
	}
}

// readRaw handles TTY containers, whose output is not multiplexed.
func readRaw(r io.Reader, stream string, out chan<- rawLine) error {
	var partial bytes.Buffer
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			splitLines(&partial, buf[:n], stream, out)
		}
		if err != nil {
			return err
		}
	}
}

// splitLines appends data to partial and emits each complete line. Lines are
// "<RFC3339Nano timestamp> <text>" because logs are requested with timestamps.
func splitLines(partial *bytes.Buffer, data []byte, stream string, out chan<- rawLine) {
	partial.Write(data)
	for {
		b := partial.Bytes()
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			if partial.Len() > maxLineBytes { // runaway line without newline
				out <- parseLine(stream, string(b))
				partial.Reset()
			}
			return
		}
		line := string(bytes.TrimRight(b[:i], "\r"))
		partial.Next(i + 1)
		out <- parseLine(stream, line)
	}
}

func parseLine(stream, line string) rawLine {
	rl := rawLine{stream: stream, text: line}
	if sp := bytes.IndexByte([]byte(line), ' '); sp > 0 {
		if t, err := time.Parse(time.RFC3339Nano, line[:sp]); err == nil {
			rl.ts, rl.text = t, line[sp+1:]
		}
	}
	if rl.ts.IsZero() {
		rl.ts = time.Now()
	}
	if len(rl.text) > maxLineBytes {
		rl.text = rl.text[:maxLineBytes]
	}
	return rl
}

// checkpoints remembers the newest shipped log timestamp per container so a
// restarted agent resumes without duplicates or gaps.
type checkpoints struct {
	path  string
	mu    sync.Mutex
	m     map[string]time.Time
	dirty bool
}

func newCheckpoints(path string) *checkpoints {
	return &checkpoints{path: path, m: map[string]time.Time{}}
}

func (c *checkpoints) load() error {
	b, err := os.ReadFile(c.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return json.Unmarshal(b, &c.m)
}

func (c *checkpoints) get(id string) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.m[id]
	return t, ok
}

func (c *checkpoints) set(id string, t time.Time) {
	if t.IsZero() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.After(c.m[id]) {
		c.m[id] = t
		c.dirty = true
	}
}

// retain drops checkpoints for containers that keep returns false for.
func (c *checkpoints) retain(keep func(id string) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.m {
		if !keep(id) {
			delete(c.m, id)
			c.dirty = true
		}
	}
}

func (c *checkpoints) save() error {
	c.mu.Lock()
	if !c.dirty {
		c.mu.Unlock()
		return nil
	}
	b, err := json.Marshal(c.m)
	c.dirty = false
	c.mu.Unlock()
	if err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}
