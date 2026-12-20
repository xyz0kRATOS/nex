// Package otlprecv implements the OTLP receiving side (gRPC services and the
// HTTP /v1/{logs,metrics,traces} endpoints) on top of a Sink. nex-agent uses
// it for its local receiver; nex-server uses it for ingestion.
package otlprecv

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/klauspost/compress/zstd"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// Sink consumes decoded export requests.
type Sink interface {
	ConsumeLogs(ctx context.Context, r *collogspb.ExportLogsServiceRequest) error
	ConsumeMetrics(ctx context.Context, r *colmetricspb.ExportMetricsServiceRequest) error
	ConsumeTraces(ctx context.Context, r *coltracepb.ExportTraceServiceRequest) error
}

// Errors a Sink may return (wrapped or not) to pick the response status.
var (
	// ErrBusy asks the client to retry later (gRPC RESOURCE_EXHAUSTED, HTTP 429).
	ErrBusy = errors.New("busy, retry later")
	// ErrInvalid rejects the payload permanently (INVALID_ARGUMENT, HTTP 400).
	ErrInvalid = errors.New("invalid payload")
	// ErrUnauthenticated rejects missing or bad credentials (UNAUTHENTICATED, HTTP 401).
	ErrUnauthenticated = errors.New("unauthenticated")
)

func grpcErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrBusy):
		st := status.New(codes.ResourceExhausted, err.Error())
		if d := retryAfter(err); d > 0 {
			if withInfo, derr := st.WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(d)}); derr == nil {
				st = withInfo
			}
		}
		return st.Err()
	case errors.Is(err, ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, ErrUnauthenticated):
		return status.Error(codes.Unauthenticated, err.Error())
	default:
		return status.Error(codes.Unavailable, err.Error())
	}
}

// retryAfter returns the delay an error asks for (an error with a
// RetryAfter() method, such as a quota rejection), or 0.
func retryAfter(err error) time.Duration {
	var ra interface{ RetryAfter() time.Duration }
	if errors.As(err, &ra) {
		return ra.RetryAfter()
	}
	return 0
}

// RegisterGRPC registers the three OTLP collector services on s.
func RegisterGRPC(s *grpc.Server, sink Sink) {
	collogspb.RegisterLogsServiceServer(s, &logsSvc{sink: sink})
	colmetricspb.RegisterMetricsServiceServer(s, &metricsSvc{sink: sink})
	coltracepb.RegisterTraceServiceServer(s, &traceSvc{sink: sink})
}

type logsSvc struct {
	collogspb.UnimplementedLogsServiceServer
	sink Sink
}

func (l *logsSvc) Export(ctx context.Context, r *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	return &collogspb.ExportLogsServiceResponse{}, grpcErr(l.sink.ConsumeLogs(ctx, r))
}

type metricsSvc struct {
	colmetricspb.UnimplementedMetricsServiceServer
	sink Sink
}

func (m *metricsSvc) Export(ctx context.Context, r *colmetricspb.ExportMetricsServiceRequest) (*colmetricspb.ExportMetricsServiceResponse, error) {
	return &colmetricspb.ExportMetricsServiceResponse{}, grpcErr(m.sink.ConsumeMetrics(ctx, r))
}

type traceSvc struct {
	coltracepb.UnimplementedTraceServiceServer
	sink Sink
}

func (t *traceSvc) Export(ctx context.Context, r *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	return &coltracepb.ExportTraceServiceResponse{}, grpcErr(t.sink.ConsumeTraces(ctx, r))
}

// RegisterHTTP mounts POST /v1/logs, /v1/metrics and /v1/traces on mux.
// Bodies may be protobuf or JSON, optionally gzip or zstd encoded, up to
// maxBody bytes after decompression.
func RegisterHTTP(mux *http.ServeMux, sink Sink, maxBody int64) {
	mux.Handle("POST /v1/logs", handler(maxBody,
		func() proto.Message { return &collogspb.ExportLogsServiceRequest{} },
		func(ctx context.Context, m proto.Message) (proto.Message, error) {
			return &collogspb.ExportLogsServiceResponse{}, sink.ConsumeLogs(ctx, m.(*collogspb.ExportLogsServiceRequest))
		}))
	mux.Handle("POST /v1/metrics", handler(maxBody,
		func() proto.Message { return &colmetricspb.ExportMetricsServiceRequest{} },
		func(ctx context.Context, m proto.Message) (proto.Message, error) {
			return &colmetricspb.ExportMetricsServiceResponse{}, sink.ConsumeMetrics(ctx, m.(*colmetricspb.ExportMetricsServiceRequest))
		}))
	mux.Handle("POST /v1/traces", handler(maxBody,
		func() proto.Message { return &coltracepb.ExportTraceServiceRequest{} },
		func(ctx context.Context, m proto.Message) (proto.Message, error) {
			return &coltracepb.ExportTraceServiceResponse{}, sink.ConsumeTraces(ctx, m.(*coltracepb.ExportTraceServiceRequest))
		}))
}

