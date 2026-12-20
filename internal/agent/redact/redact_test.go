package redact

import (
	"fmt"
	"strings"
	"testing"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

func defaults(t testing.TB) *Redactor {
	t.Helper()
	r, err := New(config.Default().Agent.Redaction)
	if err != nil || r == nil {
		t.Fatalf("New: %v %v", r, err)
	}
	return r
}

func all(t testing.TB) *Redactor {
	t.Helper()
	c := config.Default().Agent.Redaction
	c.Emails, c.IPv4 = true, true
	r, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDisabled(t *testing.T) {
	r, err := New(config.RedactionConfig{})
	if err != nil || r != nil {
		t.Fatalf("disabled config should yield nil redactor, got %v %v", r, err)
	}
	// A nil redactor is a no-op.
	if got := r.String("password=x"); got != "password=x" {
		t.Fatal(got)
	}
	r.Logs(nil)
	r.Traces(nil)
	if r.Count() != 0 {
		t.Fatal("count")
	}
	if r, _ := New(config.RedactionConfig{Enabled: true}); r != nil {
		t.Fatal("no rules should yield nil")
	}
}

func TestRulesPositive(t *testing.T) {
	r := all(t)
	cases := []struct{ in, want string }{
		{"login password=hunter2 ok", "login password=[REDACTED:password] ok"},
		{`{"user":"bob","password":"hunter 2"}`, `{"user":"bob","password":"[REDACTED:password]"}`},
		{"DB_PASSWD: s3cr3t", "DB_PASSWD: [REDACTED:password]"},
		{"client_secret='abc123'", "client_secret='[REDACTED:password]'"},
		{"connect postgres://app:Sup3rS3cret@db:5432/x", "connect postgres://app:[REDACTED:password]@db:5432/x"},
		{"Authorization: Bearer abcdefghijklmnop.qrs", "Authorization: Bearer [REDACTED:token]"},
		{"auth Basic dXNlcjpwYXNzd29yZA==", "auth Basic [REDACTED:token]"},
		{"GET /cb?access_token=abc.def&x=1", "GET /cb?access_token=[REDACTED:token]&x=1"},
		{"api_key: 12345abcdef", "api_key: [REDACTED:token]"},
		{"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U end", "jwt [REDACTED:jwt] end"},
		{"key AKIAIOSFODNN7EXAMPLE used", "key [REDACTED:aws_key] used"},
		{"aws_secret_access_key=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "aws_secret_access_key=[REDACTED:aws_secret]"},
		{"token ghp_abcdefghijklmnopqrstuvwxyz0123456789 pushed", "token [REDACTED:api_key] pushed"},
		{"stripe sk_live_abcdefghijklmnop1234", "stripe [REDACTED:api_key]"},
		{"slack xoxb-1234567890-abcdefghij", "slack [REDACTED:api_key]"},
		{"google AIzaSyA1234567890abcdefghijklmnopqrstuv", "google [REDACTED:api_key]"},
		{"paid with 4111 1111 1111 1111 today", "paid with [REDACTED:card] today"},
		{"card=4111-1111-1111-1111", "card=[REDACTED:card]"},
		{"amex 378282246310005.", "amex [REDACTED:card]."},
		{"mail bob@example.com now", "mail [REDACTED:email] now"},
		{"from 192.168.1.20:443", "from [REDACTED:ipv4]:443"},
	}
	for _, c := range cases {
		if got := r.String(c.in); got != c.want {
			t.Errorf("String(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
	if r.Count() != int64(len(cases)) {
		t.Errorf("count = %d, want %d", r.Count(), len(cases))
	}
}

func TestRulesNegative(t *testing.T) {
	r := defaults(t) // emails and IPs are off by default
	for _, s := range []string{
		"GET /users/42 200 12ms",
		"bypass=1 compass: north",
		"order 4111111111111112 failed Luhn",                // Luhn fails
		"ts=1700000000123 took 1234567890123ns",             // epoch ms: starts with 1
		"id abc4111111111111111 inside a token",             // part of a word
		"trace_id=4bf92f3577b34da6a3ce929d0e0e4736",         // hex IDs
		"bob@example.com from 10.0.0.1",                     // PII is opt-in
		"the token expired, please log in",                  // no key=value
		"basic auth disabled",                               // short word after scheme
		"skipping sk-short",                                 // too short for a key
		"version 1.2.3 build 20240101",                      // numbers
		"phone +1 555-123-4567",                             // 11 digits
		"uuid 123e4567-e89b-12d3-a456-426614174000 created", // UUID
	} {
		if got := r.String(s); got != s {
			t.Errorf("false positive: %q -> %q", s, got)
		}
	}
}

func TestLuhn(t *testing.T) {
	for _, n := range []string{"4111111111111111", "5500005555555559", "378282246310005", "6011111111111117", "4012888888881881"} {
		if !luhn([]byte(n)) {
			t.Errorf("%s should pass", n)
		}
	}
	for _, n := range []string{"4111111111111112", "1234567812345678"} {
		if luhn([]byte(n)) {
			t.Errorf("%s should fail", n)
		}
	}
}

func TestCustomRules(t *testing.T) {
	c := config.RedactionConfig{Enabled: true, Custom: []config.RedactionRule{
		{Name: "customer", Pattern: `CUST-\d{6}`},
		{Name: "ssn", Pattern: `(\d{3})-\d{2}-\d{4}`, Replacement: "$1-xx-xxxx"},
	}}
	r, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.String("CUST-123456 ssn 123-45-6789"); got != "[REDACTED:customer] ssn 123-xx-xxxx" {
		t.Fatal(got)
	}
	if _, err := New(config.RedactionConfig{Enabled: true, Custom: []config.RedactionRule{{Name: "x", Pattern: "("}}}); err == nil {
		t.Fatal("bad pattern should fail")
	}
}

func TestLogsAndAttributes(t *testing.T) {
	c := config.Default().Agent.Redaction
	c.DropKeys = []string{"http.request.body"}
	c.HashKeys = []string{"user.id"}
	c.HashSalt = "s"
	r, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	shared := otlpx.Str("log.iostream", "stdout")
	sharedSecret := otlpx.Str("note", "password=abc")
	lr := &logspb.LogRecord{
		Body: otlpx.StrValue("user logged in with password=abc"),
		Attributes: []*commonpb.KeyValue{
			shared, sharedSecret,
			otlpx.Str("http.request.header.authorization", "Bearer xyz"),
			otlpx.Str("http.request.body", "{...}"),
			otlpx.Str("user.id", "42"),
			otlpx.Str("Password", ""),
			{Key: "nested", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{
				Values: []*commonpb.KeyValue{otlpx.Str("token", "t0k"), otlpx.Str("ok", "fine")},
			}}}},
			{Key: "list", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{
				Values: []*commonpb.AnyValue{otlpx.StrValue("a"), otlpx.StrValue("pwd=zz")},
			}}}},
		},
	}
	r.Logs([]*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{lr}}}}})

	if got := lr.Body.GetStringValue(); got != "user logged in with password=[REDACTED:password]" {
		t.Errorf("body = %q", got)
	}
	got := map[string]string{}
	for _, kv := range lr.Attributes {
		got[kv.Key] = kv.Value.GetStringValue()
	}
	if _, ok := got["http.request.body"]; ok {
		t.Error("dropped key still present")
	}
	if got["http.request.header.authorization"] != Mask {
		t.Errorf("authorization = %q", got["http.request.header.authorization"])
	}
	if !strings.HasPrefix(got["user.id"], "sha256:") || len(got["user.id"]) != len("sha256:")+16 {
		t.Errorf("user.id = %q", got["user.id"])
	}
	if got["Password"] != "" {
		t.Error("empty sensitive value should stay empty")
	}
	if got["note"] != "password=[REDACTED:password]" {
		t.Errorf("note = %q", got["note"])
	}
	// Shared pointers were replaced, not mutated.
	if sharedSecret.Value.GetStringValue() != "password=abc" || shared.Value.GetStringValue() != "stdout" {
		t.Error("shared attribute was mutated")
	}
	for _, kv := range lr.Attributes {
		switch kv.Key {
		case "nested":
			vals := kv.Value.GetKvlistValue().Values
			if vals[0].Value.GetStringValue() != Mask || vals[1].Value.GetStringValue() != "fine" {
				t.Errorf("nested = %v", vals)
			}
		case "list":
			if v := kv.Value.GetArrayValue().Values[1].GetStringValue(); v != "pwd=[REDACTED:password]" {
				t.Errorf("list = %q", v)
			}
		}
	}
	// Same salt and value hash identically.
	h1 := r.hashValue(otlpx.StrValue("42"))
	if h1 != got["user.id"] {
		t.Error("hash not deterministic")
	}
}

