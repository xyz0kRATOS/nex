package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/audit"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/sso"
	"github.com/xyz0kRATOS/nex/internal/server/sso/ssotest"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

const nexBase = "http://nex.test"

// ssoEnv is a nex API with SSO against a mock provider.
type ssoEnv struct {
	t     *testing.T
	api   *API
	mux   *http.ServeMux
	idp   *ssotest.Provider
	auth  *auth.Auth
	audit *audit.Log

	mu     sync.Mutex
	events []LoginEvent
}

func newSSOEnv(t *testing.T, mut func(*config.OIDCConfig)) *ssoEnv {
	t.Helper()
	st, err := sqlite.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	idp := ssotest.New(t, "nex-client", "client-secret-value")
	cfg := config.Default().Server.Auth.OIDC
	cfg.Enabled, cfg.Issuer, cfg.ClientID, cfg.ClientSecret, cfg.DisplayName = true, idp.Issuer, idp.ClientID, idp.ClientSecret, "Acme ID"
	if mut != nil {
		mut(&cfg)
	}
	p, err := sso.New(cfg, nexBase+config.OIDCCallbackPath, idp.Client())
	if err != nil {
		t.Fatal(err)
	}
	e := &ssoEnv{t: t, idp: idp, auth: auth.New(st.Meta), audit: audit.New(st.Meta)}
	e.api = &API{
		Auth: e.auth, SSO: p, SessionTTL: time.Hour, Audit: e.audit,
		Log:                   slog.New(slog.NewTextHandler(io.Discard, nil)),
		PasswordLoginDisabled: !cfg.PasswordLogin,
	}
	e.api.OnLogin = func(_ context.Context, ev LoginEvent) {
		e.mu.Lock()
		e.events = append(e.events, ev)
		e.mu.Unlock()
	}
	e.mux = http.NewServeMux()
	e.api.Register(e.mux)
	return e
}

func (e *ssoEnv) do(method, target string, body io.Reader, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, nexBase+target, body)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, r)
	return w
}

func cookie(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// start begins a sign-in and returns the provider URL and flow cookie.
func (e *ssoEnv) start(next string) (string, *http.Cookie) {
	e.t.Helper()
	w := e.do(http.MethodGet, "/api/v1/auth/oidc/login?next="+url.QueryEscape(next), nil)
	if w.Code != http.StatusFound {
		e.t.Fatalf("login start: %d %s", w.Code, w.Body)
	}
	c := cookie(w, oidcCookie)
	if c == nil || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != oidcCookiePath || c.MaxAge <= 0 {
		e.t.Fatalf("flow cookie %+v", c)
	}
	return w.Header().Get("Location"), c
}

// callback delivers the provider's redirect back to nex.
func (e *ssoEnv) callback(cb string, flow *http.Cookie) *httptest.ResponseRecorder {
	e.t.Helper()
	u, err := url.Parse(cb)
	if err != nil {
		e.t.Fatal(err)
	}
	if u.Path != config.OIDCCallbackPath {
		e.t.Fatalf("callback path %q", u.Path)
	}
	var cs []*http.Cookie
	if flow != nil {
		cs = append(cs, flow)
	}
	return e.do(http.MethodGet, u.RequestURI(), nil, cs...)
}

// login runs a whole sign-in with the given claims.
func (e *ssoEnv) login(next string, claims map[string]any, opt ...ssotest.AuthorizeOptions) *httptest.ResponseRecorder {
	e.t.Helper()
	authURL, flow := e.start(next)
	cb, err := e.idp.Authorize(authURL, claims, opt...)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.callback(cb, flow)
}

func (e *ssoEnv) lastEvent() LoginEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.events) == 0 {
		e.t.Fatal("no login event")
	}
	return e.events[len(e.events)-1]
}

