package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// TestRunServesHealthAndShutsDown starts the real server, probes it, then
// cancels the context and expects a clean exit.
func TestRunServesHealthAndShutsDown(t *testing.T) {
	cfg := config.Default()
	cfg.Server.HTTP.Listen = freeAddr(t)
	cfg.Server.DataDir = filepath.Join(t.TempDir(), "data") // created by Run

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, config.Loaded{Config: cfg}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	base := "http://" + cfg.Server.HTTP.Listen
	waitOK(t, base+"/healthz")
	for _, p := range []string{"/readyz", "/version"} {
		resp, err := http.Get(base + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s = %d", p, resp.StatusCode)
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not shut down")
	}
}

func waitOK(t *testing.T, url string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal(fmt.Sprintf("%s never became healthy", url))
}
