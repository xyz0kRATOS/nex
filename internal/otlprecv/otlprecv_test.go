package otlprecv

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/protobuf/proto"

	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

type fakeSink struct {
	err    error
	logs   []*collogspb.ExportLogsServiceRequest
	traces []*coltracepb.ExportTraceServiceRequest
}

func (f *fakeSink) ConsumeLogs(_ context.Context, r *collogspb.ExportLogsServiceRequest) error {
	f.logs = append(f.logs, r)
	return f.err
}

func (f *fakeSink) ConsumeMetrics(context.Context, *colmetricspb.ExportMetricsServiceRequest) error {
	return f.err
}

func (f *fakeSink) ConsumeTraces(_ context.Context, r *coltracepb.ExportTraceServiceRequest) error {
	f.traces = append(f.traces, r)
	return f.err
}

func post(t *testing.T, sink Sink, path, ct, enc string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	RegisterHTTP(mux, sink, 1<<20)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", ct)
	if enc != "" {
		req.Header.Set("Content-Encoding", enc)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func logsProto(t *testing.T) []byte {
	t.Helper()
	b, err := proto.Marshal(&collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{{Body: otlpx.StrValue("hi")}}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestHTTPProtobufAndGzip(t *testing.T) {
	sink := &fakeSink{}
	if rec := post(t, sink, "/v1/logs", "application/x-protobuf", "", logsProto(t)); rec.Code != 200 {
		t.Fatalf("protobuf: %d %s", rec.Code, rec.Body)
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(logsProto(t))
	_ = w.Close()
	if rec := post(t, sink, "/v1/logs", "application/x-protobuf", "gzip", gz.Bytes()); rec.Code != 200 {
		t.Fatalf("gzip: %d %s", rec.Code, rec.Body)
	}
	if len(sink.logs) != 2 || sink.logs[1].ResourceLogs[0].ScopeLogs[0].LogRecords[0].Body.GetStringValue() != "hi" {
		t.Fatalf("sink got %v", sink.logs)
	}
}

func TestHTTPJSONHexIDs(t *testing.T) {
	sink := &fakeSink{}
	traceID := "5b8efff798038103d269b633813fc60c"
	body := `{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"checkout"}}]},
	  "scopeSpans":[{"spans":[{"traceId":"` + traceID + `","spanId":"eee19b7ec3c1b174","name":"GET /cart","kind":2,
	  "startTimeUnixNano":"1544712660000000000","endTimeUnixNano":"1544712661000000000"}]}]}]}`
	rec := post(t, sink, "/v1/traces", "application/json", "", []byte(body))
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("json: %d %s", rec.Code, rec.Body)
	}
	span := sink.traces[0].ResourceSpans[0].ScopeSpans[0].Spans[0]
	if hex.EncodeToString(span.TraceId) != traceID || span.Name != "GET /cart" {
		t.Fatalf("span = %v", span)
	}
}

func TestHTTPErrors(t *testing.T) {
	cases := []struct {
		name     string
		sinkErr  error
		ct, body string
		want     int
	}{
		{"bad content type", nil, "text/plain", "x", http.StatusUnsupportedMediaType},
		{"bad protobuf", nil, "application/x-protobuf", "\xff\xff\xff", http.StatusBadRequest},
		{"bad hex id", nil, "application/json", `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"zz"}]}]}]}`, http.StatusBadRequest},
		{"busy", ErrBusy, "application/x-protobuf", "", http.StatusTooManyRequests},
		{"unauthenticated", ErrUnauthenticated, "application/x-protobuf", "", http.StatusUnauthorized},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := "/v1/logs"
			if strings.Contains(c.body, "resourceSpans") {
				path = "/v1/traces"
			}
			rec := post(t, &fakeSink{err: c.sinkErr}, path, c.ct, "", []byte(c.body))
			if rec.Code != c.want {
				t.Fatalf("got %d (%s), want %d", rec.Code, rec.Body, c.want)
			}
			if c.want == http.StatusTooManyRequests && rec.Header().Get("Retry-After") == "" {
				t.Fatal("429 without Retry-After")
			}
		})
	}
}

func TestHTTPBodyLimit(t *testing.T) {
	mux := http.NewServeMux()
	RegisterHTTP(mux, &fakeSink{}, 10)
	req := httptest.NewRequest(http.MethodPost, "/v1/logs", bytes.NewReader(make([]byte, 100)))
	req.Header.Set("Content-Type", "application/x-protobuf")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d", rec.Code)
	}
}