// signedIn asserts a successful sign-in and returns the session's user.
func (e *ssoEnv) signedIn(w *httptest.ResponseRecorder, wantNext string) auth.User {
	e.t.Helper()
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != wantNext {
		e.t.Fatalf("callback: %d Location=%q (want %q); last event %+v", w.Code, w.Header().Get("Location"), wantNext, e.lastEvent())
	}
	sc := cookie(w, SessionCookie)
	if sc == nil || !sc.HttpOnly || sc.SameSite != http.SameSiteLaxMode {
		e.t.Fatalf("session cookie %+v", sc)
	}
	if fc := cookie(w, oidcCookie); fc == nil || fc.MaxAge >= 0 {
		e.t.Fatalf("flow cookie not cleared: %+v", fc)
	}
	u, err := e.auth.SessionUser(context.Background(), sc.Value)
	if err != nil {
		e.t.Fatal(err)
	}
	return u
}

// refused asserts a failed sign-in: generic error page, no session.
func (e *ssoEnv) refused(w *httptest.ResponseRecorder, reason string) {
	e.t.Helper()
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != ssoErrorPage {
		e.t.Fatalf("callback: %d Location=%q, want the SSO error page", w.Code, w.Header().Get("Location"))
	}
	if cookie(w, SessionCookie) != nil {
		e.t.Fatal("session cookie set on a failed sign-in")
	}
	if strings.Contains(w.Header().Get("Location"), reason) {
		e.t.Fatal("failure reason leaked to the browser")
	}
	if ev := e.lastEvent(); ev.Success || ev.Method != LoginOIDC || !strings.Contains(ev.Reason, reason) {
		e.t.Fatalf("event %+v, want failure containing %q", ev, reason)
	}
}

var ann = map[string]any{"sub": "u-ann", "email": "ann@example.com", "email_verified": true}

func with(base map[string]any, kv ...any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for i := 0; i < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}

func TestSSOHappyPath(t *testing.T) {
	e := newSSOEnv(t, nil)
	u := e.signedIn(e.login("/traces?service=web", ann), "/traces?service=web")
	if u.Email != "ann@example.com" || u.Role != auth.RoleViewer {
		t.Fatalf("user %+v", u)
	}
	src, linked, err := e.auth.UserAuthSource(context.Background(), u.ID)
	if err != nil || src != auth.SourceOIDC || !linked {
		t.Fatalf("auth source %q linked=%v err=%v", src, linked, err)
	}
	if ev := e.lastEvent(); !ev.Success || ev.UserID != u.ID || ev.Method != LoginOIDC {
		t.Fatalf("event %+v", ev)
	}
	// The same identity signs in to the same account, even with a new email.
	u2 := e.signedIn(e.login("", with(ann, "email", "ann.new@example.com")), sso.DefaultNext)
	if u2.ID != u.ID {
		t.Fatalf("second login made a new account: %+v vs %+v", u2, u)
	}
	// SSO-only accounts have no password.
	if _, err := e.auth.Login(context.Background(), "ann@example.com", ""); err == nil {
		t.Fatal("empty password accepted for an SSO account")
	}
}

func TestSSORefusals(t *testing.T) {
	cases := []struct {
		name   string
		mut    func(*config.OIDCConfig)
		claims map[string]any
		opt    ssotest.AuthorizeOptions
		reason string
	}{
		{name: "bad nonce", claims: with(ann, "nonce", "attacker-nonce"), reason: "nonce"},
		{name: "missing nonce", claims: with(ann, "nonce", nil), reason: "nonce"},
		{name: "wrong audience", claims: with(ann, "aud", "another-client"), reason: "audience"},
		{name: "expired token", claims: with(ann, "exp", time.Now().Add(-time.Hour).Unix()), reason: "expired"},
		{name: "wrong issuer", claims: with(ann, "iss", "https://evil.example"), reason: "different provider"},
		{name: "bad signature", claims: ann, opt: ssotest.AuthorizeOptions{BadSignature: true}, reason: "signature"},
		{name: "unverified email", claims: with(ann, "email_verified", false), reason: "not verified"},
		{name: "no email_verified claim", claims: with(ann, "email_verified", nil), reason: "not verified"},
		{name: "no email", claims: with(ann, "email", nil), reason: "not an email"},
		{
			name: "disallowed domain", claims: with(ann, "email", "ann@evil.example"), reason: "not allowed",
			mut: func(c *config.OIDCConfig) { c.AllowedEmailDomains = []string{"example.com"} },
		},
		{
			name: "subdomain is not the domain", claims: with(ann, "email", "ann@x.example.com"), reason: "not allowed",
			mut: func(c *config.OIDCConfig) { c.AllowedEmailDomains = []string{"example.com"} },
		},
		{
			name: "jit off", claims: ann, reason: "auto_create is off",
			mut: func(c *config.OIDCConfig) { c.AutoCreate = false },
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newSSOEnv(t, c.mut)
			e.refused(e.login("/traces", c.claims, c.opt), c.reason)
			if n, _ := e.auth.UserCount(context.Background()); n != 0 {
				t.Fatalf("%d users created", n)
			}
		})
	}
}