func TestTraces(t *testing.T) {
	r := defaults(t)
	sp := &tracepb.Span{
		Attributes: []*commonpb.KeyValue{otlpx.Str("db.statement", "UPDATE users SET password='x1' WHERE id=1")},
		Events:     []*tracepb.Span_Event{{Attributes: []*commonpb.KeyValue{otlpx.Str("exception.message", "bad card 4111111111111111")}}},
		Links:      []*tracepb.Span_Link{{Attributes: []*commonpb.KeyValue{otlpx.Str("api_key", "k")}}},
		Status:     &tracepb.Status{Message: "token=abc failed"},
	}
	r.Traces([]*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{sp}}}}})
	if v := sp.Attributes[0].Value.GetStringValue(); v != "UPDATE users SET password='[REDACTED:password]' WHERE id=1" {
		t.Error(v)
	}
	if v := sp.Events[0].Attributes[0].Value.GetStringValue(); v != "bad card [REDACTED:card]" {
		t.Error(v)
	}
	if v := sp.Links[0].Attributes[0].Value.GetStringValue(); v != Mask {
		t.Error(v)
	}
	if sp.Status.Message != "token=[REDACTED:token] failed" {
		t.Error(sp.Status.Message)
	}
}

func TestIndexFold(t *testing.T) {
	if indexFold("xxPaSsWoRd", "password") != 2 || indexFold("abc", "abcd") != -1 || indexFold("a", "") != 0 {
		t.Fatal("indexFold")
	}
}

