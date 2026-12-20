package main

import (
	"bytes"
	"strings"
	"testing"
)

func ctl(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestTokenAndUserCommands(t *testing.T) {
	dir := t.TempDir()
	code, secret, errs := ctl(t, "--data-dir", dir, "token", "create", "--kind", "ingest", "--name", "web-1")
	if code != 0 || !strings.HasPrefix(secret, "nexi_") || !strings.Contains(errs, "not shown again") {
		t.Fatalf("token create: %d %q %q", code, secret, errs)
	}
	code, list, _ := ctl(t, "--data-dir", dir, "token", "list")
	if code != 0 || !strings.Contains(list, "web-1") || !strings.Contains(list, "active") {
		t.Fatalf("token list: %d\n%s", code, list)
	}
	if code, _, _ := ctl(t, "--data-dir", dir, "token", "revoke", secret[:9]); code != 0 {
		t.Fatalf("revoke: %d", code)
	}
	if _, list, _ := ctl(t, "--data-dir", dir, "token", "list"); !strings.Contains(list, "revoked") {
		t.Fatalf("not revoked:\n%s", list)
	}
	if code, _, _ := ctl(t, "--data-dir", dir, "token", "create", "--kind", "admin", "--name", "x"); code != 1 {
		t.Fatal("bad kind accepted")
	}

	code, pw, _ := ctl(t, "--data-dir", dir, "user", "create", "--email", "dev@example.com", "--role", "viewer")
	if code != 0 || len(strings.TrimSpace(pw)) != 20 {
		t.Fatalf("user create: %d %q", code, pw)
	}
	if code, out, _ := ctl(t, "--data-dir", dir, "user", "passwd", "--email", "dev@example.com", "--password", "a long enough password"); code != 0 || out != "" {
		t.Fatalf("passwd: %d %q", code, out)
	}
	if code, _, _ := ctl(t, "--data-dir", dir, "user", "passwd", "--email", "ghost@example.com"); code != 1 {
		t.Fatal("unknown user accepted")
	}
	if code, out, _ := ctl(t, "version"); code != 0 || !strings.HasPrefix(out, "nexctl ") {
		t.Fatal("version")
	}
	if code, _, _ := ctl(t, "--data-dir", dir+"/missing", "token", "list"); code != 1 {
		t.Fatal("missing data dir accepted")
	}
}

func TestBrowserToken(t *testing.T) {
	dir := t.TempDir()
	code, secret, errs := ctl(t, "--data-dir", dir, "token", "create", "--kind", "browser", "--name", "shop",
		"--service", "shop-web", "--origin", "https://shop.example.com", "--origin", "https://www.example.com,https://*.example.org")
	if code != 0 || !strings.HasPrefix(secret, "nexb_") || !strings.Contains(errs, `data-key="`+strings.TrimSpace(secret)+`"`) {
		t.Fatalf("browser token create: %d %q %q", code, secret, errs)
	}
	if _, list, _ := ctl(t, "--data-dir", dir, "token", "list"); !strings.Contains(list, "browser") ||
		!strings.Contains(list, "service=shop-web origins=https://shop.example.com,https://www.example.com,https://*.example.org") {
		t.Fatalf("token list:\n%s", list)
	}
	// The service defaults to the name.
	if code, _, errs := ctl(t, "--data-dir", dir, "token", "create", "--kind", "browser", "--name", "blog"); code != 0 {
		t.Fatalf("default service: %d %s", code, errs)
	}
	for _, args := range [][]string{
		{"--kind", "browser", "--name", "x", "--origin", "shop.example.com"},
		{"--kind", "browser", "--name", "bad name"},
		{"--kind", "ingest", "--name", "x", "--origin", "https://shop.example.com"},
		{"--kind", "read", "--name", "x", "--service", "svc"},
		{"--name", "x", "--origin", "https://shop.example.com"},   // --origin without --kind browser
		{"--kind", "browser", "--name", "x", "--rate", "logs=10"}, // quotas are for ingest tokens
		{"--kind", "ingest", "--name", "x", "--service", "svc", "--rate", "logs=10"},
	} {
		if code, _, _ := ctl(t, append([]string{"--data-dir", dir, "token", "create"}, args...)...); code != 1 {
			t.Errorf("%v accepted", args)
		}
	}
	// Rates can't be set on a browser token, and update can't change origins.
	for _, args := range [][]string{
		{"token", "update", "1", "--rate", "logs=10"},
		{"token", "update", "1", "--rate", "logs=10", "--origin", "https://a.example.com"},
	} {
		if code, _, _ := ctl(t, append([]string{"--data-dir", dir}, args...)...); code != 1 {
			t.Errorf("%v accepted", args)
		}
	}
	// Only the two browser tokens exist: the rejected commands created nothing.
	if _, list, _ := ctl(t, "--data-dir", dir, "token", "list"); strings.Count(list, "\n") != 3 {
		t.Errorf("rejected commands created tokens:\n%s", list)
	}
}

func TestAuditList(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("USER", "ops")
	code, secret, _ := ctl(t, "--data-dir", dir, "token", "create", "--kind", "ingest", "--name", "web-1", "--rate", "logs=10")
	if code != 0 {
		t.Fatal("token create")
	}
	if code, _, _ := ctl(t, "--data-dir", dir, "token", "update", "1", "--rate", "spans=5"); code != 0 {
		t.Fatal("token update")
	}
	if code, _, _ := ctl(t, "--data-dir", dir, "token", "revoke", "1"); code != 0 {
		t.Fatal("token revoke")
	}
	code, pw, _ := ctl(t, "--data-dir", dir, "user", "create", "--email", "dev@example.com")
	if code != 0 {
		t.Fatal("user create")
	}
	if code, _, _ := ctl(t, "--data-dir", dir, "user", "passwd", "--email", "dev@example.com", "--password", "another long password"); code != 0 {
		t.Fatal("passwd")
	}

	code, out, _ := ctl(t, "--data-dir", dir, "audit", "list")
	if code != 0 {
		t.Fatalf("audit list: %d", code)
	}
	for _, s := range []string{"token.create", "token.rates", "token.revoke", "user.create", "user.password_reset", "nexctl (ops)", "dev@example.com", secret[:9]} {
		if !strings.Contains(out, s) {
			t.Errorf("audit list lacks %q:\n%s", s, out)
		}
	}
	for _, s := range []string{strings.TrimSpace(secret), strings.TrimSpace(pw), "another long password"} {
		if strings.Contains(out, s) {
			t.Errorf("secret %q in audit list:\n%s", s, out)
		}
	}
	if _, out, _ := ctl(t, "--data-dir", dir, "audit", "list", "--action", "user", "--since", "1h"); strings.Contains(out, "token.") || !strings.Contains(out, "user.create") {
		t.Errorf("filtered list:\n%s", out)
	}
	if _, out, errs := ctl(t, "--data-dir", dir, "audit", "list", "--limit", "2"); strings.Count(out, "\n") != 3 || !strings.Contains(errs, "more entries") {
		t.Errorf("limit: %q %q", out, errs)
	}
	if code, _, _ := ctl(t, "--data-dir", dir, "audit", "list", "--since", "last tuesday"); code != 1 {
		t.Error("bad --since accepted")
	}
}
