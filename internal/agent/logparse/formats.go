package logparse

import (
	"encoding/json"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"

	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// Formats with a dedicated parser. Anything else (including "" and "auto")
// uses the generic Parse.
const (
	FormatAuto     = "auto"
	FormatNginx    = "nginx"
	FormatPostgres = "postgres"
	FormatMySQL    = "mysql"
	FormatRedis    = "redis"
	FormatCaddy    = "caddy"
)

// ParseAs parses line with the parser for format, falling back to the
// generic parser when the line does not match the format.
func ParseAs(format, line string) Record {
	var (
		r  Record
		ok bool
	)
	switch format {
	case FormatNginx:
		if r, ok = parseNginxAccess(line); !ok {
			r, ok = parseNginxError(line)
		}
	case FormatPostgres:
		r, ok = parsePostgres(line)
	case FormatMySQL:
		r, ok = parseMySQL(line)
	case FormatRedis:
		r, ok = parseRedis(line)
	case FormatCaddy:
		r, ok = parseCaddy(line)
	}
	if !ok {
		return Parse(line)
	}
	if r.TraceID == nil {
		r.TraceID, r.SpanID = extractIDs(line)
	}
	return r
}

func float(k string, v float64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: v}}}
}

// httpSeverity maps a response status to a log severity.
func httpSeverity(status int) (logspb.SeverityNumber, string) {
	switch {
	case status >= 500:
		return Severity("error")
	case status >= 400:
		return Severity("warn")
	default:
		return Severity("info")
	}
}

// ------------------------------------------------------------------ nginx ---

// nginxAccessRe matches the "combined" format (and "common", which lacks the
// referer and user agent), optionally followed by extra fields such as
// $request_time or rt=/request_time= pairs.
var nginxAccessRe = regexp.MustCompile(
	`^(\S+) \S+ (\S+) \[([^\]]+)\] "([^"]*)" (\d{3}) (\d+|-)(?: "([^"]*)" "([^"]*)")?(.*)$`)

var trailingDurationRe = regexp.MustCompile(`(?:^|\s)(?:rt=|request_time=|urt=")?(\d+\.\d+)"?(?:\s|$)`)

func parseNginxAccess(line string) (Record, bool) {
	m := nginxAccessRe.FindStringSubmatch(line)
	if m == nil {
		return Record{}, false
	}
	status, _ := strconv.Atoi(m[5])
	r := Record{Body: line}
	r.Severity, r.SeverityText = httpSeverity(status)
	if t, err := time.Parse("02/Jan/2006:15:04:05 -0700", m[3]); err == nil {
		r.Time = t
	}
	r.Attrs = append(r.Attrs, otlpx.Str("client.address", m[1]))
	if method, target, proto, ok := splitRequest(m[4]); ok {
		r.Attrs = append(r.Attrs, otlpx.Str("http.request.method", method))
		path, query, _ := strings.Cut(target, "?")
		r.Attrs = append(r.Attrs, otlpx.Str("url.path", path))
		if query != "" {
			r.Attrs = append(r.Attrs, otlpx.Str("url.query", query))
		}
		if v, ok := strings.CutPrefix(proto, "HTTP/"); ok {
			r.Attrs = append(r.Attrs, otlpx.Str("network.protocol.version", v))
		}
	}
	r.Attrs = append(r.Attrs, otlpx.Int("http.response.status_code", int64(status)))
	if n, err := strconv.ParseInt(m[6], 10, 64); err == nil {
		r.Attrs = append(r.Attrs, otlpx.Int("http.response.body.size", n))
	}
	if m[7] != "" && m[7] != "-" {
		r.Attrs = append(r.Attrs, otlpx.Str("http.request.header.referer", m[7]))
	}
	if m[8] != "" && m[8] != "-" {
		r.Attrs = append(r.Attrs, otlpx.Str("user_agent.original", m[8]))
	}
	if rest := m[9]; rest != "" {
		if d := trailingDurationRe.FindStringSubmatch(rest); d != nil {
			if v, err := strconv.ParseFloat(d[1], 64); err == nil {
				r.Attrs = append(r.Attrs, float("http.server.request.duration", v))
			}
		}
	}
	return r, true
}

func splitRequest(req string) (method, target, proto string, ok bool) {
	parts := strings.Fields(req)
	if len(parts) < 2 || len(parts) > 3 {
		return "", "", "", false
	}
	for _, c := range parts[0] {
		if c < 'A' || c > 'Z' {
			return "", "", "", false
		}
	}
	if len(parts) == 3 {
		proto = parts[2]
	}
	return parts[0], parts[1], proto, true
}

var nginxErrorRe = regexp.MustCompile(`^(\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}) \[(\w+)\] (\d+)#\d+: (?:\*\d+ )?(.*)$`)

