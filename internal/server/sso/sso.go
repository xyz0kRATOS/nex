// Package sso implements dashboard sign-in through an OpenID Connect
// provider: the Authorization Code flow with PKCE (S256), state and nonce
// checks, ID token verification (signature via the provider's JWKS, issuer,
// audience, expiry) and the sign-in policy (verified email, allowed domains,
// group-to-role mapping). See docs/sso.md.
//
// The per-login state (state, nonce, PKCE verifier and where to go next)
// lives in an encrypted, authenticated cookie, so nothing is kept on the
// server between the redirect to the provider and the callback.
package sso

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
)

// FlowTTL bounds how long a user may take at the provider.
const FlowTTL = 10 * time.Minute

// requestTimeout bounds each call to the provider (discovery, token).
const requestTimeout = 15 * time.Second

// discoveryRetry spaces out discovery attempts while the provider is down.
const discoveryRetry = 10 * time.Second

// Failure is a failed sign-in. Reason is for the server log only: users get
// a generic error so they can't probe which check failed.
type Failure struct{ Reason string }

func (f *Failure) Error() string { return "sso: " + f.Reason }

func fail(format string, args ...any) error { return &Failure{Reason: fmt.Sprintf(format, args...)} }

// Provider runs sign-ins against one OIDC provider. It is safe for
// concurrent use.
type Provider struct {
	cfg         config.OIDCConfig
	redirectURL string
	client      *http.Client
	aead        cipher.AEAD
	// Now is the clock (tests).
	Now func() time.Time

	mu       sync.Mutex
	disc     *discovered
	discErr  error
	discLast time.Time
}

type discovered struct {
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
}

// New returns a Provider. Discovery happens on first use, so a provider that
// is down at startup doesn't stop the server. client may be nil.
func New(cfg config.OIDCConfig, redirectURL string, client *http.Client) (*Provider, error) {
	if client == nil {
		client = &http.Client{Timeout: requestTimeout}
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Provider{cfg: cfg, redirectURL: redirectURL, client: client, aead: aead, Now: time.Now}, nil
}

// DisplayName labels the login button.
func (p *Provider) DisplayName() string { return p.cfg.DisplayName }

// PasswordLogin reports whether email/password sign-in stays available.
func (p *Provider) PasswordLogin() bool { return p.cfg.PasswordLogin }

// RedirectURL is the callback registered with the provider.
func (p *Provider) RedirectURL() string { return p.redirectURL }

func (p *Provider) discover() (*discovered, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.disc != nil {
		return p.disc, nil
	}
	if p.discErr != nil && p.Now().Sub(p.discLast) < discoveryRetry {
		return nil, p.discErr
	}
	// The key set keeps this context (without its deadline) for later JWKS
	// fetches, so it carries the HTTP client and not a request's lifetime.
	ctx, cancel := context.WithTimeout(oidc.ClientContext(context.Background(), p.client), requestTimeout)
	defer cancel()
	prov, err := oidc.NewProvider(ctx, p.cfg.Issuer)
	if err != nil {
		p.discErr, p.discLast = fail("discovery: %v", err), p.Now()
		return nil, p.discErr
	}
	p.disc = &discovered{
		oauth: oauth2.Config{
			ClientID: p.cfg.ClientID, ClientSecret: p.cfg.ClientSecret,
			Endpoint: prov.Endpoint(), RedirectURL: p.redirectURL, Scopes: p.cfg.Scopes,
		},
		verifier: prov.VerifierContext(ctx, &oidc.Config{ClientID: p.cfg.ClientID, Now: p.Now}),
	}
	p.discErr = nil
	return p.disc, nil
}

// flow is the state kept in the flow cookie.
type flow struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Next     string `json:"r"`
	Expires  int64  `json:"e"`
}

const aad = "nex-oidc-flow-v1"

func (p *Provider) seal(f flow) (string, error) {
	plain, err := json.Marshal(f)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, p.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(p.aead.Seal(nonce, nonce, plain, []byte(aad))), nil
}

func (p *Provider) open(v string) (flow, error) {
	var f flow
	if v == "" || len(v) > 4096 {
		return f, fail("missing flow cookie")
	}
	b, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil || len(b) < p.aead.NonceSize() {
		return f, fail("malformed flow cookie")
	}
	plain, err := p.aead.Open(nil, b[:p.aead.NonceSize()], b[p.aead.NonceSize():], []byte(aad))
	if err != nil {
		return f, fail("flow cookie does not authenticate (forged, or the server restarted)")
	}
	if err := json.Unmarshal(plain, &f); err != nil {
		return f, fail("malformed flow cookie")
	}
	if p.Now().UnixNano() > f.Expires {
		return f, fail("sign-in took longer than %s", FlowTTL)
	}
	return f, nil
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Begin starts a sign-in: it returns the provider's authorization URL and
// the flow cookie value to set. next is where to go afterwards (sanitized).
func (p *Provider) Begin(next string) (authURL, cookie string, err error) {
	d, err := p.discover()
	if err != nil {
		return "", "", err
	}
	state, err := randomToken()
	if err != nil {
		return "", "", err
	}
	nonce, err := randomToken()
	if err != nil {
		return "", "", err
	}
	f := flow{
		State: state, Nonce: nonce, Verifier: oauth2.GenerateVerifier(), Next: SafeNext(next),
		Expires: p.Now().Add(FlowTTL).UnixNano(),
	}
	if cookie, err = p.seal(f); err != nil {
		return "", "", err
	}
	return d.oauth.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(f.Verifier)), cookie, nil
}

