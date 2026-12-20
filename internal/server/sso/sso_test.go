package sso

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/sso/ssotest"
)

func TestSafeNext(t *testing.T) {
	ok := []string{"/services", "/traces?service=web#x", "/logs/abc", "/%2F%2Fevil.example"}
	for _, s := range ok {
		if got := SafeNext(s); got != s {
			t.Errorf("SafeNext(%q) = %q, want unchanged", s, got)
		}
	}
	bad := []string{
		"", "services", "https://evil.example", "//evil.example", "/\\evil.example", "\\\\evil.example",
		"/\t/evil.example", "/\n/evil.example", "/login", "/login?redirect=/x", "/login/x",
		"javascript:alert(1)", "/api/v1/auth/oidc/login", "///evil.example", "http:/evil.example",
		"/" + strings.Repeat("a", 3000),
	}
	for _, s := range bad {
		if got := SafeNext(s); got != DefaultNext {
			t.Errorf("SafeNext(%q) = %q, want %q", s, got, DefaultNext)
		}
	}
}

func testProvider(t *testing.T, mut func(*config.OIDCConfig)) (*Provider, *ssotest.Provider) {
	t.Helper()
	idp := ssotest.New(t, "nex-client", "s3cret")
	cfg := config.Default().Server.Auth.OIDC
	cfg.Enabled, cfg.Issuer, cfg.ClientID, cfg.ClientSecret = true, idp.Issuer, idp.ClientID, idp.ClientSecret
	if mut != nil {
		mut(&cfg)
	}
	p, err := New(cfg, "http://nex.test"+config.OIDCCallbackPath, idp.Client())
	if err != nil {
		t.Fatal(err)
	}
	return p, idp
}

func TestFlowCookie(t *testing.T) {
	p, _ := testProvider(t, nil)
	authURL, cookie, err := p.Begin("/traces")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(authURL)
	if u.Query().Get("code_challenge_method") != "S256" || u.Query().Get("nonce") == "" || u.Query().Get("state") == "" {
		t.Fatalf("auth URL lacks PKCE/nonce/state: %s", authURL)
	}
	f, err := p.open(cookie)
	if err != nil {
		t.Fatal(err)
	}
	if f.Next != "/traces" || f.State != u.Query().Get("state") || strings.Contains(cookie, f.Verifier) {
		t.Fatalf("flow %+v", f)
	}
	// Tampering is detected.
	b := []byte(cookie)
	b[len(b)/2] ^= 1
	if _, err := p.open(string(b)); err == nil {
		t.Fatal("tampered cookie accepted")
	}
	// Another server instance (another key) can't read it.
	p2, _ := testProvider(t, nil)
	if _, err := p2.open(cookie); err == nil {
		t.Fatal("cookie from another key accepted")
	}
	// Expiry.
	p.Now = func() time.Time { return time.Now().Add(FlowTTL + time.Minute) }
	if _, err := p.open(cookie); err == nil {
		t.Fatal("expired flow accepted")
	}
}

func TestFinish(t *testing.T) {
	p, idp := testProvider(t, func(c *config.OIDCConfig) { c.AdminGroups = []string{"nex-admins"} })
	authURL, cookie, err := p.Begin("/x")
	if err != nil {
		t.Fatal(err)
	}
	cb, err := idp.Authorize(authURL, map[string]any{"sub": "u1", "email": "Ann@Example.com", "email_verified": "true", "groups": []string{"dev", "nex-admins"}})
	if err != nil {
		t.Fatal(err)
	}
	cbu, _ := url.Parse(cb)
	res, err := p.Finish(context.Background(), cookie, cbu.Query())
	if err != nil {
		t.Fatal(err)
	}
	want := auth.OIDCIdentity{
		Subject: idp.Issuer + " u1", Email: "ann@example.com", EmailVerified: true,
		Role: auth.RoleAdmin, SyncRole: true, AutoCreate: true,
	}
	if res.Identity != want || res.Next != "/x" {
		t.Fatalf("result %+v", res)
	}
	// The provider reporting an error is a failure, after the state check.
	authURL, cookie, _ = p.Begin("")
	st, _ := url.Parse(authURL)
	_, err = p.Finish(context.Background(), cookie, url.Values{"state": {st.Query().Get("state")}, "error": {"access_denied"}})
	var f *Failure
	if !errors.As(err, &f) || !strings.Contains(f.Reason, "access_denied") {
		t.Fatalf("err = %v", err)
	}
}

func TestEmailVerifiedOnlyVouchesForEmailClaim(t *testing.T) {
	p := &Provider{cfg: config.Default().Server.Auth.OIDC}
	p.cfg.EmailClaim = "preferred_username"
	p.cfg.RequireEmailVerified = false
	for _, tc := range []struct {
		name     string
		claims   map[string]any
		verified bool
	}{
		// A verified email says nothing about a username the user may pick.
		{"other value", map[string]any{"preferred_username": "admin@localhost", "email": "eve@example.com", "email_verified": true}, false},
		{"same value", map[string]any{"preferred_username": "Ann@Example.com", "email": "ann@example.com", "email_verified": true}, true},
		{"no email claim", map[string]any{"preferred_username": "ann@example.com", "email_verified": true}, false},
		{"unverified", map[string]any{"preferred_username": "ann@example.com", "email": "ann@example.com"}, false},
	} {
		id, err := p.policy("https://idp", "u1", tc.claims)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if id.EmailVerified != tc.verified {
			t.Errorf("%s: verified = %v, want %v", tc.name, id.EmailVerified, tc.verified)
		}
	}
	// So require_email_verified refuses it too.
	p.cfg.RequireEmailVerified = true
	if _, err := p.policy("https://idp", "u1", map[string]any{"preferred_username": "admin@localhost", "email": "eve@example.com", "email_verified": true}); err == nil {
		t.Fatal("unrelated verified email accepted for preferred_username")
	}
}

func TestDiscoveryFailureIsRetriedLater(t *testing.T) {
	p, idp := testProvider(t, nil)
	idp.Server.Close()
	if _, _, err := p.Begin(""); err == nil {
		t.Fatal("begin succeeded without a provider")
	}
	// Within discoveryRetry the cached error is returned without a request.
	if _, _, err := p.Begin(""); err == nil || !strings.Contains(err.Error(), "discovery") {
		t.Fatalf("err = %v", err)
	}
}

func TestClaimHelpers(t *testing.T) {
	if !boolClaim(true) || !boolClaim("TRUE") || boolClaim("yes") || boolClaim(nil) || boolClaim(1.0) {
		t.Fatal("boolClaim")
	}
	if g := stringsClaim([]any{"a", 1.0, "b"}); len(g) != 2 || g[1] != "b" {
		t.Fatalf("stringsClaim list = %v", g)
	}
	if g := stringsClaim("solo"); len(g) != 1 || g[0] != "solo" {
		t.Fatalf("stringsClaim string = %v", g)
	}
	if stringsClaim(map[string]any{}) != nil {
		t.Fatal("stringsClaim map")
	}
}