func parseNginxError(line string) (Record, bool) {
	m := nginxErrorRe.FindStringSubmatch(line)
	if m == nil {
		return Record{}, false
	}
	r := Record{Body: m[4]}
	r.Severity, r.SeverityText = Severity(m[2])
	if t, err := time.ParseInLocation("2006/01/02 15:04:05", m[1], time.Local); err == nil {
		r.Time = t
	}
	if pid, err := strconv.ParseInt(m[3], 10, 64); err == nil {
		r.Attrs = append(r.Attrs, otlpx.Int("process.pid", pid))
	}
	return r, true
}

// --------------------------------------------------------------- postgres ---

// postgresLevelRe finds the "LEVEL:  " marker after the configurable
// log_line_prefix (default '%m [%p] ').
var (
	postgresLevelRe = regexp.MustCompile(`(?:^|\s)(DEBUG[1-5]|INFO|NOTICE|WARNING|ERROR|LOG|FATAL|PANIC|DETAIL|HINT|STATEMENT|CONTEXT|QUERY|LOCATION):\s+`)
	postgresTimeRe  = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?)(?: ([A-Za-z]+|[+-]\d{2}(?::?\d{2})?))?`)
	postgresPIDRe   = regexp.MustCompile(`\[(\d+)\]`)
	postgresDurRe   = regexp.MustCompile(`^duration: (\d+(?:\.\d+)?) ms(?:\s+(?:statement|execute [^:]*): (.*))?`)
)

func parsePostgres(line string) (Record, bool) {
	head := line
	if len(head) > 256 {
		head = head[:256]
	}
	loc := postgresLevelRe.FindStringSubmatchIndex(head)
	if loc == nil {
		return Record{}, false
	}
	prefix, level, msg := line[:loc[0]], line[loc[2]:loc[3]], line[loc[1]:]
	r := Record{Body: msg}
	switch {
	case level == "LOG" || level == "DETAIL" || level == "HINT" || level == "STATEMENT" ||
		level == "CONTEXT" || level == "QUERY" || level == "LOCATION":
		r.Severity, r.SeverityText = Severity("info")
	case strings.HasPrefix(level, "DEBUG"):
		r.Severity, r.SeverityText = Severity("debug")
	default:
		r.Severity, r.SeverityText = Severity(level)
	}
	r.Attrs = append(r.Attrs, otlpx.Str("db.system", "postgresql"), otlpx.Str("postgresql.level", level))
	if m := postgresTimeRe.FindStringSubmatch(prefix); m != nil {
		r.Time = parsePGTime(m[1], m[2])
	}
	if m := postgresPIDRe.FindStringSubmatch(prefix); m != nil {
		if pid, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			r.Attrs = append(r.Attrs, otlpx.Int("process.pid", pid))
		}
	}
	if m := postgresDurRe.FindStringSubmatch(msg); m != nil {
		if ms, err := strconv.ParseFloat(m[1], 64); err == nil {
			r.Attrs = append(r.Attrs, float("db.operation.duration", ms/1000))
		}
		if m[2] != "" {
			r.Attrs = append(r.Attrs, otlpx.Str("db.query.text", m[2]))
		}
	} else if q, ok := strings.CutPrefix(msg, "statement: "); ok {
		r.Attrs = append(r.Attrs, otlpx.Str("db.query.text", q))
	}
	return r, true
}

// parsePGTime handles numeric offsets and the UTC/GMT abbreviations; other
// zone abbreviations are ambiguous, so those lines use the observed time.
func parsePGTime(ts, zone string) time.Time {
	const layout = "2006-01-02 15:04:05.999999999"
	switch {
	case zone == "UTC" || zone == "GMT":
		t, _ := time.ParseInLocation(layout, ts, time.UTC)
		return t
	case strings.HasPrefix(zone, "+") || strings.HasPrefix(zone, "-"):
		z := strings.ReplaceAll(zone, ":", "")
		if len(z) == 3 {
			z += "00"
		}
		t, _ := time.Parse(layout+" -0700", ts+" "+z)
		return t
	}
	return time.Time{}
}

// ------------------------------------------------------------------ mysql ---

// mysqlRe matches MySQL 5.7/8.x and MariaDB error log lines:
//
//	2024-01-15T10:00:00.123456Z 0 [Warning] [MY-010068] [Server] message
//	2024-01-15 10:00:00 0 [Note] message
var mysqlRe = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})?) +(\d+) \[(\w+)\] (?:\[(MY-\d+)\] )?(?:\[(\w+)\] )?(.*)$`)

