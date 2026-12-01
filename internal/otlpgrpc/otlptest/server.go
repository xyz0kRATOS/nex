// Package otlptest provides an in-process OTLP/gRPC sink for tests and
// benchmarks. It counts received records and can be told to fail.
package otlptest

import (
	"context"
	"net"
	"strings"
	"sync"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"

	_ "github.com/xyz0kRATOS/nex/internal/otlpgrpc" // registers the zstd compressor
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// Server is a recording OTLP sink.
type Server struct {
	Addr string

	srv   *grpc.Server
	token string

	mu       sync.Mutex
	discard  bool // count only; don't retain requests (benchmarks)
	failCode codes.Code
	logs     []*collogspb.ExportLogsServiceRequest
	metrics  []*colmetricspb.ExportMetricsServiceRequest
	traces   []*coltracepb.ExportTraceServiceRequest
	counts   Counts
	authFail int
}

// Counts summarises what was received.
type Counts struct {
	LogRecords   int
	DataPoints   int
	Spans        int
	Requests     int
	Compressions map[string]int
}

// Start listens on addr ("127.0.0.1:0" for a random port). If token is not
// empty, requests must carry "authorization: Bearer <token>".
func Start(addr, token string) (*Server, error) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &Server{Addr: ln.Addr().String(), token: token}
	s.srv = grpc.NewServer(grpc.StatsHandler(compressionStats{s}))
	s.counts.Compressions = map[string]int{}
	collogspb.RegisterLogsServiceServer(s.srv, logsSvc{s: s})
	colmetricspb.RegisterMetricsServiceServer(s.srv, metricsSvc{s: s})
	coltracepb.RegisterTraceServiceServer(s.srv, traceSvc{s: s})
	go func() { _ = s.srv.Serve(ln) }()
	return s, nil
}

// Discard stops retaining received requests; only counts are kept.
func (s *Server) Discard() {
	s.mu.Lock()
	s.discard = true
	s.mu.Unlock()
}

// Stop shuts the server down immediately.
func (s *Server) Stop() { s.srv.Stop() }

// Fail makes every request return code (codes.OK restores success).
func (s *Server) Fail(code codes.Code) {
	s.mu.Lock()
	s.failCode = code
	s.mu.Unlock()
}

// Counts returns a snapshot.
func (s *Server) Counts() Counts {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.counts
	c.Compressions = map[string]int{}
	for k, v := range s.counts.Compressions {
		c.Compressions[k] = v
	}
	return c
}

// Logs returns every received logs request.
func (s *Server) Logs() []*collogspb.ExportLogsServiceRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*collogspb.ExportLogsServiceRequest(nil), s.logs...)
}

// Metrics returns every received metrics request.
func (s *Server) Metrics() []*colmetricspb.ExportMetricsServiceRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*colmetricspb.ExportMetricsServiceRequest(nil), s.metrics...)
}

// Traces returns every received traces request.
func (s *Server) Traces() []*coltracepb.ExportTraceServiceRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*coltracepb.ExportTraceServiceRequest(nil), s.traces...)
}

// AuthFailures counts requests rejected for a bad or missing token.
func (s *Server) AuthFailures() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authFail
}

func (s *Server) check(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	md, _ := metadata.FromIncomingContext(ctx)
	if s.token != "" {
		auth := md.Get("authorization")
		if len(auth) != 1 || strings.TrimPrefix(auth[0], "Bearer ") != s.token {
			s.authFail++
			return status.Error(codes.Unauthenticated, "bad token")
		}
	}
	if s.failCode != codes.OK {
		return status.Error(s.failCode, "injected failure")
	}
	s.counts.Requests++
	return nil
}

type logsSvc struct {
	collogspb.UnimplementedLogsServiceServer
	s *Server
}

func (l logsSvc) Export(ctx context.Context, r *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	if err := l.s.check(ctx); err != nil {
		return nil, err
	}
	l.s.mu.Lock()
	defer l.s.mu.Unlock()
	if !l.s.discard {
		l.s.logs = append(l.s.logs, r)
	}
	for _, rl := range r.ResourceLogs {
		for _, sl := range rl.ScopeLogs {
			l.s.counts.LogRecords += len(sl.LogRecords)
		}
	}
	return &collogspb.ExportLogsServiceResponse{}, nil
}

type metricsSvc struct {
	colmetricspb.UnimplementedMetricsServiceServer
	s *Server
}

func (m metricsSvc) Export(ctx context.Context, r *colmetricspb.ExportMetricsServiceRequest) (*colmetricspb.ExportMetricsServiceResponse, error) {
	if err := m.s.check(ctx); err != nil {
		return nil, err
	}
	m.s.mu.Lock()
	defer m.s.mu.Unlock()
	if !m.s.discard {
		m.s.metrics = append(m.s.metrics, r)
	}
	for _, rm := range r.ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, mt := range sm.Metrics {
				m.s.counts.DataPoints += otlpx.DataPoints(mt)
			}
		}
	}
	return &colmetricspb.ExportMetricsServiceResponse{}, nil
}

type traceSvc struct {
	coltracepb.UnimplementedTraceServiceServer
	s *Server
}

func (t traceSvc) Export(ctx context.Context, r *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	if err := t.s.check(ctx); err != nil {
		return nil, err
	}
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	if !t.s.discard {
		t.s.traces = append(t.s.traces, r)
	}
	for _, rs := range r.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			t.s.counts.Spans += len(ss.Spans)
		}
	}
	return &coltracepb.ExportTraceServiceResponse{}, nil
}

// compressionStats records the grpc-encoding of each incoming request.
type compressionStats struct{ s *Server }

func (c compressionStats) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}

func (c compressionStats) HandleRPC(_ context.Context, st stats.RPCStats) {
	if h, ok := st.(*stats.InHeader); ok {
		enc := h.Compression
		if enc == "" {
			enc = "identity"
		}
		c.s.mu.Lock()
		c.s.counts.Compressions[enc]++
		c.s.mu.Unlock()
	}
}

func (c compressionStats) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}
func (c compressionStats) HandleConn(context.Context, stats.ConnStats) {}
