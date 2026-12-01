package otlpgrpc

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"google.golang.org/grpc/encoding"
)

func TestZstdRoundTripAndPooling(t *testing.T) {
	c := encoding.GetCompressor(ZstdName)
	if c == nil {
		t.Fatal("zstd compressor not registered")
	}
	for i := range 3 { // exercise pool reuse
		src := strings.Repeat("otlp payload ", 1000+i)
		var buf bytes.Buffer
		w, err := c.Compress(&buf)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, src)
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if buf.Len() >= len(src) {
			t.Fatalf("not compressed: %d >= %d", buf.Len(), len(src))
		}
		r, err := c.Decompress(&buf)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		if err != nil || string(got) != src {
			t.Fatalf("round trip mismatch (err %v)", err)
		}
		// Reading past EOF must stay at EOF and not disturb the pooled decoder.
		if n, err := r.Read(make([]byte, 8)); n != 0 || err != io.EOF {
			t.Fatalf("read after EOF = %d, %v", n, err)
		}
	}
}
