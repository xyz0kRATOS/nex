package cli

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xyz0kRATOS/nex/internal/config"
)

func testApp(healthURL string, ran *bool) App {
	return App{
		Name:      "nex-test",
		Summary:   "test",
		Validate:  (*config.Config).ValidateServer,
		HealthURL: func(*config.Config) string { return healthURL },
		Run: func(context.Context, config.Loaded, *slog.Logger) error {
			*ran = true
			return nil
		},
	}
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "nex.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func run(app App, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := Main(app, args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestCommands(t *testing.T) {
	var ran bool
	good := writeConfig(t, "agent: {server: {token: hunter2}}\n")
	bad := writeConfig(t, "log: {level: loud}\n")
	app := testApp("", &ran)

	if code, out, _ := run(app, "version"); code != 0 || !strings.HasPrefix(out, "nex-test ") {
		t.Errorf("version: %d %q", code, out)
	}
	code, out, _ := run(app, "config", "print", "--config", good)
	if code != 0 || strings.Contains(out, "hunter2") || !strings.Contains(out, "# source: "+good) {
		t.Errorf("config print: %d\n%s", code, out)
	}
	if code, _, _ := run(app, "--config", good, "config", "validate"); code != 0 {
		t.Errorf("config validate good: %d", code)
	}
	if code, _, errs := run(app, "--config", bad, "config", "validate"); code != 1 || !strings.Contains(errs, "log.level") {
		t.Errorf("config validate bad: %d %q", code, errs)
	}
	if code, _, _ := run(app, "--config", bad); code != 1 || ran {
		t.Errorf("run with invalid config should fail before Run: %d ran=%v", code, ran)
	}
	if code, _, _ := run(app, "--config", good, "run"); code != 0 || !ran {
		t.Errorf("run: %d ran=%v", code, ran)
	}
	if code, _, _ := run(app, "--config", good, "bogus"); code != 2 {
		t.Errorf("unknown command: %d", code)
	}
	if code, _, _ := run(app, "--config", filepath.Join(t.TempDir(), "missing.yaml"), "run"); code != 1 {
		t.Errorf("missing explicit config: %d", code)
	}
	if code, _, _ := run(app, "--help"); code != 0 {
		t.Errorf("help: %d", code)
	}
}

func TestHealthcheckCommand(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer ok.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()
	cfg := writeConfig(t, "")
	var ran bool
	if code, _, errs := run(testApp(ok.URL, &ran), "--config", cfg, "healthcheck"); code != 0 {
		t.Errorf("healthy: %d %s", code, errs)
	}
	if code, _, _ := run(testApp(down.URL, &ran), "--config", cfg, "healthcheck"); code != 1 {
		t.Errorf("unhealthy: %d", code)
	}
}

func TestLocalURL(t *testing.T) {
	cases := []struct {
		listen string
		tls    bool
		want   string
	}{
		{":8080", false, "http://127.0.0.1:8080/healthz"},
		{"0.0.0.0:8080", true, "https://127.0.0.1:8080/healthz"},
		{"127.0.0.1:13133", false, "http://127.0.0.1:13133/healthz"},
		{"[::]:9000", false, "http://127.0.0.1:9000/healthz"},
		{"[::1]:9000", false, "http://[::1]:9000/healthz"},
		{"bad", false, ""},
	}
	for _, c := range cases {
		if got := LocalURL(c.listen, c.tls, "/healthz"); got != c.want {
			t.Errorf("LocalURL(%q) = %q, want %q", c.listen, got, c.want)
		}
	}
}

func TestExtraCommands(t *testing.T) {
	var ran bool
	var got []string
	app := testApp("", &ran)
	app.Commands = map[string]Command{"backup": {Summary: "make a backup", Usage: "backup --out FILE", Run: func(args []string, stdout, _ io.Writer) int {
		got = args
		_, _ = stdout.Write([]byte("did backup"))
		return 3
	}}}
	code, out, _ := run(app, "--config", "x.yaml", "backup", "--out", "b.tar.gz")
	if code != 3 || out != "did backup" || strings.Join(got, " ") != "--config x.yaml --out b.tar.gz" || ran {
		t.Fatalf("backup: %d %q %v ran=%v", code, out, got, ran)
	}
	if _, _, errs := run(app, "--help"); !strings.Contains(errs, "make a backup") || !strings.Contains(errs, "nex-test backup --out FILE") {
		t.Errorf("help lacks the command:\n%s", errs)
	}
	if code, _, _ := run(app, "--config", "x.yaml", "bogus"); code != 1 && code != 2 {
		t.Errorf("unknown command: %d", code)
	}
}
