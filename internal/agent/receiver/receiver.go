// Package receiver is the agent's local OTLP endpoint. Applications on the
// host send OTLP to it; it fills in host resource attributes the SDK did not
// set and hands the data to the pipeline.
package receiver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/grpc"

	"github.com/xyz0kRATOS/nex/internal/agent/pipeline"
	"github.com/xyz0kRATOS/nex/internal/cli"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlprecv"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// MaxBody bounds a single decompressed OTLP/HTTP request.
const MaxBody = 16 << 20

// Receiver serves OTLP/gRPC and OTLP/HTTP on loopback by default.
type Receiver struct {
	cfg      config.AgentOTLPReceiver
	pipe     *pipeline.Pipeline
	defaults []*commonpb.KeyValue
	log      *slog.Logger
	// addTimeout is how long a request may wait for pipeline capacity before
	// the client is told to back off.
	addTimeout time.Duration
}

// New returns a receiver that adds defaults to every resource missing them.
func New(cfg config.AgentOTLPReceiver, pipe *pipeline.Pipeline, defaults []*commonpb.KeyValue, log *slog.Logger) *Receiver {
	return &Receiver{cfg: cfg, pipe: pipe, defaults: defaults, log: log, addTimeout: 2 * time.Second}
}

// Run serves until ctx is cancelled.
func (r *Receiver) Run(ctx context.Context) error {
	lc := net.ListenConfig{}
	gln, err := lc.Listen(ctx, "tcp", r.cfg.GRPCListen)
	if err != nil {
		return fmt.Errorf("otlp grpc listen: %w", err)
	}
	gs := grpc.NewServer(grpc.MaxRecvMsgSize(MaxBody))
	otlprecv.RegisterGRPC(gs, r)

	mux := http.NewServeMux()
	otlprecv.RegisterHTTP(mux, r, MaxBody)
	hs := cli.NewHTTPServer(r.cfg.HTTPListen, mux)

	errc := make(chan error, 2)
	go func() {
		r.log.Info("otlp grpc receiver listening", "addr", gln.Addr().String())
		errc <- gs.Serve(gln)
	}()
	go func() { errc <- cli.Serve(ctx, hs, config.TLSConfig{}, r.log) }()

	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	stopped := make(chan struct{})
	go func() { gs.GracefulStop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		gs.Stop()
	}
	if err != nil && !errors.Is(err, grpc.ErrServerStopped) && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (r *Receiver) enrich(res **resourcepb.Resource) {
	if *res == nil {
		*res = &resourcepb.Resource{}
	}
	otlpx.SetMissing(*res, r.defaults)
}

func (r *Receiver) addCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, r.addTimeout)
}

func busy(err error) error {
	if errors.Is(err, pipeline.ErrBusy) {
		return otlprecv.ErrBusy
	}
	return err
}

// ConsumeLogs implements otlprecv.Sink.
func (r *Receiver) ConsumeLogs(ctx context.Context, req *collogspb.ExportLogsServiceRequest) error {
	for _, rl := range req.ResourceLogs {
		r.enrich(&rl.Resource)
	}
	ctx, cancel := r.addCtx(ctx)
	defer cancel()
	return busy(r.pipe.AddLogs(ctx, req.ResourceLogs))
}

// ConsumeMetrics implements otlprecv.Sink.
func (r *Receiver) ConsumeMetrics(ctx context.Context, req *colmetricspb.ExportMetricsServiceRequest) error {
	for _, rm := range req.ResourceMetrics {
		r.enrich(&rm.Resource)
	}
	ctx, cancel := r.addCtx(ctx)
	defer cancel()
	return busy(r.pipe.AddMetrics(ctx, req.ResourceMetrics))
}

// ConsumeTraces implements otlprecv.Sink.
func (r *Receiver) ConsumeTraces(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) error {
	for _, rs := range req.ResourceSpans {
		r.enrich(&rs.Resource)
	}
	ctx, cancel := r.addCtx(ctx)
	defer cancel()
	return busy(r.pipe.AddTraces(ctx, req.ResourceSpans))
}