const (
	ctProto = "application/x-protobuf"
	ctJSON  = "application/json"
)

func handler(maxBody int64, newReq func() proto.Message, consume func(context.Context, proto.Message) (proto.Message, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if ct != ctProto && ct != ctJSON {
			httpError(w, ctProto, http.StatusUnsupportedMediaType, "content type must be "+ctProto+" or "+ctJSON)
			return
		}
		body, err := readBody(r, maxBody)
		if err != nil {
			code := http.StatusBadRequest
			if errors.Is(err, errTooLarge) {
				code = http.StatusRequestEntityTooLarge
			}
			httpError(w, ct, code, err.Error())
			return
		}
		req := newReq()
		if ct == ctJSON {
			err = otlpx.UnmarshalJSON(body, req)
		} else {
			err = proto.Unmarshal(body, req)
		}
		if err != nil {
			httpError(w, ct, http.StatusBadRequest, "decode: "+err.Error())
			return
		}
		resp, err := consume(r.Context(), req)
		if err != nil {
			code := http.StatusServiceUnavailable
			switch {
			case errors.Is(err, ErrBusy):
				secs := int64(1)
				if d := retryAfter(err); d > time.Second {
					secs = int64((d + time.Second - 1) / time.Second)
				}
				w.Header().Set("Retry-After", strconv.FormatInt(secs, 10))
				code = http.StatusTooManyRequests
			case errors.Is(err, ErrInvalid):
				code = http.StatusBadRequest
			case errors.Is(err, ErrUnauthenticated):
				code = http.StatusUnauthorized
			}
			httpError(w, ct, code, err.Error())
			return
		}
		writeMsg(w, ct, http.StatusOK, resp)
	})
}

var errTooLarge = errors.New("request body too large")

func readBody(r *http.Request, maxBody int64) ([]byte, error) {
	// Cap the compressed size too, so a client can't stream forever.
	var rd io.Reader = http.MaxBytesReader(nil, r.Body, maxBody)
	switch r.Header.Get("Content-Encoding") {
	case "", "identity":
	case "gzip":
		gz, err := gzip.NewReader(rd)
		if err != nil {
			return nil, fmt.Errorf("gzip: %w", err)
		}
		defer gz.Close()
		rd = gz
	case "zstd":
		zr, err := zstd.NewReader(rd, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(uint64(max(maxBody, 1))))
		if err != nil {
			return nil, fmt.Errorf("zstd: %w", err)
		}
		defer zr.Close()
		rd = zr
	default:
		return nil, fmt.Errorf("unsupported Content-Encoding %q", r.Header.Get("Content-Encoding"))
	}
	body, err := io.ReadAll(io.LimitReader(rd, maxBody+1))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, errTooLarge
		}
		return nil, err
	}
	if int64(len(body)) > maxBody {
		return nil, errTooLarge
	}
	return body, nil
}

func writeMsg(w http.ResponseWriter, ct string, code int, m proto.Message) {
	var b []byte
	if ct == ctJSON {
		b, _ = protojson.Marshal(m)
	} else {
		b, _ = proto.Marshal(m)
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(code)
	_, _ = w.Write(b)
}

// httpError writes an OTLP google.rpc.Status-shaped error body.
func httpError(w http.ResponseWriter, ct string, code int, msg string) {
	st := status.New(httpToGRPC(code), msg).Proto()
	writeMsg(w, ct, code, st)
}

func httpToGRPC(code int) codes.Code {
	switch code {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType:
		return codes.InvalidArgument
	case http.StatusUnauthorized:
		return codes.Unauthenticated
	case http.StatusTooManyRequests:
		return codes.ResourceExhausted
	default:
		return codes.Unavailable
	}
}
