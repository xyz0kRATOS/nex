package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestBrowserTokens(t *testing.T) {
	a := newAuth(t)
	ctx := context.Background()
	secret, tok, err := a.CreateBrowserToken(ctx, "shop", "shop-web", []string{"https://Shop.Example.com/", "https://*.example.org", "https://shop.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, "nexb_") || tok.Kind != KindBrowser {
		t.Fatalf("secret %q token %+v", secret, tok)
	}
	bt, err := a.VerifyBrowserToken(ctx, secret)
	if err != nil {
		t.Fatal(err)
	}
	if bt.Service != "shop-web" || len(bt.Origins) != 2 || bt.Origins[0] != "https://shop.example.com" {
		t.Fatalf("browser token %+v", bt)
	}
	// Cached second lookup.
	if bt2, err := a.VerifyBrowserToken(ctx, secret); err != nil || bt2.Service != "shop-web" {
		t.Fatalf("cached verify: %+v %v", bt2, err)
	}

	// A browser token is useless anywhere else, and other kinds don't work here.
	// "" (any kind) still excludes browser tokens: they are public.
	for _, k := range []string{KindIngest, KindRead, ""} {
		if _, _, err := a.VerifyToken(ctx, secret, k); !errors.Is(err, ErrInvalid) {
			t.Errorf("browser token accepted by VerifyToken(%q)", k)
		}
		if _, err := a.Verify(ctx, secret, k); !errors.Is(err, ErrInvalid) {
			t.Errorf("browser token accepted by Verify(%q)", k)
		}
	}
	if ti, err := a.Verify(ctx, secret, KindBrowser); err != nil || ti.Kind != KindBrowser {
		t.Errorf("explicit browser kind: %+v %v", ti, err)
	}
	if toks, err := a.ListTokens(ctx); err != nil || len(toks) != 1 || toks[0].Service != "shop-web" || len(toks[0].Origins) != 2 {
		t.Errorf("list: %+v %v", toks, err)
	}
	ingest, _, _ := a.CreateToken(ctx, "agent", KindIngest)
	if ti, err := a.Verify(ctx, ingest, ""); err != nil || ti.Kind != KindIngest {
		t.Errorf("ingest token with kind \"\": %+v %v", ti, err)
	}
	if _, err := a.VerifyBrowserToken(ctx, ingest); !errors.Is(err, ErrInvalid) {
		t.Errorf("ingest token accepted as browser token: %v", err)
	}
	// A browser-kind token without a service (not made by CreateBrowserToken) is refused.
	bare, _, err := a.CreateToken(ctx, "bare", KindBrowser)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.VerifyBrowserToken(ctx, bare); !errors.Is(err, ErrInvalid) {
		t.Errorf("token without service accepted: %v", err)
	}

	if err := a.RevokeToken(ctx, tok.Prefix); err != nil {
		t.Fatal(err)
	}
	if _, err := a.VerifyBrowserToken(ctx, secret); !errors.Is(err, ErrInvalid) {
		t.Errorf("revoked token accepted: %v", err)
	}

	for _, bad := range []struct {
		svc     string
		origins []string
	}{
		{"", nil},
		{"bad service", nil},
		{"ok", []string{"ftp://x.com"}},
		{"ok", []string{"https://x.com/path"}},
		{"ok", []string{"https://user@x.com"}},
		{"ok", []string{"https://*"}},
		{"ok", make([]string, MaxBrowserOrigins+1)},
	} {
		if _, _, err := a.CreateBrowserToken(ctx, "x", bad.svc, bad.origins); err == nil {
			t.Errorf("CreateBrowserToken(%q, %v) succeeded", bad.svc, bad.origins)
		}
	}
	if _, err := a.VerifyBrowserToken(ctx, "nexb_nope"); !errors.Is(err, ErrInvalid) {
		t.Errorf("unknown token: %v", err)
	}
}

func TestOriginAllowed(t *testing.T) {
	any := BrowserToken{}
	if !any.OriginAllowed("") || !any.OriginAllowed("https://anything.test") {
		t.Error("a token without origins should allow any origin")
	}
	tok := BrowserToken{Origins: []string{"https://shop.example.com", "https://*.example.org", "http://localhost:3000"}}
	for origin, want := range map[string]bool{
		"https://shop.example.com":      true,
		"https://SHOP.example.com":      true,
		"https://shop.example.com:443":  true,
		"http://shop.example.com":       false,
		"https://evil.com":              false,
		"https://shop.example.com.evil": false,
		"https://a.example.org":         true,
		"https://a.b.example.org":       true,
		"https://example.org":           false,
		"https://badexample.org":        false,
		"http://localhost:3000":         true,
		"http://localhost:3001":         false,
		"":                              false,
		"null":                          false,
	} {
		if got := tok.OriginAllowed(origin); got != want {
			t.Errorf("OriginAllowed(%q) = %v, want %v", origin, got, want)
		}
	}
}

func TestNormalizeOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"https://Shop.Example.com/": "https://shop.example.com",
		"http://localhost:80":       "http://localhost",
		"http://localhost:8080":     "http://localhost:8080",
		"https://*.example.com":     "https://*.example.com",
	} {
		if got, err := NormalizeOrigin(in); err != nil || got != want {
			t.Errorf("NormalizeOrigin(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "example.com", "https://", "https://x.com?q", "https://x.com#f", "https://x.com:0", "https://x.com:99999", "javascript:alert(1)"} {
		if _, err := NormalizeOrigin(bad); err == nil {
			t.Errorf("NormalizeOrigin(%q) accepted", bad)
		}
	}
}