// benchLines is a realistic mix: most lines carry no secrets.
var benchLines = []string{
	`192.168.1.10 - - [10/Oct/2024:13:55:36 +0000] "GET /api/orders?page=2 HTTP/1.1" 200 2326 "-" "Mozilla/5.0 (X11; Linux x86_64)"`,
	`{"level":"info","ts":"2024-10-10T13:55:36Z","msg":"order created","order_id":"ord_12345","amount":4200,"trace_id":"4bf92f3577b34da6a3ce929d0e0e4736"}`,
	`2024-10-10 13:55:36.123 UTC [1234] LOG:  duration: 12.345 ms  statement: SELECT * FROM users WHERE id = $1`,
	`level=error msg="payment failed" err="card declined" user=42 request_id=8d7e6f`,
	`INFO  [main] c.e.App - Started App in 3.21 seconds (JVM running for 3.9)`,
	`level=warn msg="login failed" password=hunter2 user=bob`,
	`Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U`,
	`charging card 4111 1111 1111 1111 for order 991`,
}

func benchRecords(n int) []*logspb.ResourceLogs {
	recs := make([]*logspb.LogRecord, n)
	for i := range recs {
		recs[i] = &logspb.LogRecord{
			Body: otlpx.StrValue(benchLines[i%len(benchLines)]),
			Attributes: []*commonpb.KeyValue{
				otlpx.Str("log.iostream", "stdout"),
				otlpx.Str("log.file.path", "/var/log/app/app.log"),
				otlpx.Str("request_id", fmt.Sprintf("req-%d", i)),
			},
		}
	}
	return []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{LogRecords: recs}}}}
}

// BenchmarkLogs measures one log record (body + 3 attributes) through the
// default rule set; ns/op is the per-event cost.
func BenchmarkLogs(b *testing.B) {
	r := defaults(b)
	batches := make([][]*logspb.ResourceLogs, 0, 64)
	for range 64 {
		batches = append(batches, benchRecords(len(benchLines)))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i += len(benchLines) {
		r.Logs(batches[(i/len(benchLines))%len(batches)])
	}
}

// BenchmarkLogsAllRules enables the opt-in PII rules too.
func BenchmarkLogsAllRules(b *testing.B) {
	r := all(b)
	batch := benchRecords(len(benchLines))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i += len(benchLines) {
		r.Logs(batch)
	}
}

func FuzzString(f *testing.F) {
	for _, l := range benchLines {
		f.Add(l)
	}
	r := all(f)
	f.Fuzz(func(_ *testing.T, s string) { _ = r.String(s) })
}

func TestIdempotent(t *testing.T) {
	r := all(t)
	for _, l := range benchLines {
		once := r.String(l)
		if twice := r.String(once); twice != once {
			t.Errorf("not idempotent:\n%q\n%q", once, twice)
		}
	}
}

// BenchmarkStringFresh redacts unredacted text every time (the real first-pass
// cost, including building replacements); ns/op is per line.
func BenchmarkStringFresh(b *testing.B) {
	for _, tc := range []struct {
		name string
		r    *Redactor
	}{{"defaults", defaults(b)}, {"all", all(b)}} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				_ = tc.r.String(benchLines[i%len(benchLines)])
			}
		})
	}
}