func parseMySQL(line string) (Record, bool) {
	m := mysqlRe.FindStringSubmatch(line)
	if m == nil {
		return Record{}, false
	}
	r := Record{Body: m[6]}
	switch strings.ToLower(m[3]) {
	case "system", "note":
		r.Severity, r.SeverityText = Severity("info")
	default:
		r.Severity, r.SeverityText = Severity(m[3])
	}
	ts := strings.Replace(m[1], " ", "T", 1)
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		r.Time = t
	} else if t, err := time.ParseInLocation("2006-01-02T15:04:05.999999999", ts, time.Local); err == nil {
		r.Time = t
	}
	r.Attrs = append(r.Attrs, otlpx.Str("db.system", "mysql"))
	if tid, err := strconv.ParseInt(m[2], 10, 64); err == nil {
		r.Attrs = append(r.Attrs, otlpx.Int("thread.id", tid))
	}
	if m[4] != "" {
		r.Attrs = append(r.Attrs, otlpx.Str("mysql.error_code", m[4]))
	}
	if m[5] != "" {
		r.Attrs = append(r.Attrs, otlpx.Str("mysql.subsystem", m[5]))
	}
	return r, true
}

// ------------------------------------------------------------------ redis ---

// redisRe matches "pid:role dd Mon yyyy hh:mm:ss.mmm <level> message" where
// level is . (debug), - (verbose), * (notice) or # (warning).
var redisRe = regexp.MustCompile(`^(\d+):([XCSM]) (\d{1,2} \w{3} \d{4} \d{2}:\d{2}:\d{2}\.\d{3}) ([.\-*#]) (.*)$`)

var redisRoles = map[string]string{"M": "master", "S": "replica", "C": "child", "X": "sentinel"}

func parseRedis(line string) (Record, bool) {
	m := redisRe.FindStringSubmatch(line)
	if m == nil {
		return Record{}, false
	}
	r := Record{Body: m[5]}
	switch m[4] {
	case ".", "-":
		r.Severity, r.SeverityText = Severity("debug")
	case "*":
		r.Severity, r.SeverityText = Severity("info")
	default:
		r.Severity, r.SeverityText = Severity("warn")
	}
	if t, err := time.ParseInLocation("2 Jan 2006 15:04:05.000", m[3], time.Local); err == nil {
		r.Time = t
	}
	r.Attrs = append(r.Attrs, otlpx.Str("db.system", "redis"), otlpx.Str("redis.role", redisRoles[m[2]]))
	if pid, err := strconv.ParseInt(m[1], 10, 64); err == nil {
		r.Attrs = append(r.Attrs, otlpx.Int("process.pid", pid))
	}
	return r, true
}

// ------------------------------------------------------------------ caddy ---

type caddyAccess struct {
	TS      float64 `json:"ts"`
	Logger  string  `json:"logger"`
	Request *struct {
		RemoteIP string `json:"remote_ip"`
		ClientIP string `json:"client_ip"`
		Method   string `json:"method"`
		Host     string `json:"host"`
		URI      string `json:"uri"`
		Proto    string `json:"proto"`
	} `json:"request"`
	Duration *float64 `json:"duration"`
	Size     *int64   `json:"size"`
	Status   *int     `json:"status"`
}

// parseCaddy unpacks Caddy's structured JSON logs; access log entries get
// HTTP attributes in place of the nested request object.
func parseCaddy(line string) (Record, bool) {
	r, ok := parseJSON(line)
	if !ok {
		return Record{}, false
	}
	var c caddyAccess
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &c); err != nil {
		return r, true
	}
	if c.TS > 0 && r.Time.IsZero() {
		sec, frac := math.Modf(c.TS)
		r.Time = time.Unix(int64(sec), int64(frac*1e9))
	}
	if c.Request == nil || c.Status == nil {
		return r, true
	}
	attrs := r.Attrs[:0]
	for _, a := range r.Attrs {
		switch a.Key {
		case "request", "resp_headers", "ts", "status", "size", "duration":
		default:
			attrs = append(attrs, a)
		}
	}
	r.Attrs = attrs
	r.Severity, r.SeverityText = httpSeverity(*c.Status)
	q := c.Request
	client := q.ClientIP
	if client == "" {
		client = q.RemoteIP
	}
	path, query, _ := strings.Cut(q.URI, "?")
	if p, err := url.PathUnescape(path); err == nil {
		path = p
	}
	r.Attrs = append(r.Attrs,
		otlpx.Str("client.address", client),
		otlpx.Str("http.request.method", q.Method),
		otlpx.Str("server.address", q.Host),
		otlpx.Str("url.path", path),
		otlpx.Int("http.response.status_code", int64(*c.Status)),
	)
	if query != "" {
		r.Attrs = append(r.Attrs, otlpx.Str("url.query", query))
	}
	if v, ok := strings.CutPrefix(q.Proto, "HTTP/"); ok {
		r.Attrs = append(r.Attrs, otlpx.Str("network.protocol.version", v))
	}
	if c.Duration != nil {
		r.Attrs = append(r.Attrs, float("http.server.request.duration", *c.Duration))
	}
	if c.Size != nil {
		r.Attrs = append(r.Attrs, otlpx.Int("http.response.body.size", *c.Size))
	}
	return r, true
}