func TestSSOUnverifiedEmailAllowedWhenNotRequired(t *testing.T) {
	e := newSSOEnv(t, func(c *config.OIDCConfig) { c.RequireEmailVerified = false })
	e.signedIn(e.login("", with(ann, "email_verified", nil)), sso.DefaultNext)
}

func TestSSOStateChecks(t *testing.T) {
	e := newSSOEnv(t, nil)

	// Tampered state.
	authURL, flow := e.start("/x")
	cb, err := e.idp.Authorize(authURL, ann)
	if err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(cb, "state=", "state=x", 1)
	e.refused(e.callback(bad, flow), "state")

	// No flow cookie (e.g. a callback link sent to a victim: login CSRF).
	authURL, _ = e.start("/x")
	cb, _ = e.idp.Authorize(authURL, ann)
	e.refused(e.callback(cb, nil), "cookie")

	// Another browser's flow cookie.
	authURL, _ = e.start("/x")
	_, other := e.start("/x")
	cb, _ = e.idp.Authorize(authURL, ann)
	e.refused(e.callback(cb, other), "state")

	// Replaying a completed callback: the code is single-use, and the flow
	// cookie was cleared by the browser.
	authURL, flow = e.start("/x")
	cb, _ = e.idp.Authorize(authURL, ann)
	e.signedIn(e.callback(cb, flow), "/x")
	e.refused(e.callback(cb, flow), "code exchange")

	// The provider reports an error (user cancelled).
	authURL, flow = e.start("/x")
	st, _ := url.Parse(authURL)
	e.refused(e.callback(config.OIDCCallbackPath+"?error=access_denied&state="+url.QueryEscape(st.Query().Get("state")), flow), "access_denied")
}

func TestSSOGroupRoleMapping(t *testing.T) {
	e := newSSOEnv(t, func(c *config.OIDCConfig) {
		c.GroupsClaim, c.AdminGroups = "roles", []string{"nex-admins"}
	})
	u := e.signedIn(e.login("", with(ann, "roles", []string{"dev", "nex-admins"})), sso.DefaultNext)
	if u.Role != auth.RoleAdmin {
		t.Fatalf("role %q, want admin", u.Role)
	}
	// Removed from the group at the provider: demoted at the next login.
	u = e.signedIn(e.login("", with(ann, "roles", []string{"dev"})), sso.DefaultNext)
	if u.Role != auth.RoleViewer {
		t.Fatalf("role %q, want viewer after re-sync", u.Role)
	}
	// A single-string claim counts as one group.
	u = e.signedIn(e.login("", with(ann, "roles", "nex-admins")), sso.DefaultNext)
	if u.Role != auth.RoleAdmin {
		t.Fatalf("role %q, want admin", u.Role)
	}
}

func TestSSONoRoleSyncWithoutMapping(t *testing.T) {
	e := newSSOEnv(t, nil)
	u := e.signedIn(e.login("", ann), sso.DefaultNext)
	// An admin promotes the user in nex; SSO logins keep that role.
	if _, err := e.api.Auth.OIDCUser(context.Background(), auth.OIDCIdentity{
		Subject: auth.OIDCSubject(e.idp.Issuer, "u-ann"), Email: "ann@example.com", Role: auth.RoleAdmin, SyncRole: true,
	}); err != nil {
		t.Fatal(err)
	}
	u = e.signedIn(e.login("", ann), sso.DefaultNext)
	if u.Role != auth.RoleAdmin {
		t.Fatalf("role %q, want admin kept", u.Role)
	}
}

