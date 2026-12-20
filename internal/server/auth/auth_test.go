package auth

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

func newAuth(t *testing.T) *Auth {
	t.Helper()
	s, err := sqlite.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return New(s.Meta)
}

func TestTokens(t *testing.T) {
	a := newAuth(t)
	ctx := context.Background()
	secret, tok, err := a.CreateToken(ctx, "web-1", KindIngest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, "nexi_") || len(secret) != 37 || tok.Prefix != secret[:9] {
		t.Fatalf("secret %q token %+v", secret, tok)
	}
	if _, kind, err := a.VerifyToken(ctx, secret, KindIngest); err != nil || kind != KindIngest {
		t.Fatalf("verify: %v", err)
	}
	if _, _, err := a.VerifyToken(ctx, secret, KindRead); !errors.Is(err, ErrInvalid) {
		t.Fatal("ingest token must not pass as read token")
	}
	if _, _, err := a.VerifyToken(ctx, secret+"x", ""); !errors.Is(err, ErrInvalid) {
		t.Fatal("tampered token accepted")
	}
	if err := a.RevokeToken(ctx, tok.Prefix); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.VerifyToken(ctx, secret, ""); !errors.Is(err, ErrInvalid) {
		t.Fatal("revoked token accepted")
	}
	if _, _, err := a.CreateToken(ctx, "x", "admin"); err == nil {
		t.Fatal("bad kind accepted")
	}
	list, _ := a.ListTokens(ctx)
	if len(list) != 1 || !list[0].Revoked {
		t.Fatalf("list = %+v", list)
	}
	if err := a.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestBackupToken(t *testing.T) {
	a := newAuth(t)
	ctx := context.Background()
	secret, tok, err := a.CreateToken(ctx, "cron", KindBackup)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, "nexk_") || tok.Kind != KindBackup {
		t.Fatalf("secret %q token %+v", secret, tok)
	}
	if _, kind, err := a.VerifyToken(ctx, secret, KindBackup); err != nil || kind != KindBackup {
		t.Fatalf("verify: %v", err)
	}
	// It is good for backups only: not as a generic or read token.
	for _, k := range []string{"", KindRead, KindIngest} {
		if _, _, err := a.VerifyToken(ctx, secret, k); !errors.Is(err, ErrInvalid) {
			t.Errorf("backup token accepted as %q", k)
		}
	}
}

func TestUsersAndSessions(t *testing.T) {
	a := newAuth(t)
	ctx := context.Background()
	if _, err := a.CreateUser(ctx, "Ops@Example.com", "short", RoleAdmin); err == nil {
		t.Fatal("short password accepted")
	}
	u, err := a.CreateUser(ctx, "Ops@Example.com", "correct horse battery", RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Login(ctx, "ops@example.com", "wrong password!!"); !errors.Is(err, ErrInvalid) {
		t.Fatal("wrong password accepted")
	}
	if _, err := a.Login(ctx, "nobody@example.com", "correct horse battery"); !errors.Is(err, ErrInvalid) {
		t.Fatal("unknown user accepted")
	}
	got, err := a.Login(ctx, " OPS@example.com ", "correct horse battery")
	if err != nil || got.ID != u.ID || got.Role != RoleAdmin {
		t.Fatalf("login: %+v %v", got, err)
	}
	sess, _, err := a.CreateSession(ctx, u.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if su, err := a.SessionUser(ctx, sess); err != nil || su.Email != "ops@example.com" {
		t.Fatalf("session user: %+v %v", su, err)
	}
	_ = a.DeleteSession(ctx, sess)
	if _, err := a.SessionUser(ctx, sess); !errors.Is(err, ErrInvalid) {
		t.Fatal("deleted session still valid")
	}
	expired, _, _ := a.CreateSession(ctx, u.ID, -time.Second)
	if _, err := a.SessionUser(ctx, expired); !errors.Is(err, ErrInvalid) {
		t.Fatal("expired session valid")
	}
	if err := a.PruneSessions(ctx); err != nil {
		t.Fatal(err)
	}
	live, _, _ := a.CreateSession(ctx, u.ID, time.Hour)
	other, err := a.CreateUser(ctx, "viewer@example.com", "a viewer password", RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	otherSess, _, _ := a.CreateSession(ctx, other.ID, time.Hour)
	if err := a.SetPassword(ctx, "ops@example.com", "another long password"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SessionUser(ctx, live); !errors.Is(err, ErrInvalid) {
		t.Fatal("session survived a password change")
	}
	if _, err := a.SessionUser(ctx, otherSess); err != nil {
		t.Fatalf("another user's session was revoked: %v", err)
	}
	if err := a.SetPassword(ctx, "nobody@example.com", "another long password"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown user: %v", err)
	}
}

func TestBootstrap(t *testing.T) {
	a := newAuth(t)
	ctx := context.Background()
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	tokenFile := filepath.Join(t.TempDir(), "shared", "agent-token")
	cfg := config.AuthConfig{BootstrapAdminEmail: "admin@localhost", AgentTokenFile: tokenFile}

	if err := a.Bootstrap(ctx, cfg, log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "password=") {
		t.Fatal("generated admin password must be printed once")
	}
	b, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	first := strings.TrimSpace(string(b))
	if _, _, err := a.VerifyToken(ctx, first, KindIngest); err != nil {
		t.Fatalf("provisioned token invalid: %v", err)
	}

	logs.Reset()
	if err := a.Bootstrap(ctx, cfg, log); err != nil { // second start: nothing changes
		t.Fatal(err)
	}
	b, _ = os.ReadFile(tokenFile)
	if strings.TrimSpace(string(b)) != first || strings.Contains(logs.String(), "password=") {
		t.Fatal("second start must keep the token and not create another admin")
	}
	if n, _ := a.UserCount(ctx); n != 1 {
		t.Fatalf("users = %d", n)
	}

	_ = a.RevokeToken(ctx, first[:9])
	if err := a.Bootstrap(ctx, cfg, log); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(tokenFile)
	if strings.TrimSpace(string(b)) == first {
		t.Fatal("revoked token should be replaced")
	}
}

func TestListAndGetUsers(t *testing.T) {
	a := newAuth(t)
	ctx := context.Background()
	v, err := a.CreateUser(ctx, "zed@example.com", "correct horse battery", RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.CreateUser(ctx, "amy@example.com", "correct horse battery", RoleAdmin); err != nil {
		t.Fatal(err)
	}
	list, err := a.ListUsers(ctx)
	if err != nil || len(list) != 2 || list[0].Email != "amy@example.com" || list[1].Role != RoleViewer {
		t.Fatalf("list = %+v %v", list, err)
	}
	if u, err := a.GetUser(ctx, v.ID); err != nil || u.Email != "zed@example.com" {
		t.Fatalf("get = %+v %v", u, err)
	}
	if _, err := a.GetUser(ctx, 999); !errors.Is(err, ErrNoUser) {
		t.Fatalf("unknown user: %v", err)
	}
}
