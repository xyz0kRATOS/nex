package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xyz0kRATOS/nex/internal/server/backup"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

func TestBackupDownload(t *testing.T) {
	st, err := sqlite.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var archive bytes.Buffer
	if _, err := backup.Write(context.Background(), st, &archive, backup.Options{MetaOnly: true}); err != nil {
		t.Fatal(err)
	}
	good := archive.Bytes()
	corrupt := bytes.Clone(good)
	corrupt[len(corrupt)/2] ^= 0xff

	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/admin/backup" || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		switch r.Header.Get("Authorization") {
		case "Bearer nexk_good":
			_, _ = w.Write(good)
		case "Bearer nexk_corrupt":
			_, _ = w.Write(corrupt)
		default:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"a backup token or an admin session is required"}`))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	out := filepath.Join(dir, "b.tar.gz")
	code, _, errs := ctl(t, "backup", "--server", srv.URL, "--token", "nexk_good", "--out", out, "--meta-only", "--since", "7d")
	if code != 0 || !strings.Contains(errs, "verified") {
		t.Fatalf("backup: %d %s", code, errs)
	}
	if b, _ := os.ReadFile(out); !bytes.Equal(b, good) {
		t.Error("written archive differs")
	}
	if gotBody["meta_only"] != true || gotBody["since"] != "7d" {
		t.Errorf("request body %v", gotBody)
	}

	code, stdout, _ := ctl(t, "backup", "--server", srv.URL, "--token", "nexk_good", "--out", "-")
	if code != 0 || stdout != string(good) {
		t.Errorf("stdout backup: %d, %d bytes", code, len(stdout))
	}

	bad := filepath.Join(dir, "bad.tar.gz")
	if code, _, errs := ctl(t, "backup", "--server", srv.URL, "--token", "nexk_corrupt", "--out", bad); code != 1 || !strings.Contains(errs, "verification") {
		t.Errorf("corrupt download: %d %s", code, errs)
	}
	if code, _, errs := ctl(t, "backup", "--server", srv.URL, "--token", "nexr_read", "--out", bad); code != 1 || !strings.Contains(errs, "403") {
		t.Errorf("forbidden: %d %s", code, errs)
	}
	left, _ := os.ReadDir(dir)
	if len(left) != 1 {
		t.Errorf("leftovers after failed downloads: %v", left)
	}
	t.Setenv("NEX_BACKUP_TOKEN", "")
	if code, _, _ := ctl(t, "backup", "--server", srv.URL, "--out", bad); code != 1 {
		t.Error("missing token accepted")
	}
}
