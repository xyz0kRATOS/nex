package exporter

import (
	"context"
	"errors"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"github.com/xyz0kRATOS/nex/internal/agent/pipeline"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpgrpc/otlptest"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

func payload(t *testing.T, n int) []byte {
	t.Helper()
	recs := make([]*logspb.LogRecord, n)
	for i := range recs {
		recs[i] = &logspb.LogRecord{Body: otlpx.StrValue("hello")}
	}
	b, err := proto.Marshal(&collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		Resource:  &resourcepb.Resource{Attributes: []*commonpb.KeyValue{otlpx.Str("service.name", "t")}},
		ScopeLogs: []*logspb.ScopeLogs{{LogRecords: recs}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestExportWithTokenAndZstd(t *testing.T) {
	srv, err := otlptest.Start("127.0.0.1:0", "s3cret")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	exp, err := New(config.AgentServer{Endpoint: srv.Addr, Token: "s3cret", Insecure: true}, "nex-agent/test")
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := exp.Export(ctx, pipeline.Logs, payload(t, 3)); err != nil {
		t.Fatal(err)
	}
	c := srv.Counts()
	if c.LogRecords != 3 || c.Compressions["zstd"] != 1 {
		t.Fatalf("counts = %+v", c)
	}
}

func TestErrorClassification(t *testing.T) {
	srv, _ := otlptest.Start("127.0.0.1:0", "right")
	defer srv.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	bad, _ := New(config.AgentServer{Endpoint: srv.Addr, Token: "wrong", Insecure: true}, "t")
	defer bad.Close()
	err := bad.Export(ctx, pipeline.Logs, payload(t, 1))
	var pe pipeline.PermanentError
	if err == nil || errors.As(err, &pe) {
		t.Fatalf("auth failure should be retryable, got %v", err)
	}

	good, _ := New(config.AgentServer{Endpoint: srv.Addr, Token: "right", Insecure: true}, "t")
	defer good.Close()
	srv.Fail(codes.InvalidArgument)
	if err := good.Export(ctx, pipeline.Logs, payload(t, 1)); !errors.As(err, &pe) {
		t.Fatalf("InvalidArgument should be permanent, got %v", err)
	}
	srv.Fail(codes.Unavailable)
	if err := good.Export(ctx, pipeline.Logs, payload(t, 1)); err == nil || errors.As(err, &pe) {
		t.Fatalf("Unavailable should be retryable, got %v", err)
	}
}

func TestUnreachableServerIsRetryable(t *testing.T) {
	exp, _ := New(config.AgentServer{Endpoint: "127.0.0.1:1", Insecure: true}, "t")
	defer exp.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := exp.Export(ctx, pipeline.Logs, payload(t, 1))
	var pe pipeline.PermanentError
	if err == nil || errors.As(err, &pe) {
		t.Fatalf("want retryable error, got %v", err)
	}
}
