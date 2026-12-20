package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/xyz0kRATOS/nex/internal/server/audit"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/sso"
)

// Single sign-on routes (docs/sso.md).
const (
	oidcLoginPath    = "/api/v1/auth/oidc/login"
	oidcCallbackPath = "/api/v1/auth/oidc/callback"
	// oidcCookie carries the encrypted per-login state (state, nonce, PKCE
	// verifier, next) between the redirect to the provider and the callback.
	oidcCookie     = "nex_oidc"
	oidcCookiePath = "/api/v1/auth/oidc/"
	// ssoErrorPage is where every failed SSO sign-in lands. Which check
	// failed is only in the server log.
	ssoErrorPage = "/login?error=sso"
)

// errSSORateLimited refuses a sign-in start or callback over the client's
// budget. Like rate-limited password attempts, these are not written to the
// audit log (a flood would drown it) and are logged at warn.
var errSSORateLimited = errors.New("too many sign-in attempts from this client")

// Login methods reported in LoginEvent.
const (
	LoginPassword = "password"
	LoginOIDC     = "oidc"
)

// LoginEvent describes one dashboard sign-in attempt, for an audit log.
type LoginEvent struct {
	Method  string // LoginPassword or LoginOIDC
	Success bool
	UserID  int64  // 0 on failure
	Email   string // the account's email, or the email tried (may be empty)
	Role    string // on success
	Reason  string // on failure; for operators only, never shown to the user
	Client  string // client address (rate-limit key)
}

func (a *API) loginEvent(ctx context.Context, ev LoginEvent) {
	if a.OnLogin != nil {
		a.OnLogin(ctx, ev)
	}
}

type providersResponse struct {
	// Password reports whether email/password sign-in is accepted.
	Password bool          `json:"password"`
	OIDC     *oidcProvider `json:"oidc,omitempty"`
}

type oidcProvider struct {
	Name     string `json:"name"`
	LoginURL string `json:"login_url"`
}

// providers tells the login page which sign-in methods to offer. Public.
func (a *API) providers(w http.ResponseWriter, _ *http.Request) {
	out := providersResponse{Password: !a.PasswordLoginDisabled}
	if a.SSO != nil {
		out.OIDC = &oidcProvider{Name: a.SSO.DisplayName(), LoginURL: oidcLoginPath}
	}
	writeJSON(w, http.StatusOK, out)
}

// oidcLogin starts an SSO sign-in: it sets the flow cookie and redirects to
// the provider. ?next= is where to go afterwards (same-origin paths only).
func (a *API) oidcLogin(w http.ResponseWriter, r *http.Request) {
	if a.SSO == nil {
		writeErr(w, http.StatusNotFound, "single sign-on is not enabled")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	client := a.clientKey(r)
	if !a.ssoLimiter.allow(client) {
		a.ssoFail(w, r, client, fmt.Errorf("start: %w", errSSORateLimited))
		return
	}
	authURL, cookie, err := a.SSO.Begin(r.URL.Query().Get("next"))
	if err != nil {
		a.ssoFail(w, r, client, err)
		return
	}
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure is set whenever the request is HTTPS
		Name: oidcCookie, Value: cookie, Path: oidcCookiePath, MaxAge: int(sso.FlowTTL.Seconds()),
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: isHTTPS(r),
	})
	http.Redirect(w, r, authURL, http.StatusFound) //nolint:gosec // the configured provider's authorization endpoint, not user input
}

// oidcCallback finishes an SSO sign-in and creates a dashboard session.
func (a *API) oidcCallback(w http.ResponseWriter, r *http.Request) {
	if a.SSO == nil {
		writeErr(w, http.StatusNotFound, "single sign-on is not enabled")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	client := a.clientKey(r)
	// The flow cookie is single-use: clear it whatever happens.
	var flow string
	if c, err := r.Cookie(oidcCookie); err == nil {
		flow = c.Value
	}
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // expiring cookie; Secure follows the scheme
		Name: oidcCookie, Value: "", Path: oidcCookiePath, MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: isHTTPS(r),
	})
	// Same budget as password sign-in: each callback can cost a token
	// request to the provider.
	if !a.limiter.allow(client) {
		a.ssoFail(w, r, client, fmt.Errorf("callback: %w", errSSORateLimited))
		return
	}
	res, err := a.SSO.Finish(r.Context(), flow, r.URL.Query())
	if err != nil {
		a.ssoFail(w, r, client, err)
		return
	}
	u, err := a.Auth.OIDCUser(r.Context(), res.Identity)
	if err != nil {
		a.ssoFail(w, r, client, err, res.Identity.Email)
		return
	}
	secret, exp, err := a.Auth.CreateSession(r.Context(), u.ID, a.SessionTTL)
	if err != nil {
		a.ssoFail(w, r, client, err, u.Email)
		return
	}
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure is set whenever the request is HTTPS
		Name: SessionCookie, Value: secret, Path: "/", Expires: exp, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: isHTTPS(r),
	})
	a.Log.Info("sso sign-in", "user_id", u.ID, "email", u.Email, "role", u.Role, "client", client)
	ev := LoginEvent{Method: LoginOIDC, Success: true, UserID: u.ID, Email: u.Email, Role: u.Role, Client: client}
	a.loginEvent(r.Context(), ev)
	a.auditSSO(r, ev)
	http.Redirect(w, r, res.Next, http.StatusSeeOther)
}

// ssoFail logs why a sign-in failed and sends the browser to the login page
// with a generic error.
func (a *API) ssoFail(w http.ResponseWriter, r *http.Request, client string, err error, email ...string) {
	ev := LoginEvent{Method: LoginOIDC, Reason: err.Error(), Client: client}
	if len(email) > 0 {
		ev.Email = email[0]
	}
	var f *sso.Failure
	limited := errors.Is(err, errSSORateLimited)
	switch {
	case limited, errors.As(err, &f), errors.Is(err, auth.ErrNoAccount), errors.Is(err, auth.ErrEmailTaken):
		a.Log.Warn("sso sign-in failed", "reason", ev.Reason, "email", ev.Email, "client", client)
	default:
		a.Log.Error("sso sign-in failed", "err", err, "client", client)
	}
	a.loginEvent(r.Context(), ev)
	if !limited {
		a.auditSSO(r, ev)
	}
	http.Redirect(w, r, ssoErrorPage, http.StatusSeeOther)
}

// auditSSO records an SSO sign-in attempt in the audit log, the way
// password sign-ins are recorded in login.
func (a *API) auditSSO(r *http.Request, ev LoginEvent) {
	e := a.auditEntry(r, audit.ActionLogin)
	e.Details = map[string]any{"method": LoginOIDC}
	if ev.Success {
		e.ActorKind, e.ActorID, e.Actor = audit.ActorUser, ev.UserID, ev.Email
	} else {
		e.Actor, e.Outcome = strings.ToLower(strings.TrimSpace(ev.Email)), audit.OutcomeFailure
		e.Details["reason"] = ev.Reason
	}
	a.record(r, e)
}
