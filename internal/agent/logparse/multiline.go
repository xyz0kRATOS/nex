package logparse

import (
	"regexp"
	"strings"
	"time"
)

// Line is one physical line with its source timestamp.
type Line struct {
	Text string
	Time time.Time
}

// Joiner merges continuation lines (stack traces, panics, tracebacks) into the
// record that started them. Feed lines with Add; call Flush when the source
// has been idle so the last record is not held forever.
type Joiner struct {
	MaxLines int // per record; further lines start a new record
	MaxBytes int

	cur     *Line
	lines   int
	inTrace bool // current record is a panic/traceback: absorb until a new record starts
}

// NewJoiner returns a joiner with sane limits.
func NewJoiner() *Joiner { return &Joiner{MaxLines: 500, MaxBytes: 64 << 10} }

// startsRecord matches lines that clearly begin a new log record.
var startsRecord = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}|\d{2}:\d{2}:\d{2}|\[|\{|time=|ts=|level=|(?i:trace|debug|info|warn|warning|error|fatal)\b|[A-Z][a-z]{2} [ \d]\d )`)

// Add consumes a line and returns any record that is now complete.
func (j *Joiner) Add(l Line) (done []Line) {
	if j.cur != nil && j.continues(l.Text) &&
		j.lines < j.MaxLines && len(j.cur.Text)+len(l.Text) < j.MaxBytes {
		j.cur.Text += "\n" + l.Text
		j.lines++
		return nil
	}
	if j.cur != nil {
		done = append(done, *j.cur)
	}
	c := l
	j.cur, j.lines = &c, 1
	j.inTrace = strings.HasPrefix(l.Text, "panic:") || strings.HasPrefix(l.Text, "fatal error:") ||
		strings.HasPrefix(l.Text, "Traceback (most recent call last)")
	return done
}

// Flush returns the pending record, if any.
func (j *Joiner) Flush() []Line {
	if j.cur == nil {
		return nil
	}
	l := *j.cur
	j.cur, j.lines, j.inTrace = nil, 0, false
	return []Line{l}
}

// Pending reports whether a record is buffered.
func (j *Joiner) Pending() bool { return j.cur != nil }

func (j *Joiner) continues(s string) bool {
	if s == "" {
		return j.inTrace
	}
	switch s[0] {
	case ' ', '\t':
		return true
	}
	if strings.HasPrefix(s, "Caused by:") || strings.HasPrefix(s, "...") {
		return true
	}
	return j.inTrace && !startsRecord.MatchString(s)
}
