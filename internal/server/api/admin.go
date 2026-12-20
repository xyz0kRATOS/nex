package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/audit"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/version"
)

// Admin pages (docs/admin.md): users, API tokens, the audit log and the
// effective settings. Every route needs an admin session; API tokens get
// 403 (managing users and tokens with a token would let a leaked read
// token mint more). Writes need Content-Type application/json (requireUser).

func (a *API) registerAdmin(mux *http.ServeMux) {
	adm := func(f http.HandlerFunc) http.Handler { return a.rejectTokens(a.requireAdmin(f)) }

	mux.Handle("GET /api/v1/admin/users", adm(a.adminListUsers))
	mux.Handle("POST /api/v1/admin/users", adm(a.adminCreateUser))
	mux.Handle("DELETE /api/v1/admin/users/{id}", adm(a.adminDeleteUser))
	mux.Handle("PUT /api/v1/admin/users/{id}/role", adm(a.adminSetRole))
	mux.Handle("POST /api/v1/admin/users/{id}/reset-password", adm(a.adminResetPassword))
	mux.Handle("POST /api/v1/admin/users/{id}/revoke-sessions", adm(a.adminRevokeSessions))

	mux.Handle("GET /api/v1/admin/tokens", adm(a.adminListTokens))
	mux.Handle("POST /api/v1/admin/tokens", adm(a.adminCreateToken))
	mux.Handle("PUT /api/v1/admin/tokens/{id}/rates", adm(a.adminSetRates))
	mux.Handle("DELETE /api/v1/admin/tokens/{id}", adm(a.adminRevokeToken))

	mux.Handle("GET /api/v1/admin/audit", adm(a.adminAudit))
	mux.Handle("GET /api/v1/admin/settings", adm(a.adminSettings))
}

