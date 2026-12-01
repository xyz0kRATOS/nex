// Package logparse turns raw log lines into structured records: it detects
// severity, unpacks JSON logs, and extracts trace/span IDs so logs can be
// linked to traces. It also joins multi-line records such as stack traces.
package logparse

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"

	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// Record is a parsed log line.
type Record struct {
	Body         string
	Severity     logspb.SeverityNumber
	SeverityText string
	TraceID      []byte // 16 bytes, or nil
	SpanID       []byte // 8 bytes, or nil
	Time         time.Time
	Attrs        []*commonpb.KeyValue
}

// MaxJSONAttrs caps the attributes lifted out of one JSON log line.
const MaxJSONAttrs = 32

var (
	levelRe = regexp.MustCompile(`(?i)(?:^|[\s\[\(|:"'=])(trace|debug|dbg|info|inf|notice|warn|warning|wrn|error|err|eror|crit|critical|fatal|ftl|panic|emerg|alert|severe)(?:$|[\s\]\)|:"',])`)
	traceRe = regexp.MustCompile(`(?i)trace[_.\-]?id["']?\s*[=:]\s*["']?([0-9a-f]{32})\b`)
	spanRe  = regexp.MustCompile(`(?i)span[_.\-]?id["']?\s*[=:]\s*["']?([0-9a-f]{16})\b`)
	// W3C traceparent: version-traceid-spanid-flags
	traceparentRe = regexp.MustCompile(`\b00-([0-9a-f]{32})-([0-9a-f]{16})-[0-9a-f]{2}\b`)
)

// Parse interprets one (possibly joined multi-line) log record.
func Parse(line string) Record {
	if r, ok := parseJSON(line); ok {
		return r
	}
	r := Record{Body: line}
	head := line
	if i := strings.IndexByte(head, '\n'); i >= 0 {
		head = head[:i] // level and IDs live on the first line
	}
	if len(head) > 200 {
		head = head[:200]
	}
	switch {
	case strings.HasPrefix(line, "panic:") || strings.HasPrefix(line, "fatal error:"):
		r.Severity, r.SeverityText = logspb.SeverityNumber_SEVERITY_NUMBER_FATAL, "FATAL"
	case strings.HasPrefix(line, "Traceback (most recent call last)") || strings.HasPrefix(line, "Exception in thread"):
		r.Severity, r.SeverityText = logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, "ERROR"
	default:
		if m := levelRe.FindStringSubmatch(head); m != nil {
			r.Severity, r.SeverityText = Severity(m[1])
		}
	}
	r.TraceID, r.SpanID = extractIDs(line)
	return r
}

func extractIDs(s string) (traceID, spanID []byte) {
	if m := traceparentRe.FindStringSubmatch(s); m != nil {
		t, _ := hex.DecodeString(m[1])
		sp, _ := hex.DecodeString(m[2])
		return t, sp
	}
	if m := traceRe.FindStringSubmatch(s); m != nil {
		traceID, _ = hex.DecodeString(strings.ToLower(m[1]))
	}
	if m := spanRe.FindStringSubmatch(s); m != nil {
		spanID, _ = hex.DecodeString(strings.ToLower(m[1]))
	}
	if isZero(traceID) {
		traceID = nil
	}
	return traceID, spanID
}

func isZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return len(b) > 0
}

// Severity maps a level name to an OTel severity number and canonical text.
func Severity(level string) (logspb.SeverityNumber, string) {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "trace":
		return logspb.SeverityNumber_SEVERITY_NUMBER_TRACE, "TRACE"
	case "debug", "dbg":
		return logspb.SeverityNumber_SEVERITY_NUMBER_DEBUG, "DEBUG"
	case "info", "inf", "information", "notice":
		return logspb.SeverityNumber_SEVERITY_NUMBER_INFO, "INFO"
	case "warn", "warning", "wrn":
		return logspb.SeverityNumber_SEVERITY_NUMBER_WARN, "WARN"
	case "error", "err", "eror", "severe":
		return logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, "ERROR"
	case "crit", "critical", "fatal", "ftl", "panic", "emerg", "alert", "dpanic":
		return logspb.SeverityNumber_SEVERITY_NUMBER_FATAL, "FATAL"
	}
	return logspb.SeverityNumber_SEVERITY_NUMBER_UNSPECIFIED, ""
}

