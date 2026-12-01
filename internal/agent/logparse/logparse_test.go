package logparse

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"

	logspb "go.opentelemetry.io/proto/otlp/logs/v1"

	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

func TestParseText(t *testing.T) {
	cases := []struct {
		line   string
		sev    string
		traceH string
		spanH  string
	}{
		{"2026-12-01T10:00:00Z ERROR payment declined trace_id=4bf92f3577b34da6a3ce929d0e0e4736 span_id=00f067aa0ba902b7", "ERROR", "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"},
		{"time=2026-12-01 level=warn msg=\"slow query\"", "WARN", "", ""},
		{"[INFO] server started on :8080", "INFO", "", ""},
		{"I'm just a message about information", "", "", ""}, // "information" as a word is not a level token here
		{"panic: runtime error: index out of range", "FATAL", "", ""},
		{"traceparent: 00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01 handled", "", "0af7651916cd43dd8448eb211c80319c", "b7ad6b7169203331"},
		{"trace_id=00000000000000000000000000000000 zero id ignored", "", "", ""},
		{"Traceback (most recent call last):\n  File \"x.py\"\nValueError: boom", "ERROR", "", ""},
	}
	for _, c := range cases {
		r := Parse(c.line)
		if r.SeverityText != c.sev || hex.EncodeToString(r.TraceID) != c.traceH || hex.EncodeToString(r.SpanID) != c.spanH {
			t.Errorf("Parse(%q) = %s; want sev=%q trace=%q span=%q", c.line, r, c.sev, c.traceH, c.spanH)
		}
		if r.Body != c.line {
			t.Errorf("text body must be the full line, got %q", r.Body)
		}
	}
}

func TestParseJSON(t *testing.T) {
	line := `{"time":"2026-12-01T10:00:00.5Z","level":"error","msg":"charge failed","trace_id":"4BF92F3577B34DA6A3CE929D0E0E4736","span_id":"00f067aa0ba902b7","amount":12.5,"user":"u1","retries":3,"ok":false,"ctx":{"a":1}}`
	r := Parse(line)
	if r.Body != "charge failed" || r.Severity != logspb.SeverityNumber_SEVERITY_NUMBER_ERROR {
		t.Fatalf("got %s", r)
	}
	if hex.EncodeToString(r.TraceID) != "4bf92f3577b34da6a3ce929d0e0e4736" || len(r.SpanID) != 8 {
		t.Fatalf("ids: %x %x", r.TraceID, r.SpanID)
	}
	if !r.Time.Equal(time.Date(2026, 12, 1, 10, 0, 0, 5e8, time.UTC)) {
		t.Fatalf("time = %v", r.Time)
	}
	if otlpx.Get(r.Attrs, "user") != "u1" || otlpx.Get(r.Attrs, "ctx") != `{"a":1}` || otlpx.Has(r.Attrs, "msg") {
		t.Fatalf("attrs = %v", r.Attrs)
	}

	// pino numeric level, no msg: body stays the full line.
	r = Parse(`{"level":50,"pid":1}`)
	if r.SeverityText != "ERROR" || r.Body != `{"level":50,"pid":1}` {
		t.Fatalf("pino: %s", r)
	}
	// Not JSON despite braces.
	if r := Parse(`{not json}`); r.Body != `{not json}` {
		t.Fatal("invalid JSON should fall back to text")
	}
}

func TestToOTLP(t *testing.T) {
	obs := time.Unix(100, 0)
	lr := Parse("ERROR x").ToOTLP(time.Time{}, obs, otlpx.Str("log.iostream", "stderr"))
	if lr.TimeUnixNano != uint64(obs.UnixNano()) || lr.SeverityText != "ERROR" || otlpx.Get(lr.Attributes, "log.iostream") != "stderr" {
		t.Fatalf("got %v", lr)
	}
}

func join(lines ...string) []string {
	j := NewJoiner()
	var out []string
	for _, l := range lines {
		for _, d := range j.Add(Line{Text: l}) {
			out = append(out, d.Text)
		}
	}
	for _, d := range j.Flush() {
		out = append(out, d.Text)
	}
	return out
}

func TestJoinerStackTraces(t *testing.T) {
	java := join(
		"2026-12-01 ERROR request failed",
		"java.lang.IllegalStateException: boom",
		"\tat com.x.Foo.bar(Foo.java:10)",
		"Caused by: java.io.IOException",
		"\t... 3 more",
		"2026-12-01 INFO next",
	)
	// The exception line itself isn't indented; Java traces put the message on
	// the first line, so only indented/Caused-by lines are joined.
	if len(java) != 3 || !strings.Contains(java[1], "Caused by") || java[2] != "2026-12-01 INFO next" {
		t.Fatalf("java: %q", java)
	}

	goPanic := join(
		"panic: runtime error: invalid memory address",
		"",
		"goroutine 1 [running]:",
		"main.main()",
		"\t/app/main.go:12 +0x1d",
		"exit status 2",
		"2026-12-01T10:00:00Z INFO restarted",
	)
	if len(goPanic) != 2 || !strings.Contains(goPanic[0], "main.main()") || !strings.Contains(goPanic[0], "exit status 2") {
		t.Fatalf("go panic: %q", goPanic)
	}

	py := join(
		"Traceback (most recent call last):",
		`  File "app.py", line 3, in <module>`,
		"ValueError: bad",
		"INFO: next request",
	)
	if len(py) != 2 || !strings.HasSuffix(py[0], "ValueError: bad") {
		t.Fatalf("python: %q", py)
	}

	plain := join("a", "b", "c")
	if len(plain) != 3 {
		t.Fatalf("plain lines must not merge: %q", plain)
	}
}

func TestJoinerLimits(t *testing.T) {
	j := &Joiner{MaxLines: 3, MaxBytes: 1 << 20}
	var done int
	done += len(j.Add(Line{Text: "start"}))
	for range 5 {
		done += len(j.Add(Line{Text: "  more"}))
	}
	done += len(j.Flush())
	if done != 2 { // 3 lines, then a new record with the remaining 3
		t.Fatalf("records = %d", done)
	}
}
