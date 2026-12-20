package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/ai"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/incidents"
)

// Incident workflow and AI endpoints.
//
// Writes need a dashboard session (API tokens are read-only) and a JSON body.
// Any signed-in user can acknowledge, assign, add notes, link a postmortem
// and regenerate the AI summary; resolving and reopening by hand is limited
// to admins because it overrides detection.

// IncidentManager changes incident status under the detection lock.
type IncidentManager interface {
	Resolve(ctx context.Context, id int64, actor, note string) (incidents.Incident, error)
	Reopen(ctx context.Context, id int64, actor string) (incidents.Incident, error)
}

// Asker answers questions about the data (ai.Asker).
type Asker interface {
	Ask(ctx context.Context, q string) (ai.Answer, error)
}

// AIInfo describes the optional AI features to the dashboard.
type AIInfo struct {
	Enabled       bool   `json:"enabled"`
	Model         string `json:"model,omitempty"`
	AutoSummaries bool   `json:"auto_summaries"`
}

const (
	maxActionBody = 16 << 10
	// summaryTimeout bounds a regenerated summary; askTimeout one question.
	summaryTimeout = 3 * time.Minute
	askTimeout     = 5 * time.Minute
)

func (a *API) registerWorkflow(mux interface {
	Handle(pattern string, handler http.Handler)
},
) {
	user := func(h http.HandlerFunc) http.Handler { return a.requireSession(false, h) }
	admin := func(h http.HandlerFunc) http.Handler { return a.requireSession(true, h) }
	mux.Handle("GET /api/v1/users", user(a.users))
	mux.Handle("POST /api/v1/incidents/{id}/ack", user(a.incidentAck))
	mux.Handle("POST /api/v1/incidents/{id}/assign", user(a.incidentAssign))
	mux.Handle("POST /api/v1/incidents/{id}/notes", user(a.incidentNote))
	mux.Handle("POST /api/v1/incidents/{id}/postmortem", user(a.incidentPostmortem))
	mux.Handle("POST /api/v1/incidents/{id}/summary", user(a.incidentSummary))
	mux.Handle("POST /api/v1/incidents/{id}/resolve", admin(a.incidentResolve))
	mux.Handle("POST /api/v1/incidents/{id}/reopen", admin(a.incidentReopen))
	mux.Handle("GET /api/v1/ai", a.requireRead(http.HandlerFunc(a.aiInfo)))
	mux.Handle("POST /api/v1/ask", a.requireRead(http.HandlerFunc(a.ask)))
}

// requireSession admits dashboard sessions only (optionally admins only).
// Writes must be JSON: a cross-site form can't send that content type.
// Admin-only writes are recorded in the audit log like requireAdmin's.
func (a *API) requireSession(adminOnly bool, next http.Handler) http.Handler {
	if adminOnly {
		next = a.auditAdminRequest(next)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bearer(r) != "" {
			writeErr(w, http.StatusForbidden, "API tokens are read-only; sign in to the dashboard to change incidents")
			return
		}
		p, ok := a.principal(r)
		if !ok || p.User == nil {
			writeErr(w, http.StatusUnauthorized, "authentication required: a dashboard session")
			return
		}
		if adminOnly && p.User.Role != auth.RoleAdmin {
			a.recordDenied(r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
			writeErr(w, http.StatusForbidden, "only admins can resolve or reopen incidents")
			return
		}
		if r.Method != http.MethodGet && !isJSON(r) {
			writeErr(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}

func principalOf(r *http.Request) Principal {
	p, _ := r.Context().Value(principalKey{}).(Principal)
	return p
}

func actor(r *http.Request) string {
	if u := principalOf(r).User; u != nil {
		return u.Email
	}
	return ""
}

func incidentID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "id: expected a positive integer")
		return 0, false
	}
	return id, true
}

func decodeAction(w http.ResponseWriter, r *http.Request, v any, shape string) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxActionBody)).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "expected JSON "+shape)
		return false
	}
	return true
}