var (
	levelKeys = []string{"level", "severity", "lvl", "log.level", "levelname", "loglevel", "severity_text"}
	msgKeys   = []string{"msg", "message", "log", "event"}
	traceKeys = []string{"trace_id", "traceId", "traceid", "trace.id", "otelTraceID"}
	spanKeys  = []string{"span_id", "spanId", "spanid", "span.id", "otelSpanID"}
	timeKeys  = []string{"time", "timestamp", "ts", "@timestamp"}
)

func parseJSON(line string) (Record, bool) {
	s := strings.TrimSpace(line)
	if len(s) < 2 || s[0] != '{' || s[len(s)-1] != '}' {
		return Record{}, false
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(s), &obj); err != nil {
		return Record{}, false
	}
	r := Record{Body: line}
	used := map[string]bool{}
	take := func(keys []string) string {
		for _, k := range keys {
			if v, ok := obj[k]; ok {
				if str, ok := v.(string); ok {
					used[k] = true
					return str
				}
			}
		}
		return ""
	}
	if lvl := take(levelKeys); lvl != "" {
		r.Severity, r.SeverityText = Severity(lvl)
	} else if n, ok := obj["level"].(float64); ok { // pino/bunyan numeric levels
		used["level"] = true
		r.Severity, r.SeverityText = pinoLevel(n)
	}
	if msg := take(msgKeys); msg != "" {
		r.Body = msg
	}
	if t := take(traceKeys); len(t) == 32 {
		if b, err := hex.DecodeString(strings.ToLower(t)); err == nil && !isZero(b) {
			r.TraceID = b
		}
	}
	if sp := take(spanKeys); len(sp) == 16 {
		if b, err := hex.DecodeString(strings.ToLower(sp)); err == nil {
			r.SpanID = b
		}
	}
	if ts := take(timeKeys); ts != "" {
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			r.Time = t
		}
	}
	if r.TraceID == nil {
		r.TraceID, r.SpanID = extractIDs(r.Body)
	}

	keys := make([]string, 0, len(obj))
	for k := range obj {
		if !used[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		if len(r.Attrs) >= MaxJSONAttrs {
			break
		}
		switch v := obj[k].(type) {
		case string:
			r.Attrs = append(r.Attrs, otlpx.Str(k, v))
		case float64:
			if v == float64(int64(v)) {
				r.Attrs = append(r.Attrs, otlpx.Int(k, int64(v)))
			} else {
				r.Attrs = append(r.Attrs, &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: v}}})
			}
		case bool:
			r.Attrs = append(r.Attrs, otlpx.Bool(k, v))
		case nil:
		default:
			b, _ := json.Marshal(v)
			r.Attrs = append(r.Attrs, otlpx.Str(k, string(b)))
		}
	}
	return r, true
}

func pinoLevel(n float64) (logspb.SeverityNumber, string) {
	switch {
	case n >= 60:
		return Severity("fatal")
	case n >= 50:
		return Severity("error")
	case n >= 40:
		return Severity("warn")
	case n >= 30:
		return Severity("info")
	case n >= 20:
		return Severity("debug")
	default:
		return Severity("trace")
	}
}

// ToOTLP converts a record into an OTLP log record. observed is when the agent
// read the line; ts is the source timestamp (zero to fall back to the
// record's own or the observed time).
func (r Record) ToOTLP(ts, observed time.Time, extra ...*commonpb.KeyValue) *logspb.LogRecord {
	if ts.IsZero() {
		ts = r.Time
	}
	if ts.IsZero() {
		ts = observed
	}
	attrs := r.Attrs
	if len(extra) > 0 {
		attrs = append(append([]*commonpb.KeyValue{}, extra...), r.Attrs...)
	}
	return &logspb.LogRecord{
		TimeUnixNano:         uint64(ts.UnixNano()),       //nolint:gosec // timestamps are after 1970
		ObservedTimeUnixNano: uint64(observed.UnixNano()), //nolint:gosec // timestamps are after 1970
		SeverityNumber:       r.Severity,
		SeverityText:         r.SeverityText,
		Body:                 otlpx.StrValue(r.Body),
		Attributes:           attrs,
		TraceId:              r.TraceID,
		SpanId:               r.SpanID,
	}
}

// String is for debugging.
func (r Record) String() string {
	return fmt.Sprintf("[%s] %q trace=%x span=%x", r.SeverityText, r.Body, r.TraceID, r.SpanID)
}
