// Package otlpgrpc holds gRPC plumbing shared by nex-agent and nex-server:
// a zstd compressor (registered as "zstd") and a pass-through codec that lets
// the agent send already-encoded OTLP requests without re-marshalling them.
package otlpgrpc

import (
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/klauspost/compress/zstd"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/mem"
	"google.golang.org/protobuf/proto"
)

// Full gRPC method names of the OTLP collector services.
const (
	LogsExportMethod    = "/opentelemetry.proto.collector.logs.v1.LogsService/Export"
	MetricsExportMethod = "/opentelemetry.proto.collector.metrics.v1.MetricsService/Export"
	TracesExportMethod  = "/opentelemetry.proto.collector.trace.v1.TraceService/Export"
)

// ZstdName is the grpc-encoding name of the zstd compressor.
const ZstdName = "zstd"

func init() { encoding.RegisterCompressor(&zstdCompressor{}) }

type zstdCompressor struct {
	encoders sync.Pool
	decoders sync.Pool
}

func (*zstdCompressor) Name() string { return ZstdName }

type pooledEncoder struct {
	*zstd.Encoder
	pool *sync.Pool
}

func (e *pooledEncoder) Close() error {
	err := e.Encoder.Close()
	e.pool.Put(e)
	return err
}

func (c *zstdCompressor) Compress(w io.Writer) (io.WriteCloser, error) {
	if e, ok := c.encoders.Get().(*pooledEncoder); ok {
		e.Reset(w)
		return e, nil
	}
	enc, err := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1), zstd.WithLowerEncoderMem(true))
	if err != nil {
		return nil, err
	}
	return &pooledEncoder{Encoder: enc, pool: &c.encoders}, nil
}

type pooledDecoder struct {
	*zstd.Decoder
	pool *sync.Pool
	done bool
}

// Read returns the decoder to the pool at EOF, exactly once; reads after
// that keep returning EOF without touching the (possibly reused) decoder.
func (d *pooledDecoder) Read(p []byte) (int, error) {
	if d.done {
		return 0, io.EOF
	}
	n, err := d.Decoder.Read(p)
	if errors.Is(err, io.EOF) {
		d.done = true
		d.pool.Put(&pooledDecoder{Decoder: d.Decoder, pool: d.pool})
	}
	return n, err
}

func (c *zstdCompressor) Decompress(r io.Reader) (io.Reader, error) {
	if d, ok := c.decoders.Get().(*pooledDecoder); ok {
		if err := d.Reset(r); err == nil {
			return d, nil
		}
	}
	dec, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxMemory(256<<20))
	if err != nil {
		return nil, err
	}
	return &pooledDecoder{Decoder: dec, pool: &c.decoders}, nil
}

// Raw is an already-encoded protobuf message.
type Raw []byte

// RawCodec marshals Raw values as-is and everything else as protobuf.
// Use it with grpc.ForceCodecV2.
type RawCodec struct{}

// Name implements encoding.CodecV2.
func (RawCodec) Name() string { return "proto" }

// Marshal implements encoding.CodecV2.
func (RawCodec) Marshal(v any) (mem.BufferSlice, error) {
	switch m := v.(type) {
	case Raw:
		return mem.BufferSlice{mem.SliceBuffer(m)}, nil
	case proto.Message:
		b, err := proto.Marshal(m)
		if err != nil {
			return nil, err
		}
		return mem.BufferSlice{mem.SliceBuffer(b)}, nil
	default:
		return nil, fmt.Errorf("otlpgrpc: cannot marshal %T", v)
	}
}

// Unmarshal implements encoding.CodecV2.
func (RawCodec) Unmarshal(data mem.BufferSlice, v any) error {
	m, ok := v.(proto.Message)
	if !ok {
		return fmt.Errorf("otlpgrpc: cannot unmarshal into %T", v)
	}
	return proto.Unmarshal(data.Materialize(), m)
}