// actionResult writes the updated incident, or maps the action's error.
func (a *API) actionResult(w http.ResponseWriter, r *http.Request, inc incidents.Incident, err error) {
	var ce *incidents.ConflictError
	var ie *incidents.InputError
	switch {
	case err == nil:
		a.writeIncident(w, r, inc)
	case errors.Is(err, incidents.ErrNotFound):
		writeErr(w, http.StatusNotFound, "incident not found")
	case errors.As(err, &ce):
		writeErr(w, http.StatusConflict, ce.Msg)
	case errors.As(err, &ie):
		writeErr(w, http.StatusBadRequest, ie.Msg)
	default:
		a.internal(w, err)
	}
}

// writeIncident writes an incident with its action log.
func (a *API) writeIncident(w http.ResponseWriter, r *http.Request, inc incidents.Incident) {
	acts, err := a.Incidents.Actions(r.Context(), inc.ID)
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		incidents.Incident
		Actions []incidents.Action `json:"actions"`
	}{inc, acts})
}

// GET /api/v1/users — id, email and role of every user (assignee picker).
func (a *API) users(w http.ResponseWriter, r *http.Request) {
	list, err := a.Auth.ListUsers(r.Context())
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": list})
}

// POST /api/v1/incidents/{id}/ack {}
func (a *API) incidentAck(w http.ResponseWriter, r *http.Request) {
	id, ok := incidentID(w, r)
	if !ok {
		return
	}
	inc, err := a.Incidents.Acknowledge(r.Context(), id, actor(r), time.Now())
	a.actionResult(w, r, inc, err)
}

// POST /api/v1/incidents/{id}/assign {user_id} — 0 or null unassigns.
func (a *API) incidentAssign(w http.ResponseWriter, r *http.Request) {
	id, ok := incidentID(w, r)
	if !ok {
		return
	}
	var body struct {
		UserID *int64 `json:"user_id"`
	}
	if !decodeAction(w, r, &body, "{user_id}") {
		return
	}
	var who *incidents.Assignee
	if body.UserID != nil && *body.UserID > 0 {
		u, err := a.Auth.GetUser(r.Context(), *body.UserID)
		if errors.Is(err, auth.ErrNoUser) {
			writeErr(w, http.StatusBadRequest, "user_id: no such user")
			return
		}
		if err != nil {
			a.internal(w, err)
			return
		}
		who = &incidents.Assignee{ID: u.ID, Email: u.Email}
	}
	inc, err := a.Incidents.Assign(r.Context(), id, who, actor(r), time.Now())
	a.actionResult(w, r, inc, err)
}

// POST /api/v1/incidents/{id}/notes {text}
func (a *API) incidentNote(w http.ResponseWriter, r *http.Request) {
	id, ok := incidentID(w, r)
	if !ok {
		return
	}
	var body struct{ Text string }
	if !decodeAction(w, r, &body, "{text}") {
		return
	}
	inc, err := a.Incidents.AddNote(r.Context(), id, actor(r), body.Text, time.Now())
	a.actionResult(w, r, inc, err)
}

// POST /api/v1/incidents/{id}/postmortem {url} — empty url unlinks.
func (a *API) incidentPostmortem(w http.ResponseWriter, r *http.Request) {
	id, ok := incidentID(w, r)
	if !ok {
		return
	}
	var body struct{ URL string }
	if !decodeAction(w, r, &body, "{url}") {
		return
	}
	inc, err := a.Incidents.SetPostmortem(r.Context(), id, actor(r), body.URL, time.Now())
	a.actionResult(w, r, inc, err)
}

// POST /api/v1/incidents/{id}/resolve {note?} (admin)
func (a *API) incidentResolve(w http.ResponseWriter, r *http.Request) {
	id, ok := incidentID(w, r)
	if !ok {
		return
	}
	var body struct{ Note string }
	if !decodeAction(w, r, &body, "{note?}") {
		return
	}
	inc, err := a.IncidentMgr.Resolve(r.Context(), id, actor(r), body.Note)
	a.actionResult(w, r, inc, err)
}

