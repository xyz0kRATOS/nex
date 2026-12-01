// Package exporter ships encoded OTLP batches to nex-server over gRPC.
package exporter

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/xyz0kRATOS/nex/internal/agent/pipeline"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpgrpc"
)

// GRPC is a pipeline.Exporter speaking OTLP/gRPC with zstd compression.
type GRPC struct {
	conn  *grpc.ClientConn
	token string
}

// New dials lazily; connection errors surface on the first Export.
func New(cfg config.AgentServer, userAgent string) (*GRPC, error) {
	creds := insecure.NewCredentials()
	if !cfg.Insecure {
		tc := &tls.Config{MinVersion: tls.VersionTLS12}
		if cfg.CAFile != "" {
			pem, err := os.ReadFile(cfg.CAFile)
			if err != nil {
				return nil, fmt.Errorf("read ca_file: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("ca_file %s: no certificates found", cfg.CAFile)
			}
			tc.RootCAs = pool
		}
		creds = credentials.NewTLS(tc)
	}
	conn, err := grpc.NewClient(cfg.Endpoint,
		grpc.WithTransportCredentials(creds),
		grpc.WithUserAgent(userAgent),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 30 * time.Second, Timeout: 10 * time.Second}),
		grpc.WithDefaultCallOptions(
			grpc.UseCompressor(otlpgrpc.ZstdName),
			grpc.ForceCodecV2(otlpgrpc.RawCodec{}),
			grpc.MaxCallSendMsgSize(64<<20),
		),
	)
	if err != nil {
		return nil, err
	}
	return &GRPC{conn: conn, token: cfg.Token}, nil
}

// Export implements pipeline.Exporter.
func (g *GRPC) Export(ctx context.Context, sig pipeline.Signal, payload []byte) error {
	if g.token != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+g.token)
	}
	var method string
	var resp proto.Message
	switch sig {
	case pipeline.Logs:
		method, resp = otlpgrpc.LogsExportMethod, &collogspb.ExportLogsServiceResponse{}
	case pipeline.Metrics:
		method, resp = otlpgrpc.MetricsExportMethod, &colmetricspb.ExportMetricsServiceResponse{}
	case pipeline.Traces:
		method, resp = otlpgrpc.TracesExportMethod, &coltracepb.ExportTraceServiceResponse{}
	default:
		return pipeline.PermanentError{Err: fmt.Errorf("unknown signal %d", sig)}
	}
	if err := g.conn.Invoke(ctx, method, otlpgrpc.Raw(payload), resp); err != nil {
		return classify(err)
	}
	return nil
}

// Close releases the connection.
func (g *GRPC) Close() error { return g.conn.Close() }

// classify follows the OTLP spec's retryable codes, with one deliberate
// difference: auth failures are retried (and buffered) rather than dropped, so
// a mistyped token loses no data once it is fixed (the spool cap still applies).
func classify(err error) error {
	switch status.Code(err) {
	case codes.InvalidArgument, codes.Unimplemented, codes.NotFound,
		codes.AlreadyExists, codes.FailedPrecondition, codes.Internal:
		return pipeline.PermanentError{Err: err}
	default:
		return err
	}
}
