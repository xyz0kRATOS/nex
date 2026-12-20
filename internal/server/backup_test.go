package server

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/backup"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

// withMeta opens the running server's data directory the way nexctl does.
func withMeta(t *testing.T, dir string, f func(a *auth.Auth)) {
	t.Helper()
	st, err := sqlite.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	f(auth.New(st.Meta))
}

func TestBackupAPIAuthz(t *testing.T) {
	ts := startServer(t)
	ctx := context.Background()
	var backupTok, readTok string
	withMeta(t, ts.cfg.Server.DataDir, func(a *auth.Auth) {
		var err error
		if backupTok, _, err = a.CreateToken(ctx, "cron", auth.KindBackup); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(backupTok, "nexk_") {
			t.Fatalf("backup token %q", backupTok)
		}
		if readTok, _, err = a.CreateToken(ctx, "grafana", auth.KindRead); err != nil {
			t.Fatal(err)
		}
		if _, err := a.CreateUser(ctx, "viewer@example.com", "viewer-password-123", auth.RoleViewer); err != nil {
			t.Fatal(err)
		}
	})
	jar, _ := cookiejar.New(nil)
	viewer := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	resp, err := viewer.Post(ts.base+"/api/v1/auth/login", "application/json",
		strings.NewReader(`{"email":"viewer@example.com","password":"viewer-password-123"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("viewer login: %d", resp.StatusCode)
	}

	post := func(c *http.Client, token, contentType, body string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.base+"/api/v1/admin/backup", strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	anon := &http.Client{Timeout: 10 * time.Second}

	for _, c := range []struct {
		name        string
		client      *http.Client
		token, ct   string
		body        string
		want        int
		wantArchive bool
	}{
		{"anonymous", anon, "", "application/json", "{}", http.StatusUnauthorized, false},
		{"bogus token", anon, "nexk_nope", "", "", http.StatusUnauthorized, false},
		{"read token", anon, readTok, "application/json", "{}", http.StatusForbidden, false},
		{"ingest token", anon, ts.ingestToken, "application/json", "{}", http.StatusForbidden, false},
		{"viewer session", viewer, "", "application/json", "{}", http.StatusForbidden, false},
		{"admin without JSON (CSRF)", ts.client, "", "application/x-www-form-urlencoded", "meta_only=true", http.StatusUnsupportedMediaType, false},
		{"admin bad since", ts.client, "", "application/json", `{"since":"someday"}`, http.StatusBadRequest, false},
		{"admin", ts.client, "", "application/json", `{"meta_only":true}`, http.StatusOK, true},
		{"backup token, no body", anon, backupTok, "", "", http.StatusOK, true},
		{"backup token, selection", anon, backupTok, "application/json", `{"since":"1d","until":"2099-01-01"}`, http.StatusOK, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, body := post(c.client, c.token, c.ct, c.body)
			if code != c.want {
				t.Fatalf("status %d, want %d: %s", code, c.want, body)
			}
			if !c.wantArchive {
				return
			}
			m, err := backup.Verify(ctx, bytes.NewReader(body))
			if err != nil {
				t.Fatalf("archive: %v", err)
			}
			if m.Files[len(m.Files)-1].Path != "meta.db" {
				t.Errorf("files %+v", m.Files)
			}
		})
	}

	var st map[string]any
	ts.get(t, "/api/v1/status", &st)
	if b, ok := st["backup"].(map[string]any); !ok || b["enabled"] != false {
		t.Errorf("status backup = %v", st["backup"])
	}

	// Every successful download is in the audit log once: the admin's and
	// both backup-token ones.
	var aud struct {
		Entries []struct {
			ActorKind string `json:"actor_kind"`
			Outcome   string
		}
	}
	ts.get(t, "/api/v1/admin/audit?action=backup.download", &aud)
	kinds := map[string]int{}
	for _, e := range aud.Entries {
		if e.Outcome == "success" {
			kinds[e.ActorKind]++
		}
	}
	if len(aud.Entries) != 3 || kinds["user"] != 1 || kinds["token"] != 2 {
		t.Errorf("audit entries = %+v", aud.Entries)
	}
}

func TestScheduledBackups(t *testing.T) {
	backupStartDelay = 50 * time.Millisecond
	t.Cleanup(func() { backupStartDelay = time.Minute })
	ts := startServerWith(t, func(c *config.Config) {
		c.Server.Backup.Enabled = true
	})
	dir := ts.cfg.Server.BackupDir()
	var last string
	waitFor(t, "scheduled backup", func() bool {
		var st map[string]any
		ts.get(t, "/api/v1/status", &st)
		b, _ := st["backup"].(map[string]any)
		last, _ = b["last_file"].(string)
		return last != "" && b["kept"] == float64(1)
	})
	f, err := os.Open(filepath.Join(dir, last))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := backup.Verify(context.Background(), f); err != nil {
		t.Fatalf("scheduled backup does not verify: %v", err)
	}
}

func TestBackupJobRotates(t *testing.T) {
	dataDir := t.TempDir()
	st, err := sqlite.Open(context.Background(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.Default().Server
	cfg.DataDir = dataDir
	cfg.Backup.Enabled, cfg.Backup.Keep = true, 2
	job := newBackupJob(cfg, &backup.Runner{B: st}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	dir := cfg.BackupDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-72 * time.Hour)
	for i := range 3 {
		if err := os.WriteFile(filepath.Join(dir, backup.FileName(old.Add(time.Duration(i)*time.Hour), false)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Overdue (newest is 70h old): run shortly after startup.
	now := time.Now()
	if next := job.firstRun(now); !next.Equal(now.Add(backupStartDelay)) {
		t.Errorf("first run %v, want %v", next, now.Add(backupStartDelay))
	}
	recent := now.Add(-time.Hour).Truncate(time.Second)
	recentName := filepath.Join(dir, backup.FileName(recent, true))
	if err := os.WriteFile(recentName, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Not due yet: an interval after the newest one.
	if next := job.firstRun(now); !next.Equal(recent.Add(cfg.Backup.Interval.Std())) {
		t.Errorf("first run %v, want %v", next, recent.Add(cfg.Backup.Interval.Std()))
	}
	if err := os.Remove(recentName); err != nil {
		t.Fatal(err)
	}
	if err := job.once(context.Background()); err != nil {
		t.Fatal(err)
	}
	names, _ := backup.List(dir)
	s := job.status()
	if len(names) != 2 || names[1] != s.LastFile || s.Kept != 2 || s.LastError != "" || s.LastBytes <= 0 {
		t.Errorf("after rotation %v, status %+v", names, s)
	}
}

// writeServerConfig writes a nex.yaml pointing at dataDir.
func writeServerConfig(t *testing.T, dataDir string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "nex.yaml")
	body := "server:\n  data_dir: " + filepath.ToSlash(dataDir) + "\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func runCmd(t *testing.T, f func([]string, io.Writer, io.Writer) int, args ...string) (int, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := f(args, &out, &errb)
	return code, out.String() + errb.String()
}

func TestBackupRestoreCommands(t *testing.T) {
	ts := startServer(t)
	ctx := context.Background()
	withMeta(t, ts.cfg.Server.DataDir, func(a *auth.Auth) {
		if _, _, err := a.CreateToken(ctx, "marker", auth.KindRead); err != nil {
			t.Fatal(err)
		}
	})
	liveCfg := writeServerConfig(t, ts.cfg.Server.DataDir)
	archive := filepath.Join(t.TempDir(), "online.tar.gz")

	// Online backup straight from the data directory of a running server.
	if code, out := runCmd(t, backupCommand, "--config", liveCfg, "--out", archive); code != 0 {
		t.Fatalf("backup: %d %s", code, out)
	}
	// Restore refuses while the server holds the data directory.
	if code, out := runCmd(t, restoreCommand, "--config", liveCfg, "--from", archive, "--force"); code != 1 || !strings.Contains(out, "in use") {
		t.Fatalf("restore into a running server's dir: %d %s", code, out)
	}
	if err := ts.stop(); err != nil {
		t.Fatal(err)
	}

	newDir := filepath.Join(t.TempDir(), "data")
	newCfg := writeServerConfig(t, newDir)
	if code, out := runCmd(t, restoreCommand, "--config", newCfg, "--from", archive); code != 0 {
		t.Fatalf("restore: %d %s", code, out)
	}
	if code, out := runCmd(t, restoreCommand, "--config", newCfg, "--from", archive); code != 1 || !strings.Contains(out, "not empty") {
		t.Fatalf("restore into non-empty dir: %d %s", code, out)
	}
	if code, out := runCmd(t, restoreCommand, "--config", newCfg, "--from", archive, "--force"); code != 0 || !strings.Contains(out, "pre-restore-") {
		t.Fatalf("restore --force: %d %s", code, out)
	}
	withMeta(t, newDir, func(a *auth.Auth) {
		toks, err := a.ListTokens(ctx)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, tk := range toks {
			found = found || tk.Name == "marker"
		}
		if !found {
			t.Error("restored meta.db lacks the token created before the backup")
		}
	})
	if code, _ := runCmd(t, backupCommand, "--config", newCfg); code != 1 {
		t.Error("backup without --out accepted")
	}
}