// rejectTokens answers 403 to a request carrying a valid API token, so
// scripts get "forbidden" rather than "unauthenticated" on admin routes.
func (a *API) rejectTokens(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bearer(r) != "" {
			if p, ok := a.principal(r, auth.KindRead, auth.KindIngest); ok && p.User == nil {
				writeErr(w, http.StatusForbidden, "admin endpoints need an admin session; API tokens can't use them")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// ------------------------------------------------------------------ audit ---

// auditState lets the generic admin-request hook know that the handler
// recorded a specific entry already.
type auditState struct{ recorded bool }

type auditStateKey struct{}

// auditEntry starts an entry for r: actor from the request's principal and
// the client address.
func (a *API) auditEntry(r *http.Request, action string) audit.Entry {
	e := audit.Entry{Action: action, ActorKind: audit.ActorAnonymous}
	if ip := a.clientIP(r); ip.IsValid() {
		e.IP = ip.String()
	}
	p, _ := r.Context().Value(principalKey{}).(Principal)
	switch {
	case p.User != nil:
		e.ActorKind, e.ActorID, e.Actor = audit.ActorUser, p.User.ID, p.User.Email
	case p.TokenID != 0:
		e.ActorKind, e.ActorID, e.Actor = audit.ActorToken, p.TokenID, "token #"+strconv.FormatInt(p.TokenID, 10)
	}
	return e
}

// record stores an audit entry. Failures are logged, not returned: the
// change already happened and the client should see its result.
func (a *API) record(r *http.Request, e audit.Entry) {
	if st, ok := r.Context().Value(auditStateKey{}).(*auditState); ok {
		st.recorded = true
	}
	if a.Audit == nil {
		return
	}
	// The request may be cancelled once the response is written.
	if err := a.Audit.Record(context.WithoutCancel(r.Context()), e); err != nil && a.Log != nil {
		a.Log.Warn("audit: record", "action", e.Action, "err", err)
	}
}

func isMutating(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// auditAdminRequest wraps an admin handler: a mutating request that the
// handler did not record itself is recorded as admin.request with its
// method, route pattern, path ids and response status. Bodies are never
// recorded: they can hold secrets (channel URLs, passwords).
func (a *API) auditAdminRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isMutating(r.Method) {
			next.ServeHTTP(w, r)
			return
		}
		st := &auditState{}
		sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		r = r.WithContext(context.WithValue(r.Context(), auditStateKey{}, st))
		next.ServeHTTP(sw, r)
		if st.recorded {
			return
		}
		e := a.auditEntry(r, audit.ActionAdminRequest)
		e.TargetType, e.TargetID = routeTarget(r)
		e.Details = map[string]any{"method": r.Method, "route": r.Pattern, "status": sw.code}
		e.Outcome = outcomeFor(sw.code)
		a.record(r, e)
	})
}

// recordDenied records a mutating request by a signed-in non-admin.
func (a *API) recordDenied(r *http.Request) {
	if !isMutating(r.Method) {
		return
	}
	e := a.auditEntry(r, audit.ActionAdminRequest)
	e.TargetType, e.TargetID = routeTarget(r)
	e.Details = map[string]any{"method": r.Method, "route": r.Pattern, "status": http.StatusForbidden}
	e.Outcome = audit.OutcomeDenied
	a.record(r, e)
}

func outcomeFor(code int) string {
	if code >= 400 {
		return audit.OutcomeFailure
	}
	return audit.OutcomeSuccess
}

// routeTarget derives the target from the route: the path before the first
// wildcard ("slos" for /api/v1/slos/{id}) and the id or name in the path.
func routeTarget(r *http.Request) (string, string) {
	pat := r.Pattern
	if _, p, ok := strings.Cut(pat, " "); ok {
		pat = p
	}
	pat = strings.TrimPrefix(pat, "/api/v1/")
	if i := strings.Index(pat, "{"); i >= 0 {
		pat = pat[:i]
	}
	typ := strings.Trim(pat, "/")
	for _, k := range []string{"id", "name"} {
		if v := r.PathValue(k); v != "" {
			return typ, v
		}
	}
	return typ, ""
}

// statusWriter remembers the response status.
type statusWriter struct {
	http.ResponseWriter
	code        int
	wroteHeader bool
}

func (s *statusWriter) WriteHeader(code int) {
	if !s.wroteHeader {
		s.code, s.wroteHeader = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	s.wroteHeader = true
	return s.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (a *API) adminAudit(w http.ResponseWriter, r *http.Request) {
	format, ok := exportFormat(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	now := time.Now()
	f := audit.Filter{
		Actor: strings.TrimSpace(q.Get("actor")), Action: strings.TrimSpace(q.Get("action")),
		Outcome: strings.TrimSpace(q.Get("outcome")), Limit: intParam(r, "limit", 100),
	}
	var err error
	if f.Since, err = parseTime(q.Get("since"), now, time.Time{}); err != nil {
		writeErr(w, http.StatusBadRequest, "since: "+err.Error())
		return
	}
	if f.Until, err = parseTime(q.Get("until"), now, time.Time{}); err != nil {
		writeErr(w, http.StatusBadRequest, "until: "+err.Error())
		return
	}
	if c := q.Get("cursor"); c != "" {
		if f.Cursor, err = strconv.ParseInt(c, 10, 64); err != nil || f.Cursor <= 0 {
			writeErr(w, http.StatusBadRequest, "cursor must be a positive number")
			return
		}
	}
	if format == "" {
		page, err := a.Audit.List(r.Context(), f)
		if err != nil {
			a.internal(w, err)
			return
		}
		writeJSON(w, http.StatusOK, page)
		return
	}
	// Downloads walk every matching page (up to maxAuditExport entries).
	const maxAuditExport = 100000
	f.Limit = audit.MaxLimit
	var c *csvWriter
	enc := json.NewEncoder(w)
	startDownload(w, "nex-audit", format)
	if format == "csv" {
		c = newCSV(w, []string{"id", "time", "actor_kind", "actor_id", "actor", "ip", "action", "target_type", "target_id", "outcome", "details"},
			4, 5, 6, 7, 8, 9, 10)
		defer c.flush()
	} else {
		_, _ = w.Write([]byte("[\n"))
		defer func() { _, _ = w.Write([]byte("]\n")) }()
	}
	n := 0
	for n < maxAuditExport {
		page, err := a.Audit.List(r.Context(), f)
		if err != nil {
			a.Log.Error("audit export", "err", err)
			return
		}
		for _, e := range page.Entries {
			if c != nil {
				details := ""
				if len(e.Details) > 0 {
					b, _ := json.Marshal(e.Details)
					details = string(b)
				}
				c.row(strconv.FormatInt(e.ID, 10), e.TS.Format(time.RFC3339Nano), e.ActorKind, strconv.FormatInt(e.ActorID, 10),
					e.Actor, e.IP, e.Action, e.TargetType, e.TargetID, e.Outcome, details)
			} else {
				if n > 0 {
					_, _ = w.Write([]byte(","))
				}
				_ = enc.Encode(e)
			}
			n++
		}
		if page.NextCursor == 0 {
			return
		}
		f.Cursor = page.NextCursor
	}
}

// ------------------------------------------------------------------ users ---

func (a *API) adminListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := a.Auth.ListUserDetails(r.Context())
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users})
}

func (a *API) adminCreateUser(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email    string `json:"email"`
		Role     string `json:"role"`
		Password string `json:"password"` // generated when empty
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if body.Role == "" {
		body.Role = auth.RoleViewer
	}
	generated := body.Password == ""
	if generated {
		pw, err := auth.GeneratePassword()
		if err != nil {
			a.internal(w, err)
			return
		}
		body.Password = pw
	}
	e := a.auditEntry(r, audit.ActionUserCreate)
	e.TargetType = "user"
	e.Details = map[string]any{"email": strings.ToLower(strings.TrimSpace(body.Email)), "role": body.Role, "generated": generated}
	u, err := a.Auth.CreateUser(r.Context(), body.Email, body.Password, body.Role)
	if err != nil {
		e.Outcome, e.Details["error"] = audit.OutcomeFailure, err.Error()
		a.record(r, e)
		if strings.Contains(err.Error(), "UNIQUE") {
			writeErr(w, http.StatusConflict, "a user with that email already exists")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	e.TargetID = strconv.FormatInt(u.ID, 10)
	a.record(r, e)
	out := map[string]any{"user": u}
	if generated {
		out["password"] = body.Password
	}
	writeJSON(w, http.StatusCreated, out)
}

// targetUser loads the {id} user, answering 400/404 itself.
func (a *API) targetUser(w http.ResponseWriter, r *http.Request) (auth.User, bool) {
	id, ok := pathID(w, r)
	if !ok {
		return auth.User{}, false
	}
	u, err := a.Auth.GetUser(r.Context(), id)
	if errors.Is(err, auth.ErrNoUser) {
		writeErr(w, http.StatusNotFound, "user not found")
		return u, false
	}
	if err != nil {
		a.internal(w, err)
		return u, false
	}
	return u, true
}

func caller(r *http.Request) *auth.User {
	p, _ := r.Context().Value(principalKey{}).(Principal)
	return p.User
}

// userErr answers an auth error from a user change and records it.
func (a *API) userErr(w http.ResponseWriter, r *http.Request, e audit.Entry, err error) {
	e.Outcome = audit.OutcomeFailure
	if e.Details == nil {
		e.Details = map[string]any{}
	}
	e.Details["error"] = err.Error()
	a.record(r, e)
	switch {
	case errors.Is(err, auth.ErrLastAdmin):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, auth.ErrNoUser), errors.Is(err, auth.ErrNotFound):
		writeErr(w, http.StatusNotFound, "user not found")
	default:
		a.internal(w, err)
	}
}

func (a *API) adminDeleteUser(w http.ResponseWriter, r *http.Request) {
	u, ok := a.targetUser(w, r)
	if !ok {
		return
	}
	e := a.auditEntry(r, audit.ActionUserDelete)
	e.TargetType, e.TargetID = "user", strconv.FormatInt(u.ID, 10)
	e.Details = map[string]any{"email": u.Email, "role": u.Role}
	if c := caller(r); c != nil && c.ID == u.ID {
		e.Outcome, e.Details["error"] = audit.OutcomeFailure, "self-deletion"
		a.record(r, e)
		writeErr(w, http.StatusBadRequest, "you can't delete your own account")
		return
	}
	if err := a.Auth.DeleteUser(r.Context(), u.ID); err != nil {
		a.userErr(w, r, e, err)
		return
	}
	a.record(r, e)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) adminSetRole(w http.ResponseWriter, r *http.Request) {
	u, ok := a.targetUser(w, r)
	if !ok {
		return
	}
	var body struct {
		Role string `json:"role"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	if body.Role != auth.RoleAdmin && body.Role != auth.RoleViewer {
		writeErr(w, http.StatusBadRequest, `role must be "admin" or "viewer"`)
		return
	}
	e := a.auditEntry(r, audit.ActionUserRole)
	e.TargetType, e.TargetID = "user", strconv.FormatInt(u.ID, 10)
	e.Details = map[string]any{"email": u.Email, "from": u.Role, "to": body.Role}
	if err := a.Auth.SetRole(r.Context(), u.ID, body.Role); err != nil {
		a.userErr(w, r, e, err)
		return
	}
	a.record(r, e)
	u.Role = body.Role
	writeJSON(w, http.StatusOK, u)
}

func (a *API) adminResetPassword(w http.ResponseWriter, r *http.Request) {
	u, ok := a.targetUser(w, r)
	if !ok {
		return
	}
	e := a.auditEntry(r, audit.ActionUserPasswordReset)
	e.TargetType, e.TargetID = "user", strconv.FormatInt(u.ID, 10)
	e.Details = map[string]any{"email": u.Email}
	pw, err := a.Auth.ResetPassword(r.Context(), u.ID)
	if err != nil {
		a.userErr(w, r, e, err)
		return
	}
	a.record(r, e)
	// Shown once; the user's sessions were signed out.
	writeJSON(w, http.StatusOK, map[string]any{"user": u, "password": pw})
}

func (a *API) adminRevokeSessions(w http.ResponseWriter, r *http.Request) {
	u, ok := a.targetUser(w, r)
	if !ok {
		return
	}
	e := a.auditEntry(r, audit.ActionUserSessionsRevoke)
	e.TargetType, e.TargetID = "user", strconv.FormatInt(u.ID, 10)
	n, err := a.Auth.RevokeUserSessions(r.Context(), u.ID)
	if err != nil {
		a.userErr(w, r, e, err)
		return
	}
	e.Details = map[string]any{"email": u.Email, "revoked": n}
	a.record(r, e)
	writeJSON(w, http.StatusOK, map[string]any{"revoked": n})
}

// ----------------------------------------------------------------- tokens ---

func (a *API) adminListTokens(w http.ResponseWriter, r *http.Request) {
	toks, err := a.Auth.ListTokens(r.Context())
	if err != nil {
		a.internal(w, err)
		return
	}
	if toks == nil {
		toks = []auth.Token{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": toks})
}

func validRates(r auth.TokenRates) bool {
	return r.Logs >= -1 && r.Spans >= -1 && r.Points >= -1 && r.Bytes >= -1
}

func (a *API) adminCreateToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name    string           `json:"name"`
		Kind    string           `json:"kind"`
		Service string           `json:"service"` // browser tokens
		Origins []string         `json:"origins"` // browser tokens
		Rates   *auth.TokenRates `json:"rates"`   // ingest tokens
	}
	if !decodeBody(w, r, &body) {
		return
	}
	switch {
	case body.Kind != auth.KindBrowser && (body.Service != "" || len(body.Origins) > 0):
		writeErr(w, http.StatusBadRequest, "service and origins only apply to browser tokens")
		return
	case body.Rates != nil && body.Kind != auth.KindIngest:
		writeErr(w, http.StatusBadRequest, "rates apply to ingest tokens only (browser tokens are limited by server.rum)")
		return
	case body.Rates != nil && !validRates(*body.Rates):
		writeErr(w, http.StatusBadRequest, "rates: use a positive number, 0 (server default) or -1 (unlimited)")
		return
	}
	e := a.auditEntry(r, audit.ActionTokenCreate)
	e.TargetType = "token"
	e.Details = map[string]any{"name": body.Name, "kind": body.Kind}
	var (
		secret string
		t      auth.Token
		err    error
	)
	if body.Kind == auth.KindBrowser {
		svc := body.Service
		if svc == "" {
			svc = body.Name
		}
		secret, t, err = a.Auth.CreateBrowserToken(r.Context(), body.Name, svc, body.Origins)
	} else {
		secret, t, err = a.Auth.CreateToken(r.Context(), body.Name, body.Kind)
	}
	if err != nil {
		e.Outcome, e.Details["error"] = audit.OutcomeFailure, err.Error()
		a.record(r, e)
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Rates != nil {
		if err := a.Auth.SetTokenRates(r.Context(), strconv.FormatInt(t.ID, 10), *body.Rates); err != nil {
			a.internal(w, err)
			return
		}
		t.Rates = *body.Rates
		e.Details["rates"] = t.Rates
	}
	e.TargetID = strconv.FormatInt(t.ID, 10)
	e.Details["prefix"] = t.Prefix
	if t.Kind == auth.KindBrowser {
		e.Details["service"], e.Details["origins"] = t.Service, t.Origins
	}
	a.record(r, e)
	// The secret is returned once and never stored.
	writeJSON(w, http.StatusCreated, map[string]any{"token": t, "secret": secret})
}

// targetToken loads the {id} token, answering 400/404 itself.
func (a *API) targetToken(w http.ResponseWriter, r *http.Request) (auth.Token, bool) {
	id, ok := pathID(w, r)
	if !ok {
		return auth.Token{}, false
	}
	t, err := a.Auth.GetToken(r.Context(), strconv.FormatInt(id, 10))
	if errors.Is(err, auth.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "token not found")
		return t, false
	}
	if err != nil {
		a.internal(w, err)
		return t, false
	}
	return t, true
}

func (a *API) adminRevokeToken(w http.ResponseWriter, r *http.Request) {
	t, ok := a.targetToken(w, r)
	if !ok {
		return
	}
	if t.Revoked {
		writeErr(w, http.StatusConflict, "token is already revoked")
		return
	}
	e := a.auditEntry(r, audit.ActionTokenRevoke)
	e.TargetType, e.TargetID = "token", strconv.FormatInt(t.ID, 10)
	e.Details = map[string]any{"name": t.Name, "kind": t.Kind, "prefix": t.Prefix}
	if err := a.Auth.RevokeToken(r.Context(), strconv.FormatInt(t.ID, 10)); err != nil {
		if errors.Is(err, auth.ErrNotFound) {
			writeErr(w, http.StatusConflict, "token is already revoked")
			return
		}
		a.internal(w, err)
		return
	}
	a.record(r, e)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) adminSetRates(w http.ResponseWriter, r *http.Request) {
	t, ok := a.targetToken(w, r)
	if !ok {
		return
	}
	var rates auth.TokenRates
	if !decodeBody(w, r, &rates) {
		return
	}
	switch {
	case t.Revoked:
		writeErr(w, http.StatusConflict, "token is revoked")
		return
	case t.Kind != auth.KindIngest:
		writeErr(w, http.StatusBadRequest, "rates apply to ingest tokens only (browser tokens are limited by server.rum)")
		return
	case !validRates(rates):
		writeErr(w, http.StatusBadRequest, "rates: use a positive number, 0 (server default) or -1 (unlimited)")
		return
	}
	e := a.auditEntry(r, audit.ActionTokenRates)
	e.TargetType, e.TargetID = "token", strconv.FormatInt(t.ID, 10)
	e.Details = map[string]any{"name": t.Name, "prefix": t.Prefix, "from": t.Rates, "to": rates}
	if err := a.Auth.SetTokenRates(r.Context(), strconv.FormatInt(t.ID, 10), rates); err != nil {
		a.internal(w, err)
		return
	}
	a.record(r, e)
	t.Rates = rates
	writeJSON(w, http.StatusOK, t)
}

// --------------------------------------------------------------- settings ---

// secretSuffixes catch secret settings by name, in case a new secret field
// is added without its secret:"true" tag.
var secretSuffixes = []string{"password", "secret", "api_key", "routing_key", "token", "hash_salt", "client_secret"}

// redactByName masks non-empty string values under secret-looking keys.
func redactByName(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			s, isStr := val.(string)
			lk := strings.ToLower(k)
			secret := false
			for _, suf := range secretSuffixes {
				if lk == suf || strings.HasSuffix(lk, "_"+suf) {
					secret = true
				}
			}
			if secret && isStr && s != "" {
				x[k] = config.RedactedValue
				continue
			}
			x[k] = redactByName(val)
		}
	case []any:
		for i := range x {
			x[i] = redactByName(x[i])
		}
	}
	return v
}

// effectiveSettings renders the running configuration (log and server
// sections) as JSON-ready maps with every secret redacted.
func effectiveSettings(c config.Config) (map[string]any, error) {
	red := c.Redacted()
	b, err := yaml.Marshal(struct {
		Log    config.LogConfig    `yaml:"log"`
		Server config.ServerConfig `yaml:"server"`
	}{red.Log, red.Server})
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := yaml.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	redactByName(m)
	return m, nil
}

func (a *API) adminSettings(w http.ResponseWriter, _ *http.Request) {
	cfg, err := effectiveSettings(a.Config)
	if err != nil {
		a.internal(w, err)
		return
	}
	out := map[string]any{"config": cfg, "config_file": a.ConfigSource, "build": version.Get()}
	if a.Status != nil {
		out["status"] = a.Status()
	}
	writeJSON(w, http.StatusOK, out)
}