// Result is a completed sign-in.
type Result struct {
	Identity auth.OIDCIdentity
	// Next is the sanitized path to send the browser to.
	Next string
}

// Finish completes a sign-in from the callback's query and the flow cookie:
// it checks state, redeems the code (with the PKCE verifier), verifies the
// ID token and its nonce, and applies the sign-in policy.
func (p *Provider) Finish(ctx context.Context, cookie string, q url.Values) (Result, error) {
	f, err := p.open(cookie)
	if err != nil {
		return Result{}, err
	}
	if st := q.Get("state"); st == "" || subtle.ConstantTimeCompare([]byte(st), []byte(f.State)) != 1 {
		return Result{}, fail("state mismatch")
	}
	if e := q.Get("error"); e != "" {
		return Result{}, fail("provider returned error %q: %.200s", e, q.Get("error_description"))
	}
	code := q.Get("code")
	if code == "" {
		return Result{}, fail("callback without a code")
	}
	d, err := p.discover()
	if err != nil {
		return Result{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	ctx = context.WithValue(oidc.ClientContext(ctx, p.client), oauth2.HTTPClient, p.client)
	tok, err := d.oauth.Exchange(ctx, code, oauth2.VerifierOption(f.Verifier))
	if err != nil {
		return Result{}, fail("code exchange: %v", err)
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return Result{}, fail("token response has no id_token")
	}
	idt, err := d.verifier.Verify(ctx, raw)
	if err != nil {
		return Result{}, fail("id token: %v", err)
	}
	if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(f.Nonce)) != 1 {
		return Result{}, fail("id token nonce mismatch")
	}
	var claims map[string]any
	if err := idt.Claims(&claims); err != nil {
		return Result{}, fail("id token claims: %v", err)
	}
	id, err := p.policy(idt.Issuer, idt.Subject, claims)
	if err != nil {
		return Result{}, err
	}
	return Result{Identity: id, Next: SafeNext(f.Next)}, nil
}

// policy turns verified claims into an identity, or refuses it.
func (p *Provider) policy(issuer, sub string, claims map[string]any) (auth.OIDCIdentity, error) {
	c := p.cfg
	if sub == "" {
		return auth.OIDCIdentity{}, fail("id token has no sub")
	}
	email, _ := claims[c.EmailClaim].(string)
	email = strings.ToLower(strings.TrimSpace(email))
	at := strings.LastIndexByte(email, '@')
	if at <= 0 || at == len(email)-1 {
		return auth.OIDCIdentity{}, fail("claim %q is not an email address", c.EmailClaim)
	}
	// email_verified vouches for the "email" claim only. With another
	// email_claim (preferred_username, upn...) the value counts as verified
	// only when it is that same verified email: otherwise a user with a
	// verified email and a username they chose, like "admin@localhost",
	// would pass require_email_verified and could be linked by email.
	verified := boolClaim(claims["email_verified"])
	if c.EmailClaim != "email" {
		other, _ := claims["email"].(string)
		verified = verified && strings.EqualFold(strings.TrimSpace(other), email)
	}
	if c.RequireEmailVerified && !verified {
		return auth.OIDCIdentity{}, fail("email %s is not verified", email)
	}
	if len(c.AllowedEmailDomains) > 0 && !slices.Contains(c.AllowedEmailDomains, email[at+1:]) {
		return auth.OIDCIdentity{}, fail("email domain %q is not allowed", email[at+1:])
	}
	role, sync := c.DefaultRole, false
	if len(c.AdminGroups) > 0 {
		sync = true
		groups := stringsClaim(claims[c.GroupsClaim])
		for _, g := range c.AdminGroups {
			if slices.Contains(groups, g) {
				role = auth.RoleAdmin
				break
			}
		}
	}
	return auth.OIDCIdentity{
		Subject: auth.OIDCSubject(issuer, sub), Email: email, EmailVerified: verified,
		Role: role, SyncRole: sync, AutoCreate: c.AutoCreate, LinkByEmail: c.LinkByEmail,
	}, nil
}

// boolClaim accepts true and "true" (some providers send strings).
func boolClaim(v any) bool {
	switch b := v.(type) {
	case bool:
		return b
	case string:
		return strings.EqualFold(b, "true")
	}
	return false
}

// stringsClaim reads a list-of-strings claim; a single string is one item.
func stringsClaim(v any) []string {
	switch g := v.(type) {
	case string:
		return []string{g}
	case []any:
		out := make([]string, 0, len(g))
		for _, x := range g {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// DefaultNext is where sign-in lands when no (safe) target was given.
const DefaultNext = "/services"

// SafeNext returns target if it is a same-origin path of the dashboard, or
// DefaultNext. Mirrors web/src/lib/redirect.ts: browsers treat "\" like "/"
// and drop tabs and newlines, so "/\evil.example" or "/\t/evil.example" are
// protocol-relative URLs to another host; those are refused outright.
func SafeNext(target string) string {
	if len(target) > 2048 || !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") {
		return DefaultNext
	}
	if strings.ContainsFunc(target, func(r rune) bool { return r == '\\' || r < 0x20 || r == 0x7f }) {
		return DefaultNext
	}
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return DefaultNext
	}
	if u.Path == "/login" || strings.HasPrefix(u.Path, "/login/") || strings.HasPrefix(u.Path, "/api/") {
		return DefaultNext
	}
	return target
}