// POST /api/v1/incidents/{id}/reopen {} (admin)
func (a *API) incidentReopen(w http.ResponseWriter, r *http.Request) {
	id, ok := incidentID(w, r)
	if !ok {
		return
	}
	inc, err := a.IncidentMgr.Reopen(r.Context(), id, actor(r))
	a.actionResult(w, r, inc, err)
}

// limitAI applies the per-user AI request limit. It returns false (and
// writes 429) when the caller is over it.
func (a *API) limitAI(w http.ResponseWriter, r *http.Request) bool {
	p := principalOf(r)
	key := "t:" + strconv.FormatInt(p.TokenID, 10)
	if p.User != nil {
		key = "u:" + strconv.FormatInt(p.User.ID, 10)
	}
	if !a.aiLimiter.allow(key) {
		w.Header().Set("Retry-After", "600")
		writeErr(w, http.StatusTooManyRequests, "AI request limit reached (server.ai.user_requests_per_hour); try again later")
		return false
	}
	return true
}

func (a *API) aiDisabled(w http.ResponseWriter) {
	writeErr(w, http.StatusNotFound, "AI features are disabled: set server.ai.enabled and an API key (see docs/ai.md)")
}

// GET /api/v1/ai
func (a *API) aiInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.AI)
}

// POST /api/v1/incidents/{id}/summary {} — regenerate the AI summary now.
func (a *API) incidentSummary(w http.ResponseWriter, r *http.Request) {
	if a.Summarizer == nil {
		a.aiDisabled(w)
		return
	}
	id, ok := incidentID(w, r)
	if !ok {
		return
	}
	inc, err := a.Incidents.Get(r.Context(), id)
	if err != nil {
		a.actionResult(w, r, inc, err)
		return
	}
	if !a.sumLimiter.allow(strconv.FormatInt(id, 10)) {
		w.Header().Set("Retry-After", "60")
		writeErr(w, http.StatusTooManyRequests, "this incident's summary was just regenerated; try again in a minute")
		return
	}
	if !a.limitAI(w, r) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), summaryTimeout)
	defer cancel()
	text, err := a.Summarizer.Summarize(ctx, inc)
	now := time.Now()
	if err != nil {
		_ = a.Incidents.SetAISummary(r.Context(), id, "", "", err.Error(), now)
		writeErr(w, http.StatusBadGateway, "summary failed: "+err.Error())
		return
	}
	if err := a.Incidents.SetAISummary(r.Context(), id, text, a.AI.Model, "", now); err != nil {
		a.internal(w, err)
		return
	}
	inc, err = a.Incidents.Get(r.Context(), id)
	a.actionResult(w, r, inc, err)
}

// POST /api/v1/ask {question}
func (a *API) ask(w http.ResponseWriter, r *http.Request) {
	if a.Asker == nil {
		a.aiDisabled(w)
		return
	}
	// Questions spend money: require JSON from everyone (blocks cross-site
	// form posts riding on a session cookie).
	if !isJSON(r) {
		writeErr(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	var body struct{ Question string }
	if !decodeAction(w, r, &body, "{question}") {
		return
	}
	if _, err := ai.CleanQuestion(body.Question); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !a.limitAI(w, r) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), askTimeout)
	defer cancel()
	ans, err := a.Asker.Ask(ctx, body.Question)
	p := principalOf(r)
	var uid int64
	if p.User != nil {
		uid = p.User.ID
	}
	a.Log.Info("ai question", "user_id", uid, "token_id", p.TokenID, "steps", ans.Steps, "tool_calls", len(ans.ToolCalls),
		"tokens", ans.Tokens, "ok", err == nil)
	var ie *ai.InputError
	switch {
	case errors.As(err, &ie):
		writeErr(w, http.StatusBadRequest, ie.Msg)
	case err != nil:
		writeErr(w, http.StatusBadGateway, err.Error())
	default:
		writeJSON(w, http.StatusOK, ans)
	}
}
