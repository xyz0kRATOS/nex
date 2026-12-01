package hostinfo

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

func TestDetectFromHostRoot(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "etc"), 0o750)
	_ = os.WriteFile(filepath.Join(root, "etc", "hostname"), []byte("web-1\n"), 0o600)
	_ = os.WriteFile(filepath.Join(root, "etc", "machine-id"), []byte("abc123\n"), 0o600)

	t.Setenv("NEX_HOSTNAME", "")
	info := Detect(context.Background(), root)
	if info.Name != "web-1" || info.ID != "abc123" {
		t.Fatalf("got %+v", info)
	}
	a := info.Attributes()
	if otlpx.Get(a, "host.name") != "web-1" || otlpx.Get(a, "host.id") != "abc123" || otlpx.Get(a, "os.type") == "" {
		t.Fatalf("attrs = %v", a)
	}

	t.Setenv("NEX_HOSTNAME", "override")
	if got := Detect(context.Background(), root).Name; got != "override" {
		t.Fatalf("NEX_HOSTNAME should win, got %q", got)
	}
}

func TestDetectWithoutRoot(t *testing.T) {
	t.Setenv("NEX_HOSTNAME", "")
	if Detect(context.Background(), "").Name == "" {
		t.Fatal("expected the OS hostname")
	}
}
