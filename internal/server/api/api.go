// Package api serves nex-server's REST API under /api/v1. Reads need a read
// token (Authorization: Bearer nexr_...) or a dashboard session cookie;
// posting deploy events accepts an ingest token.
package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/alerts"
	"github.com/xyz0kRATOS/nex/internal/server/audit"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/backup"
	"github.com/xyz0kRATOS/nex/internal/server/incidents"
	"github.com/xyz0kRATOS/nex/internal/server/logmetric"
	"github.com/xyz0kRATOS/nex/internal/server/query"
	"github.com/xyz0kRATOS/nex/internal/server/saved"
	"github.com/xyz0kRATOS/nex/internal/server/slo"
	"github.com/xyz0kRATOS/nex/internal/server/sso"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/server/uptime"
)

// SessionCookie is the dashboard session cookie name.
const SessionCookie = "nex_session"

// Status reports server internals for /api/v1/status.
type Status func() map[string]any

// API holds handler dependencies.
type API struct {
	Engine     *query.Engine
	Auth       *auth.Auth
	Store      store.TelemetryStore
	Writer     *store.Writer
	Tail       *Hub
	Incidents  *incidents.Repo
	Saved      *saved.Repo
	SLOs       *slo.Service
	LogMetrics *logmetric.Registry
	Alerts     *alerts.Service // optional: alerting endpoints are mounted when set
	Uptime     *uptime.Service // optional
	Retention  config.RetentionConfig
	SessionTTL time.Duration
	Status     Status
	Log        *slog.Logger
	// TrustedProxies are reverse proxies whose X-Forwarded-For is believed.
	TrustedProxies []netip.Prefix
	// IncidentMgr resolves and reopens incidents by hand.
	IncidentMgr IncidentManager
	// AI features (docs/ai.md); Summarizer and Asker are nil when disabled.
	AI         AIInfo
	Summarizer incidents.Summarizer
	Asker      Asker
	// AIRequestsPerHour limits questions and summary regenerations per user.
	AIRequestsPerHour int
	// Browser describes browser monitoring setup (docs/browser.md).
	Browser BrowserInfo
	// SSO is OpenID Connect sign-in (docs/sso.md); nil when disabled.
	SSO *sso.Provider
	// PasswordLoginDisabled refuses email/password sign-in (only ever set
	// while SSO is enabled, so admins can't be locked out).
	PasswordLoginDisabled bool
	// OnLogin, if set, is called after every dashboard sign-in attempt,
	// password or SSO, successful or not (hook for an audit log).
	OnLogin func(context.Context, LoginEvent)
	// Audit records sign-ins and admin changes (optional: nil records nothing).
	Audit *audit.Log
	// Config is the running configuration, served redacted on the admin
	// settings page; ConfigSource is the file it was read from.
	Config       config.Config
	ConfigSource string
	// Backups streams backups (docs/backup.md); nil when the storage
	// backend can't make them.
	Backups *backup.Runner

	limiter    *limiter
	aiLimiter  *limiter
	sumLimiter *limiter
	ssoLimiter *limiter
}

