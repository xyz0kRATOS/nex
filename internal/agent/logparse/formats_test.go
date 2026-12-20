package logparse

import (
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
)

func attrs(r Record) map[string]any {
	m := map[string]any{}
	for _, a := range r.Attrs {
		switch v := a.Value.Value.(type) {
		case *commonpb.AnyValue_StringValue:
			m[a.Key] = v.StringValue
		case *commonpb.AnyValue_IntValue:
			m[a.Key] = v.IntValue
		case *commonpb.AnyValue_DoubleValue:
			m[a.Key] = v.DoubleValue
		}
	}
	return m
}

func TestNginxAccess(t *testing.T) {
	line := `203.0.113.9 - alice [10/Oct/2024:13:55:36 +0200] "GET /api/orders?page=2 HTTP/1.1" 503 2326 "https://shop.example/" "Mozilla/5.0 (X11)" 0.123`
	r := ParseAs(FormatNginx, line)
	if r.Severity != logspb.SeverityNumber_SEVERITY_NUMBER_ERROR {
		t.Errorf("severity = %v", r.Severity)
	}
	want := time.Date(2024, 10, 10, 11, 55, 36, 0, time.UTC)
	if !r.Time.Equal(want) {
		t.Errorf("time = %v", r.Time)
	}
	a := attrs(r)
	for k, v := range map[string]any{
		"client.address": "203.0.113.9", "http.request.method": "GET", "url.path": "/api/orders",
		"url.query": "page=2", "network.protocol.version": "1.1", "http.response.status_code": int64(503),
		"http.response.body.size": int64(2326), "http.request.header.referer": "https://shop.example/",
		"user_agent.original": "Mozilla/5.0 (X11)", "http.server.request.duration": 0.123,
	} {
		if a[k] != v {
			t.Errorf("%s = %v, want %v", k, a[k], v)
		}
	}
	if r.Body != line {
		t.Error("body should be the original line")
	}

	// common format, 404, no duration, '-' size, rt= suffix variant.
	r = ParseAs(FormatNginx, `::1 - - [10/Oct/2024:13:55:36 +0000] "POST /login HTTP/2.0" 404 - "-" "-" rt=1.500 uct="0.001"`)
	a = attrs(r)
	if r.SeverityText != "WARN" || a["http.request.method"] != "POST" || a["http.server.request.duration"] != 1.5 {
		t.Errorf("rt variant: %s %v", r.SeverityText, a)
	}
	if _, ok := a["http.response.body.size"]; ok {
		t.Error("'-' size should be omitted")
	}
	if _, ok := a["user_agent.original"]; ok {
		t.Error("'-' user agent should be omitted")
	}
	// Garbage request line keeps status attributes but no method.
	r = ParseAs(FormatNginx, `1.2.3.4 - - [10/Oct/2024:13:55:36 +0000] "\x16\x03\x01" 400 0`)
	if a := attrs(r); a["http.response.status_code"] != int64(400) || a["http.request.method"] != nil {
		t.Errorf("garbage request: %v", a)
	}
}

func TestNginxErrorAndFallback(t *testing.T) {
	r := ParseAs(FormatNginx, `2024/01/15 10:00:00 [crit] 42#42: *7 connect() failed (111: Connection refused) while connecting to upstream`)
	if r.SeverityText != "FATAL" || attrs(r)["process.pid"] != int64(42) || r.Body[:9] != "connect()" {
		t.Errorf("error log: %+v", r)
	}
	// Unknown lines fall back to the generic parser.
	r = ParseAs(FormatNginx, `level=warn msg="something else"`)
	if r.SeverityText != "WARN" {
		t.Errorf("fallback: %+v", r)
	}
}

func TestPostgres(t *testing.T) {
	r := ParseAs(FormatPostgres, `2024-01-15 10:00:00.123 UTC [4242] ERROR:  relation "users" does not exist at character 15`)
	if r.SeverityText != "ERROR" || r.Body != `relation "users" does not exist at character 15` {
		t.Errorf("%+v", r)
	}
	if !r.Time.Equal(time.Date(2024, 1, 15, 10, 0, 0, 123e6, time.UTC)) {
		t.Errorf("time = %v", r.Time)
	}
	a := attrs(r)
	if a["process.pid"] != int64(4242) || a["db.system"] != "postgresql" || a["postgresql.level"] != "ERROR" {
		t.Errorf("attrs = %v", a)
	}

	r = ParseAs(FormatPostgres, `2024-01-15 10:00:00 +05:30 [1] app@shop LOG:  duration: 1500.5 ms  statement: SELECT 1`)
	a = attrs(r)
	if r.SeverityText != "INFO" || a["db.operation.duration"] != 1.5005 || a["db.query.text"] != "SELECT 1" {
		t.Errorf("duration line: %s %v", r.SeverityText, a)
	}
	if r.Time.UTC().Hour() != 4 {
		t.Errorf("offset time = %v", r.Time)
	}
	for line, sev := range map[string]string{
		`2024-01-15 10:00:00 CET [1] WARNING:  x`:          "WARN",
		`2024-01-15 10:00:00 UTC [1] FATAL:  x`:            "FATAL",
		`2024-01-15 10:00:00 UTC [1] PANIC:  x`:            "FATAL",
		`2024-01-15 10:00:00 UTC [1] DEBUG2:  x`:           "DEBUG",
		`2024-01-15 10:00:00 UTC [1] STATEMENT:  SELECT x`: "INFO",
	} {
		if r := ParseAs(FormatPostgres, line); r.SeverityText != sev {
			t.Errorf("%q: %s, want %s", line, r.SeverityText, sev)
		}
	}
	if r := ParseAs(FormatPostgres, `2024-01-15 10:00:00 CET [1] LOG:  x`); !r.Time.IsZero() {
		t.Error("ambiguous zone should not set time")
	}
}

