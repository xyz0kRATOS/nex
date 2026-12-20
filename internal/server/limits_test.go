package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/xyz0kRATOS/nex/internal/agent/exporter"
	"github.com/xyz0kRATOS/nex/internal/agent/pipeline"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlprecv"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/ingest"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

type quotaHarness struct {
	au      *auth.Auth
	httpURL string
	grpc    string
	tokA    string // default limits (logs 4/s, burst 1s)
	tokB    string // override: logs unlimited
}

func startQuotaHarness(t *testing.T) *quotaHarness {
	t.Helper()
	ctx := context.Background()
	st, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := store.NewWriter(st, log)
	wctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { w.Run(wctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	in := ingest.New(st, w, ingest.NewAggregator(st))

	cfg := config.Default().Server
	cfg.Limits.LogsPerSecond = 4
	cfg.Limits.Burst = config.Duration(time.Second)
	applyLimits(cfg, st, in, log)

	h := &quotaHarness{au: auth.New(st.Meta)}
	h.tokA, _, err = h.au.CreateToken(ctx, "agent-a", auth.KindIngest)
	if err != nil {
		t.Fatal(err)
	}
	var tb auth.Token
	h.tokB, tb, _ = h.au.CreateToken(ctx, "agent-b", auth.KindIngest)
	if err := h.au.SetTokenRates(ctx, tb.Prefix, auth.TokenRates{Logs: -1}); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	otlprecv.RegisterHTTP(mux, in, MaxOTLPBody)
	hs := httptest.NewServer(ingestAuthHTTP(h.au, mux))
	t.Cleanup(hs.Close)
	h.httpURL = hs.URL

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer(grpc.InTapHandle(ingestAuthTap(h.au)), grpc.UnaryInterceptor(ingestAuthInterceptor(h.au)))
	otlprecv.RegisterGRPC(gs, in)
	go func() { _ = gs.Serve(ln) }()
	t.Cleanup(gs.Stop)
	h.grpc = ln.Addr().String()
	return h
}

func logsBody(t *testing.T, n int) []byte {
	var lrs []*logspb.LogRecord
	for range n {
		lrs = append(lrs, &logspb.LogRecord{TimeUnixNano: uint64(time.Now().UnixNano()), Body: otlpx.StrValue("hello")})
	}
	b, err := proto.Marshal(&collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		Resource: rsrc("api"), ScopeLogs: []*logspb.ScopeLogs{{LogRecords: lrs}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (h *quotaHarness) postLogs(t *testing.T, tok string, body []byte) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.httpURL+"/v1/logs", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func TestQuotaHTTP(t *testing.T) {
	h := startQuotaHarness(t)
	body := logsBody(t, 3)
	if r := h.postLogs(t, h.tokA, body); r.StatusCode != http.StatusOK {
		t.Fatalf("first request: %d", r.StatusCode)
	}
	if r := h.postLogs(t, h.tokA, body); r.StatusCode != http.StatusOK {
		t.Fatalf("second request (1 token left, goes into debt): %d", r.StatusCode)
	}
	r := h.postLogs(t, h.tokA, body)
	if r.StatusCode != http.StatusTooManyRequests || r.Header.Get("Retry-After") == "" {
		t.Fatalf("over quota: %d Retry-After=%q", r.StatusCode, r.Header.Get("Retry-After"))
	}
	// Another token has its own bucket, and this one is unlimited.
	for range 10 {
		if r := h.postLogs(t, h.tokB, body); r.StatusCode != http.StatusOK {
			t.Fatalf("unlimited token throttled: %d", r.StatusCode)
		}
	}
	if r := h.postLogs(t, "nexi_bogus", body); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", r.StatusCode)
	}
}

func TestQuotaGRPC(t *testing.T) {
	h := startQuotaHarness(t)
	conn, err := grpc.NewClient(h.grpc, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := collogspb.NewLogsServiceClient(conn)
	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+h.tokA)
	var req collogspb.ExportLogsServiceRequest
	if err := proto.Unmarshal(logsBody(t, 5), &req); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Export(ctx, &req); err != nil {
		t.Fatalf("first request: %v", err)
	}
	_, err = client.Export(ctx, &req)
	st := status.Convert(err)
	if st.Code() != codes.ResourceExhausted {
		t.Fatalf("over quota: %v", err)
	}
	var retry *errdetails.RetryInfo
	for _, d := range st.Details() {
		if ri, ok := d.(*errdetails.RetryInfo); ok {
			retry = ri
		}
	}
	if retry == nil || retry.RetryDelay.AsDuration() < time.Second {
		t.Errorf("RetryInfo = %v", retry)
	}

	// The agent's exporter reports it as retryable, so the pipeline spools
	// the batch and backs off instead of dropping it.
	exp, err := exporter.New(config.AgentServer{Endpoint: h.grpc, Token: h.tokA, Insecure: true}, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Close()
	err = exp.Export(context.Background(), pipeline.Logs, logsBody(t, 1))
	var perm pipeline.PermanentError
	if err == nil || errors.As(err, &perm) || status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("agent export over quota = %v; want a retryable RESOURCE_EXHAUSTED", err)
	}
}

func TestStatusShowsLimits(t *testing.T) {
	ts := startServer(t)
	var st map[string]any
	if code := ts.get(t, "/api/v1/status", &st); code != http.StatusOK {
		t.Fatalf("status: %d", code)
	}
	if _, ok := st["quotas"]; !ok {
		t.Error("status lacks quotas")
	}
	if _, ok := st["cardinality"]; !ok {
		t.Error("status lacks cardinality")
	}
	var card store.Cardinality
	if code := ts.get(t, "/api/v1/metrics/cardinality?limit=5", &card); code != http.StatusOK {
		t.Fatalf("cardinality: %d", code)
	}
	if card.Series.Limit != 100_000 || card.Resources.Limit != 10_000 {
		t.Errorf("cardinality = %+v", card)
	}
}

// Browser (RUM) tokens are public, so OTLP over gRPC and HTTP must refuse
// them before decoding anything.
func TestIngestRejectsBrowserToken(t *testing.T) {
	h := startQuotaHarness(t)
	bt, _, err := h.au.CreateBrowserToken(context.Background(), "shop", "shop-web", nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := h.postLogs(t, bt, logsBody(t, 1)); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("browser token on OTLP/HTTP: %d", r.StatusCode)
	}
	conn, err := grpc.NewClient(h.grpc, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+bt)
	var req collogspb.ExportLogsServiceRequest
	if err := proto.Unmarshal(logsBody(t, 1), &req); err != nil {
		t.Fatal(err)
	}
	if _, err := collogspb.NewLogsServiceClient(conn).Export(ctx, &req); status.Code(err) != codes.Unauthenticated {
		t.Errorf("browser token on OTLP/gRPC: %v", err)
	}
}
