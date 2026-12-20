package receiver

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/xyz0kRATOS/nex/internal/agent/exporter"
	"github.com/xyz0kRATOS/nex/internal/agent/pipeline"
	"github.com/xyz0kRATOS/nex/internal/agent/spool"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpgrpc/otlptest"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// TestEndToEnd sends OTLP over gRPC and HTTP into the receiver and checks it
// arrives at a server, enriched with host attributes, through the full
// pipeline and exporter.
func TestEndToEnd(t *testing.T) {
	sink, err := otlptest.Start("127.0.0.1:0", "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Stop()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	exp, _ := exporter.New(config.AgentServer{Endpoint: sink.Addr, Token: "tok", Insecure: true}, "test")
	sp, _ := spool.Open(t.TempDir(), 1<<20)
	pipe := pipeline.New(pipeline.Config{MaxItems: 100, MaxWait: 20 * time.Millisecond}, exp, sp, log)

	cfg := config.AgentOTLPReceiver{Enabled: true, GRPCListen: freePort(t), HTTPListen: freePort(t)}
	defaults := []*commonpb.KeyValue{otlpx.Str("host.name", "box-1"), otlpx.Str("service.name", "fallback")}
	recv := New(cfg, pipe, defaults, log)
	// Stands in for Kubernetes pod lookup by source IP.
	recv.PeerEnricher = func(peer netip.Addr, res *resourcepb.Resource) {
		if peer == netip.MustParseAddr("127.0.0.1") {
			res.Attributes = append(res.Attributes, otlpx.Str("k8s.pod.name", "pod-x"))
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go pipe.Run(ctx)
	go func() { _ = recv.Run(ctx) }()

	// gRPC client, as an OTel SDK would send.
	var conn *grpc.ClientConn
	conn, err = grpc.NewClient(cfg.GRPCListen, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := collogspb.NewLogsServiceClient(conn)
	req := &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		Resource:  &resourcepb.Resource{Attributes: []*commonpb.KeyValue{otlpx.Str("service.name", "payments")}},
		ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{{Body: otlpx.StrValue("via grpc")}}}},
	}}}
	deadline := time.Now().Add(5 * time.Second)
	for {
		cctx, ccancel := context.WithTimeout(ctx, time.Second)
		_, err = client.Export(cctx, req)
		ccancel()
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond) // receiver still starting
	}
	if err != nil {
		t.Fatal(err)
	}

	// HTTP/JSON client without any resource.
	body := `{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"body":{"stringValue":"via http"}}]}]}]}`
	resp, err := http.Post("http://"+cfg.HTTPListen+"/v1/logs", "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("http status %d", resp.StatusCode)
	}

	for time.Now().Before(deadline) && sink.Counts().LogRecords < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	got := map[string]*resourcepb.Resource{}
	for _, r := range sink.Logs() {
		for _, rl := range r.ResourceLogs {
			for _, sl := range rl.ScopeLogs {
				for _, lr := range sl.LogRecords {
					got[lr.Body.GetStringValue()] = rl.Resource
				}
			}
		}
	}
	if len(got) != 2 {
		t.Fatalf("received %d records, want 2", len(got))
	}
	g := got["via grpc"].Attributes
	if otlpx.Get(g, "service.name") != "payments" || otlpx.Get(g, "host.name") != "box-1" || otlpx.Get(g, "k8s.pod.name") != "pod-x" {
		t.Errorf("grpc resource not enriched correctly: %v", g)
	}
	h := got["via http"].Attributes
	if otlpx.Get(h, "service.name") != "fallback" || otlpx.Get(h, "host.name") != "box-1" || otlpx.Get(h, "k8s.pod.name") != "pod-x" {
		t.Errorf("http resource not enriched correctly: %v", h)
	}
}