// Register mounts the API on mux.
func (a *API) Register(mux *http.ServeMux) {
	a.limiter = newLimiter(10, time.Minute)
	a.aiLimiter = newLimiter(max(1, a.AIRequestsPerHour), time.Hour)
	a.sumLimiter = newLimiter(1, time.Minute)
	a.ssoLimiter = newLimiter(30, time.Minute)
	read := a.requireRead
	mux.HandleFunc("POST /api/v1/auth/login", a.login)
	mux.HandleFunc("GET /api/v1/auth/providers", a.providers)
	mux.HandleFunc("GET "+oidcLoginPath, a.oidcLogin)
	mux.HandleFunc("GET "+oidcCallbackPath, a.oidcCallback)
	mux.HandleFunc("POST /api/v1/auth/logout", a.logout)
	mux.Handle("GET /api/v1/auth/me", read(http.HandlerFunc(a.me)))

	mux.Handle("GET /api/v1/status", read(http.HandlerFunc(a.status)))
	mux.Handle("GET /api/v1/services", read(http.HandlerFunc(a.services)))
	mux.Handle("GET /api/v1/services/{name}/red", read(http.HandlerFunc(a.red)))
	mux.Handle("GET /api/v1/edges", read(http.HandlerFunc(a.edges)))
	mux.Handle("GET /api/v1/edges/red", read(http.HandlerFunc(a.edgeRED)))
	mux.Handle("GET /api/v1/health", read(http.HandlerFunc(a.health)))
	mux.Handle("GET /api/v1/services/{name}/error-origins", read(http.HandlerFunc(a.errorOrigins)))
	mux.Handle("GET /api/v1/logs", read(http.HandlerFunc(a.logs)))
	mux.Handle("GET /api/v1/logs/tail", read(http.HandlerFunc(a.tail)))
	mux.Handle("GET /api/v1/errors", read(http.HandlerFunc(a.topErrors)))
	mux.Handle("GET /api/v1/traces", read(http.HandlerFunc(a.traces)))
	mux.Handle("GET /api/v1/traces/{id}", read(http.HandlerFunc(a.trace)))
	mux.Handle("GET /api/v1/metrics", read(http.HandlerFunc(a.metricNames)))
	mux.Handle("GET /api/v1/metrics/query", read(http.HandlerFunc(a.metricQuery)))
	mux.Handle("GET /api/v1/events", read(http.HandlerFunc(a.events)))
	mux.Handle("GET /api/v1/incidents", read(http.HandlerFunc(a.incidents)))
	mux.Handle("GET /api/v1/incidents/{id}", read(http.HandlerFunc(a.incident)))
	mux.Handle("POST /api/v1/events", a.requireIngestOrAdmin(http.HandlerFunc(a.postEvent)))
	mux.Handle("GET /api/v1/logs/count", read(http.HandlerFunc(a.logCount)))
	mux.Handle("GET /api/v1/services/{name}/deploys", read(http.HandlerFunc(a.deploys)))
	a.registerObjects(mux)
	a.registerWorkflow(mux)
	a.registerAlerts(mux)
	a.registerLimits(mux)
	a.registerBrowser(mux)
	a.registerAdmin(mux)
	a.registerBackup(mux)
}

// ------------------------------------------------------------------- auth ---

type principalKey struct{}

// Principal is who made a request.
type Principal struct {
	User    *auth.User
	TokenID int64
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func (a *API) principal(r *http.Request, tokenKinds ...string) (Principal, bool) {
	if tok := bearer(r); tok != "" {
		for _, k := range tokenKinds {
			if id, _, err := a.Auth.VerifyToken(r.Context(), tok, k); err == nil {
				return Principal{TokenID: id}, true
			}
		}
		return Principal{}, false
	}
	if c, err := r.Cookie(SessionCookie); err == nil {
		if u, err := a.Auth.SessionUser(r.Context(), c.Value); err == nil {
			return Principal{User: &u}, true
		}
	}
	return Principal{}, false
}

func (a *API) requireRead(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := a.principal(r, auth.KindRead)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "authentication required: a read token or a session")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}

