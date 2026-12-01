package health

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func get(t *testing.T, h http.Handler, path string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: bad json %q: %v", path, rec.Body.String(), err)
	}
	return rec.Code, body
}

func TestEndpoints(t *testing.T) {
	r := New(time.Second)
	fail := true
	r.Add("ok", func(context.Context) error { return nil })
	r.Add("flaky", func(context.Context) error {
		if fail {
			return errors.New("boom")
		}
		return nil
	})
	mux := http.NewServeMux()
	r.Register(mux)

	if code, body := get(t, mux, "/healthz"); code != 200 || body["status"] != "ok" {
		t.Fatalf("healthz = %d %v", code, body)
	}
	code, body := get(t, mux, "/readyz")
	checks := body["checks"].(map[string]any)
	if code != http.StatusServiceUnavailable || checks["flaky"] != "boom" || checks["ok"] != "ok" {
		t.Fatalf("readyz failing = %d %v", code, body)
	}
	fail = false
	if code, _ := get(t, mux, "/readyz"); code != 200 {
		t.Fatalf("readyz recovered = %d", code)
	}
	if code, body := get(t, mux, "/version"); code != 200 || body["version"] == "" {
		t.Fatalf("version = %d %v", code, body)
	}
}

func TestCheckTimeout(t *testing.T) {
	r := New(20 * time.Millisecond)
	r.Add("slow", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
	mux := http.NewServeMux()
	r.Register(mux)
	if code, _ := get(t, mux, "/readyz"); code != http.StatusServiceUnavailable {
		t.Fatalf("slow check should fail readiness, got %d", code)
	}
}

func TestDirWritable(t *testing.T) {
	dir := t.TempDir()
	if err := DirWritable(dir)(context.Background()); err != nil {
		t.Fatalf("writable dir: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("probe file left behind: %v", entries)
	}
	if err := DirWritable(filepath.Join(dir, "missing"))(context.Background()); err == nil {
		t.Fatal("missing dir should fail")
	}
}
