package kubernetes

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xyz0kRATOS/nex/internal/agent/collector/filetail"
)

// maxLineBytes caps one re-joined log line (as the file and Docker collectors do).
const maxLineBytes = 64 << 10

// LogRef identifies the container a log file belongs to.
type LogRef struct {
	Namespace string
	Pod       string
	UID       string
	Container string
	Restart   int // the <n> in <n>.log: the container's restart count
}

// ParseLogPath parses <root>/<namespace>_<pod>_<uid>/<container>/<n>.log, the
// layout the kubelet uses for every container runtime.
func ParseLogPath(root, path string) (LogRef, bool) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return LogRef{}, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 3 || parts[0] == ".." {
		return LogRef{}, false
	}
	podDir := strings.Split(parts[0], "_")
	if len(podDir) != 3 || podDir[0] == "" || podDir[1] == "" || podDir[2] == "" {
		return LogRef{}, false
	}
	base, ok := strings.CutSuffix(parts[2], ".log")
	if !ok {
		return LogRef{}, false
	}
	n, err := strconv.Atoi(base)
	if err != nil || n < 0 || parts[1] == "" {
		return LogRef{}, false
	}
	return LogRef{Namespace: podDir[0], Pod: podDir[1], UID: podDir[2], Container: parts[1], Restart: n}, true
}

// DiscoverLogs lists current container log files under root. Rotated files
// (0.log.20240101-120000, .gz) do not match.
func DiscoverLogs(root string, skip func(LogRef) bool) []string {
	matches, _ := filepath.Glob(filepath.Join(root, "*_*_*", "*", "*.log"))
	out := matches[:0]
	for _, p := range matches {
		ref, ok := ParseLogPath(root, p)
		if !ok || (skip != nil && skip(ref)) {
			continue
		}
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Runtime log formats.
const (
	formatUnknown = iota
	formatCRI
	formatDocker
)

// decoder unwraps container runtime log lines. CRI runtimes (containerd,
// CRI-O) write "<RFC3339Nano> <stream> <P|F> <text>", splitting long lines
// into P(artial) pieces ended by an F(ull) one. Docker's json-file driver
// (cri-dockerd) writes {"log":"text\n","stream":"stdout","time":"..."}, where
// a "log" without a trailing newline is a partial piece. The format is
// detected from the first line.
type decoder struct {
	format  int
	partial map[string]*pending // by stream
}

type pending struct {
	text strings.Builder
	ts   time.Time
}

// NewDecoder returns a decoder for one container log file.
func NewDecoder() filetail.Decoder { return &decoder{partial: map[string]*pending{}} }

// Decode implements filetail.Decoder.
func (d *decoder) Decode(line string) (filetail.Decoded, bool) {
	if d.format == formatUnknown {
		d.format = formatCRI
		if strings.HasPrefix(line, "{") {
			d.format = formatDocker
		}
	}
	var (
		ts      time.Time
		stream  string
		text    string
		partial bool
		ok      bool
	)
	if d.format == formatDocker {
		ts, stream, text, partial, ok = parseDockerJSON(line)
	} else {
		ts, stream, text, partial, ok = ParseCRI(line)
	}
	if !ok {
		// Not in the expected framing: pass it through rather than lose it.
		return filetail.Decoded{Text: line}, true
	}
	p := d.partial[stream]
	if partial {
		if p == nil {
			p = &pending{ts: ts}
			d.partial[stream] = p
		}
		appendCapped(&p.text, text)
		return filetail.Decoded{}, false
	}
	if p != nil {
		appendCapped(&p.text, text)
		text, ts = p.text.String(), p.ts
		delete(d.partial, stream)
	}
	return filetail.Decoded{Text: text, Time: ts, Stream: stream}, true
}

func appendCapped(b *strings.Builder, s string) {
	if room := maxLineBytes - b.Len(); room > 0 {
		if len(s) > room {
			s = s[:room]
		}
		b.WriteString(s)
	}
}

// Flush implements filetail.Decoder.
func (d *decoder) Flush() (filetail.Decoded, bool) {
	for _, stream := range []string{"stderr", "stdout"} {
		if p, ok := d.partial[stream]; ok {
			delete(d.partial, stream)
			return filetail.Decoded{Text: p.text.String(), Time: p.ts, Stream: stream}, true
		}
	}
	for stream, p := range d.partial {
		delete(d.partial, stream)
		return filetail.Decoded{Text: p.text.String(), Time: p.ts, Stream: stream}, true
	}
	return filetail.Decoded{}, false
}

// Pending implements filetail.Decoder.
func (d *decoder) Pending() bool { return len(d.partial) > 0 }

// ParseCRI parses one CRI log line: "<RFC3339Nano> <stream> <tags> <text>",
// where the first tag is P (partial) or F (full).
func ParseCRI(line string) (ts time.Time, stream, text string, partial, ok bool) {
	tsS, rest, ok1 := strings.Cut(line, " ")
	stream, rest, ok2 := strings.Cut(rest, " ")
	if !ok1 || !ok2 {
		return time.Time{}, "", "", false, false
	}
	t, err := time.Parse(time.RFC3339Nano, tsS)
	if err != nil || (stream != "stdout" && stream != "stderr") {
		return time.Time{}, "", "", false, false
	}
	tags, text, _ := strings.Cut(rest, " ")
	tag, _, _ := strings.Cut(tags, ":")
	switch tag {
	case "P":
		return t, stream, text, true, true
	case "F":
		return t, stream, text, false, true
	default:
		// Very old runtimes wrote no tag: the rest is the message.
		return t, stream, rest, false, true
	}
}

type dockerLine struct {
	Log    string `json:"log"`
	Stream string `json:"stream"`
	Time   string `json:"time"`
}

func parseDockerJSON(line string) (ts time.Time, stream, text string, partial, ok bool) {
	var dl dockerLine
	if err := json.Unmarshal([]byte(line), &dl); err != nil || dl.Stream == "" {
		return time.Time{}, "", "", false, false
	}
	ts, _ = time.Parse(time.RFC3339Nano, dl.Time)
	text, complete := strings.CutSuffix(dl.Log, "\n")
	text = strings.TrimSuffix(text, "\r")
	return ts, dl.Stream, text, !complete, true
}