func TestMySQL(t *testing.T) {
	r := ParseAs(FormatMySQL, `2024-01-15T10:00:00.123456Z 0 [Warning] [MY-010068] [Server] CA certificate ca.pem is self signed.`)
	a := attrs(r)
	if r.SeverityText != "WARN" || a["mysql.error_code"] != "MY-010068" || a["mysql.subsystem"] != "Server" || a["db.system"] != "mysql" {
		t.Errorf("%s %v", r.SeverityText, a)
	}
	if r.Body != "CA certificate ca.pem is self signed." || r.Time.Nanosecond() != 123456000 {
		t.Errorf("%+v", r)
	}
	for line, sev := range map[string]string{
		`2024-01-15T10:00:00Z 1 [System] [MY-010931] [Server] ready for connections.`: "INFO",
		`2024-01-15 10:00:00 0 [Note] InnoDB: Buffer pool(s) load completed`:          "INFO",
		`2024-01-15T10:00:00.1+01:00 7 [ERROR] [MY-012574] [InnoDB] Unable to lock`:   "ERROR",
	} {
		if r := ParseAs(FormatMySQL, line); r.SeverityText != sev || r.Time.IsZero() {
			t.Errorf("%q: %s %v", line, r.SeverityText, r.Time)
		}
	}
}

func TestRedis(t *testing.T) {
	r := ParseAs(FormatRedis, `1:M 15 Jan 2024 10:00:00.123 # WARNING Memory overcommit must be enabled!`)
	a := attrs(r)
	if r.SeverityText != "WARN" || a["redis.role"] != "master" || a["process.pid"] != int64(1) || r.Time.IsZero() {
		t.Errorf("%s %v %v", r.SeverityText, a, r.Time)
	}
	if r := ParseAs(FormatRedis, `7:S 5 Feb 2024 10:00:00.000 * Ready to accept connections`); r.SeverityText != "INFO" || attrs(r)["redis.role"] != "replica" {
		t.Errorf("%+v", r)
	}
	if r := ParseAs(FormatRedis, `7:C 5 Feb 2024 10:00:00.000 . debug`); r.SeverityText != "DEBUG" {
		t.Errorf("%+v", r)
	}
}

func TestCaddy(t *testing.T) {
	line := `{"level":"error","ts":1705312800.5,"logger":"http.log.access.log0","msg":"handled request","request":{"remote_ip":"10.0.0.1","client_ip":"203.0.113.5","proto":"HTTP/2.0","method":"GET","host":"example.com","uri":"/a%20b?x=1","headers":{}},"bytes_read":0,"duration":0.25,"size":42,"status":502,"resp_headers":{}}`
	r := ParseAs(FormatCaddy, line)
	a := attrs(r)
	for k, v := range map[string]any{
		"client.address": "203.0.113.5", "http.request.method": "GET", "server.address": "example.com",
		"url.path": "/a b", "url.query": "x=1", "http.response.status_code": int64(502),
		"http.server.request.duration": 0.25, "http.response.body.size": int64(42), "network.protocol.version": "2.0",
		"logger": "http.log.access.log0",
	} {
		if a[k] != v {
			t.Errorf("%s = %v, want %v", k, a[k], v)
		}
	}
	if _, ok := a["request"]; ok {
		t.Error("nested request should be replaced")
	}
	if r.SeverityText != "ERROR" || r.Body != "handled request" || r.Time.Unix() != 1705312800 {
		t.Errorf("%+v", r)
	}
	// Non-access JSON keeps the generic attributes.
	r = ParseAs(FormatCaddy, `{"level":"info","ts":1705312800,"logger":"tls","msg":"cleaning storage"}`)
	if r.SeverityText != "INFO" || attrs(r)["logger"] != "tls" {
		t.Errorf("%+v", r)
	}
	// Plain text falls back.
	if r := ParseAs(FormatCaddy, "ERROR boom"); r.SeverityText != "ERROR" {
		t.Errorf("%+v", r)
	}
}

func TestParseAsKeepsTraceIDs(t *testing.T) {
	r := ParseAs(FormatPostgres, `2024-01-15 10:00:00 UTC [1] LOG:  traceparent=00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01`)
	if r.TraceID == nil || r.SpanID == nil {
		t.Errorf("ids not extracted: %+v", r)
	}
	if r := ParseAs("", "INFO plain"); r.SeverityText != "INFO" {
		t.Error("empty format should use the generic parser")
	}
}