func TestSSOJITOffAllowsLinkedUsers(t *testing.T) {
	e := newSSOEnv(t, func(c *config.OIDCConfig) { c.AutoCreate = false })
	ctx := context.Background()
	// An account already linked (e.g. created while auto_create was on).
	if _, err := e.auth.OIDCUser(ctx, auth.OIDCIdentity{
		Subject: auth.OIDCSubject(e.idp.Issuer, "u-ann"), Email: "ann@example.com",
		Role: auth.RoleViewer, AutoCreate: true,
	}); err != nil {
		t.Fatal(err)
	}
	e.signedIn(e.login("", ann), sso.DefaultNext)
	e.refused(e.login("", map[string]any{"sub": "u-bob", "email": "bob@example.com", "email_verified": true}), "auto_create is off")
}

func TestSSOEmailLinking(t *testing.T) {
	ctx := context.Background()
	// Off (default): a local account with the same email is not taken over.
	e := newSSOEnv(t, nil)
	local, err := e.auth.CreateUser(ctx, "ann@example.com", "a long enough password", auth.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	e.refused(e.login("", ann), "cannot be linked")

	// On: linked, keeps its role and password.
	e = newSSOEnv(t, func(c *config.OIDCConfig) { c.LinkByEmail = true })
	local, err = e.auth.CreateUser(ctx, "ann@example.com", "a long enough password", auth.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	// Never on an unverified email, even when verification isn't required.
	e.api.SSO = mustProvider(t, e, func(c *config.OIDCConfig) { c.LinkByEmail, c.RequireEmailVerified = true, false })
	e.refused(e.login("", with(ann, "email_verified", false)), "cannot be linked")
	e.api.SSO = mustProvider(t, e, func(c *config.OIDCConfig) { c.LinkByEmail = true })
	u := e.signedIn(e.login("", ann), sso.DefaultNext)
	if u.ID != local.ID || u.Role != auth.RoleAdmin {
		t.Fatalf("linked user %+v, want %+v", u, local)
	}
	src, linked, _ := e.auth.UserAuthSource(ctx, u.ID)
	if src != auth.SourceLocal || !linked {
		t.Fatalf("source %q linked %v", src, linked)
	}
	if _, err := e.auth.Login(ctx, "ann@example.com", "a long enough password"); err != nil {
		t.Fatalf("password stopped working after linking: %v", err)
	}
	// A second identity with the same email can't take the linked account.
	e.refused(e.login("", with(ann, "sub", "u-impostor")), "cannot be linked")
}

func mustProvider(t *testing.T, e *ssoEnv, mut func(*config.OIDCConfig)) *sso.Provider {
	t.Helper()
	cfg := config.Default().Server.Auth.OIDC
	cfg.Enabled, cfg.Issuer, cfg.ClientID, cfg.ClientSecret = true, e.idp.Issuer, e.idp.ClientID, e.idp.ClientSecret
	mut(&cfg)
	p, err := sso.New(cfg, nexBase+config.OIDCCallbackPath, e.idp.Client())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSSOOpenRedirect(t *testing.T) {
	e := newSSOEnv(t, nil)
	for _, next := range []string{
		"https://evil.example/", "//evil.example", "/\\evil.example", "/\t/evil.example", "\\\\evil.example",
		"javascript:alert(1)", "/login?redirect=//evil.example", "http:evil.example",
	} {
		w := e.login(next, ann)
		e.signedIn(w, sso.DefaultNext)
	}
}

func TestPasswordLoginDisabled(t *testing.T) {
	e := newSSOEnv(t, func(c *config.OIDCConfig) { c.PasswordLogin = false })
	if _, err := e.auth.CreateUser(context.Background(), "admin@localhost", "a long enough password", auth.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	w := e.do(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"admin@localhost","password":"a long enough password"}`))
	if w.Code != http.StatusForbidden || cookie(w, SessionCookie) != nil {
		t.Fatalf("password login: %d %s", w.Code, w.Body)
	}
	// The refused attempt is in the audit log, like any failed sign-in.
	if ev := e.lastEvent(); ev.Success || ev.Method != LoginPassword || ev.Reason != "password sign-in is disabled" {
		t.Fatalf("event %+v", ev)
	}
	pg, err := e.audit.List(context.Background(), audit.Filter{Action: audit.ActionLogin})
	if err != nil {
		t.Fatal(err)
	}
	if len(pg.Entries) != 1 || pg.Entries[0].Outcome != audit.OutcomeFailure || pg.Entries[0].Actor != "admin@localhost" ||
		pg.Entries[0].Details["reason"] != "password sign-in is disabled" || strings.Contains(fmt.Sprint(pg.Entries[0].Details), "long enough") {
		t.Fatalf("audit = %+v", pg.Entries)
	}
	var p providersResponse
	w = e.do(http.MethodGet, "/api/v1/auth/providers", nil)
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if p.Password || p.OIDC == nil || p.OIDC.Name != "Acme ID" || p.OIDC.LoginURL != oidcLoginPath {
		t.Fatalf("providers %+v", p)
	}
	if strings.Contains(w.Body.String(), "client-secret-value") {
		t.Fatal("client secret in providers response")
	}
	// SSO still works.
	e.signedIn(e.login("", ann), sso.DefaultNext)
}

func TestPasswordLoginEvents(t *testing.T) {
	e := newSSOEnv(t, nil)
	if _, err := e.auth.CreateUser(context.Background(), "admin@localhost", "a long enough password", auth.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	w := e.do(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"admin@localhost","password":"wrong password!"}`))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("bad password: %d", w.Code)
	}
	if ev := e.lastEvent(); ev.Success || ev.Method != LoginPassword {
		t.Fatalf("event %+v", ev)
	}
	w = e.do(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"admin@localhost","password":"a long enough password"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	if ev := e.lastEvent(); !ev.Success || ev.Role != auth.RoleAdmin {
		t.Fatalf("event %+v", ev)
	}
}

func TestProvidersWithoutSSO(t *testing.T) {
	a := &API{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	mux := http.NewServeMux()
	a.Register(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/auth/providers", nil))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"password":true}` {
		t.Fatalf("providers: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("oidc login without SSO: %d", w.Code)
	}
}

func TestSSOCallbackRateLimited(t *testing.T) {
	e := newSSOEnv(t, nil)
	for range 10 {
		e.do(http.MethodGet, oidcCallbackPath+"?state=x&code=y", nil)
	}
	before := e.idp.TokenRequests()
	authURL, flow := e.start("/x")
	cb, _ := e.idp.Authorize(authURL, ann)
	e.refused(e.callback(cb, flow), "too many")
	if e.idp.TokenRequests() != before {
		t.Fatal("rate-limited callback still redeemed the code")
	}
	// Like rate-limited password attempts, refusals by the limiter stay out
	// of the audit log (docs/admin.md); the ten forged callbacks are in it.
	p, err := e.audit.List(context.Background(), audit.Filter{Action: audit.ActionLogin})
	if err != nil {
		t.Fatal(err)
	}
	for _, en := range p.Entries {
		if strings.Contains(fmt.Sprint(en.Details["reason"]), "too many") {
			t.Fatalf("rate-limited attempt audited: %+v", en)
		}
	}
	if len(p.Entries) != 10 {
		t.Fatalf("%d audit entries, want the 10 forged callbacks", len(p.Entries))
	}
}

func TestSSOSignInsAreAudited(t *testing.T) {
	e := newSSOEnv(t, func(c *config.OIDCConfig) { c.AllowedEmailDomains = []string{"example.com"} })
	u := e.signedIn(e.login("", ann), sso.DefaultNext)
	e.refused(e.login("", with(ann, "sub", "other", "email", "eve@evil.test")), "domain")
	p, err := e.audit.List(context.Background(), audit.Filter{Action: audit.ActionLogin})
	if err != nil {
		t.Fatal(err)
	}
	var ok, failed bool
	for _, en := range p.Entries {
		raw, _ := json.Marshal(en)
		if strings.Contains(string(raw), "client-secret-value") {
			t.Fatalf("secret in audit entry: %s", raw)
		}
		switch {
		case en.Outcome == audit.OutcomeSuccess && en.ActorID == u.ID && en.Details["method"] == LoginOIDC:
			ok = true
		case en.Outcome == audit.OutcomeFailure && en.Details["method"] == LoginOIDC && strings.Contains(fmt.Sprint(en.Details["reason"]), "evil.test"):
			failed = true
		}
	}
	if !ok || !failed || len(p.Entries) != 2 {
		t.Fatalf("audit entries = %+v", p.Entries)
	}
}