func (a *API) requireIngestOrAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := a.principal(r, auth.KindIngest)
		if !ok || (p.User != nil && p.User.Role != auth.RoleAdmin) {
			writeErr(w, http.StatusUnauthorized, "an ingest token or an admin session is required")
			return
		}
		// Cookie-authenticated writes must be JSON: a cross-site HTML form
		// can't send that content type without a CORS preflight, which
		// blocks request forgery even from a same-site (sibling) origin.
		if p.User != nil && !isJSON(r) {
			writeErr(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isJSON(r *http.Request) bool {
	ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && ct == "application/json"
}

func (a *API) login(w http.ResponseWriter, r *http.Request) {
	// Requiring JSON stops cross-site forms from logging a victim's browser
	// into an attacker's account (login CSRF).
	if !isJSON(r) {
		writeErr(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	ip := a.clientKey(r)
	if !a.limiter.allow(ip) {
		w.Header().Set("Retry-After", "60")
		writeErr(w, http.StatusTooManyRequests, "too many login attempts; try again in a minute")
		return
	}
	var body struct{ Email, Password string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "expected JSON {email, password}")
		return
	}
	// failed records a refused attempt: the email tried, never the password.
	failed := func(reason string) {
		a.loginEvent(r.Context(), LoginEvent{Method: LoginPassword, Email: body.Email, Reason: reason, Client: ip})
		e := a.auditEntry(r, audit.ActionLogin)
		e.Actor, e.Outcome = strings.ToLower(strings.TrimSpace(body.Email)), audit.OutcomeFailure
		e.Details = map[string]any{"reason": reason}
		a.record(r, e)
	}
	if a.PasswordLoginDisabled {
		failed("password sign-in is disabled")
		writeErr(w, http.StatusForbidden, "password sign-in is disabled; use single sign-on")
		return
	}
	u, err := a.Auth.Login(r.Context(), body.Email, body.Password)
	if err != nil {
		if errors.Is(err, auth.ErrInvalid) {
			failed("invalid email or password")
			writeErr(w, http.StatusUnauthorized, "invalid email or password")
			return
		}
		a.internal(w, err)
		return
	}
	secret, exp, err := a.Auth.CreateSession(r.Context(), u.ID, a.SessionTTL)
	if err != nil {
		a.internal(w, err)
		return
	}
	e := a.auditEntry(r, audit.ActionLogin)
	e.ActorKind, e.ActorID, e.Actor = audit.ActorUser, u.ID, u.Email
	a.record(r, e)
	// Secure follows the request scheme so plain-HTTP localhost installs work;
	// behind TLS (or a proxy setting X-Forwarded-Proto) it is always set.
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure is set whenever the request is HTTPS
		Name: SessionCookie, Value: secret, Path: "/", Expires: exp, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: isHTTPS(r),
	})
	a.loginEvent(r.Context(), LoginEvent{Method: LoginPassword, Success: true, UserID: u.ID, Email: u.Email, Role: u.Role, Client: ip})
	writeJSON(w, http.StatusOK, u)
}

func (a *API) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(SessionCookie); err == nil {
		if u, err := a.Auth.SessionUser(r.Context(), c.Value); err == nil {
			e := a.auditEntry(r, audit.ActionLogout)
			e.ActorKind, e.ActorID, e.Actor = audit.ActorUser, u.ID, u.Email
			a.record(r, e)
		}
		_ = a.Auth.DeleteSession(r.Context(), c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: SessionCookie, Value: "", Path: "/", MaxAge: -1, //nolint:gosec // expiring cookie; Secure follows the scheme
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: isHTTPS(r)})
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) me(w http.ResponseWriter, r *http.Request) {
	p, _ := r.Context().Value(principalKey{}).(Principal)
	if p.User != nil {
		writeJSON(w, http.StatusOK, p.User)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token_id": p.TokenID, "role": "read"})
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// clientIP returns the client's address. X-Forwarded-For is only believed
// when the connection comes from a trusted proxy; then the right-most entry
// that is not itself a trusted proxy is the client (entries further left
// are client-supplied and can be forged).
func (a *API) clientIP(r *http.Request) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	ip := ap.Addr().Unmap()
	if !a.trusted(ip) {
		return ip
	}
	hops := r.Header.Values("X-Forwarded-For")
	for i := len(hops) - 1; i >= 0; i-- {
		parts := strings.Split(hops[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			hop, err := netip.ParseAddr(strings.TrimSpace(parts[j]))
			if err != nil {
				return ip // malformed chain: fall back to the proxy itself
			}
			if hop = hop.Unmap(); !a.trusted(hop) {
				return hop
			}
		}
	}
	return ip
}

func (a *API) trusted(ip netip.Addr) bool {
	for _, p := range a.TrustedProxies {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// clientKey is the rate-limit key for a request: the client IPv4 address, or
// its IPv6 /64, since one host usually controls a whole /64.
func (a *API) clientKey(r *http.Request) string {
	ip := a.clientIP(r)
	if !ip.IsValid() {
		return r.RemoteAddr
	}
	if ip.Is6() {
		p, _ := ip.Prefix(64)
		return p.String()
	}
	return ip.String()
}

// limiter allows n attempts per window per key.
type limiter struct {
	mu     sync.Mutex
	n      int
	window time.Duration
	hits   map[string][]time.Time
}

// limiterPruneAt is the key count that triggers removing expired entries.
const limiterPruneAt = 10000

func newLimiter(n int, window time.Duration) *limiter {
	return &limiter{n: n, window: window, hits: map[string][]time.Time{}}
}

func (l *limiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	recent := l.hits[key][:0]
	for _, t := range l.hits[key] {
		if now.Sub(t) < l.window {
			recent = append(recent, t)
		}
	}
	if len(recent) >= l.n {
		l.hits[key] = recent
		return false
	}
	l.hits[key] = append(recent, now)
	if len(l.hits) > limiterPruneAt {
		// Drop only keys with no attempt inside the window. Clearing the whole
		// map would let a spray of addresses reset every client's counter;
		// pruning keeps memory proportional to attempts per window.
		for k, ts := range l.hits {
			if len(ts) == 0 || now.Sub(ts[len(ts)-1]) >= l.window {
				delete(l.hits, k)
			}
		}
	}
	return true
}

// ---------------------------------------------------------------- helpers ---

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (a *API) internal(w http.ResponseWriter, err error) {
	a.Log.Error("api error", "err", err)
	writeErr(w, http.StatusInternalServerError, "internal error")
}

// timeRange parses from/to. Accepted forms: RFC 3339, unix seconds or
// milliseconds, "now", and "now-<duration>" (e.g. now-15m, now-7d).
// Defaults: the last hour.
func timeRange(r *http.Request) (time.Time, time.Time, error) {
	now := time.Now()
	to, err := parseTime(r.URL.Query().Get("to"), now, now)
	if err != nil {
		return time.Time{}, time.Time{}, errors.New("to: " + err.Error())
	}
	from, err := parseTime(r.URL.Query().Get("from"), now, to.Add(-time.Hour))
	if err != nil {
		return time.Time{}, time.Time{}, errors.New("from: " + err.Error())
	}
	if !from.Before(to) {
		return time.Time{}, time.Time{}, errors.New("from must be before to")
	}
	return from, to, nil
}

func parseTime(s string, now, def time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return def, nil
	case s == "now":
		return now, nil
	case strings.HasPrefix(s, "now-"):
		d, err := config.ParseDuration(s[4:])
		if err != nil {
			return time.Time{}, err
		}
		return now.Add(-d.Std()), nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n > 1e12 {
			return time.UnixMilli(n), nil
		}
		return time.Unix(n, 0), nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, errors.New("use RFC 3339, unix seconds, or now-<duration>")
	}
	return t, nil
}

func intParam(r *http.Request, name string, def int) int {
	if v, err := strconv.Atoi(r.URL.Query().Get(name)); err == nil {
		return v
	}
	return def
}

func durParam(r *http.Request, name string) (time.Duration, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, nil
	}
	d, err := config.ParseDuration(v)
	return d.Std(), err
}

func decodeHexID(s string, n int) ([]byte, bool) {
	b, err := hex.DecodeString(strings.ToLower(s))
	return b, err == nil && len(b) == n
}
