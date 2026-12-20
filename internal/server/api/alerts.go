package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/alerts"
	"github.com/xyz0kRATOS/nex/internal/server/uptime"
)

// maxAlertBody bounds alerting request bodies.
const maxAlertBody = 64 << 10

// registerAlerts mounts the alerting and uptime endpoints. Reads need read
// access; changes need an admin session.
func (a *API) registerAlerts(mux *http.ServeMux) {
	if a.Alerts == nil || a.Uptime == nil {
		return
	}
	read, admin := a.requireRead, a.requireAdmin
	h := func(f http.HandlerFunc) http.Handler { return f }

	mux.Handle("GET /api/v1/alerts/channels", read(h(a.alertChannels)))
	mux.Handle("POST /api/v1/alerts/channels", admin(h(a.createChannel)))
	mux.Handle("PUT /api/v1/alerts/channels/{name}", admin(h(a.updateChannel)))
	mux.Handle("DELETE /api/v1/alerts/channels/{name}", admin(h(a.deleteChannel)))
	mux.Handle("POST /api/v1/alerts/channels/{name}/test", admin(h(a.testChannel)))

	mux.Handle("GET /api/v1/alerts/rules", read(h(a.alertRules)))
	mux.Handle("POST /api/v1/alerts/rules", admin(h(a.createRule)))
	mux.Handle("POST /api/v1/alerts/rules/preview", admin(h(a.previewRule)))
	mux.Handle("GET /api/v1/alerts/rules/{id}", read(h(a.alertRule)))
	mux.Handle("PUT /api/v1/alerts/rules/{id}", admin(h(a.updateRule)))
	mux.Handle("DELETE /api/v1/alerts/rules/{id}", admin(h(a.deleteRule)))

	mux.Handle("GET /api/v1/alerts/firing", read(h(a.firing)))
	mux.Handle("GET /api/v1/alerts/notifications", read(h(a.notifications)))

	mux.Handle("GET /api/v1/alerts/silences", read(h(a.silences)))
	mux.Handle("POST /api/v1/alerts/silences", admin(h(a.createSilence)))
	mux.Handle("PUT /api/v1/alerts/silences/{id}", admin(h(a.updateSilence)))
	mux.Handle("DELETE /api/v1/alerts/silences/{id}", admin(h(a.deleteSilence)))

	mux.Handle("GET /api/v1/uptime/checks", read(h(a.uptimeChecks)))
	mux.Handle("POST /api/v1/uptime/checks", admin(h(a.createCheck)))
	mux.Handle("GET /api/v1/uptime/checks/{id}", read(h(a.uptimeCheck)))
	mux.Handle("PUT /api/v1/uptime/checks/{id}", admin(h(a.updateCheck)))
	mux.Handle("DELETE /api/v1/uptime/checks/{id}", admin(h(a.deleteCheck)))
	mux.Handle("GET /api/v1/uptime/checks/{id}/results", read(h(a.uptimeResults)))
}

// decode reads a bounded JSON body into v.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAlertBody)).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

// alertErr maps alerting errors to responses.
func (a *API) alertErr(w http.ResponseWriter, err error) {
	var ve *alerts.ValidationError
	switch {
	case errors.As(err, &ve):
		writeErr(w, http.StatusBadRequest, ve.Error())
	case errors.Is(err, alerts.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not found")
	case errors.Is(err, alerts.ErrConflict):
		writeErr(w, http.StatusConflict, "the name is already in use")
	default:
		a.internal(w, err)
	}
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "id: expected a positive integer")
		return 0, false
	}
	return id, true
}

// enabledOr returns *p, or def when the field was omitted.
func enabledOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// --------------------------------------------------------------- channels ---

type channelBody struct {
	alerts.Channel
	Enabled *bool `json:"enabled"`
}

// GET /api/v1/alerts/channels
func (a *API) alertChannels(w http.ResponseWriter, r *http.Request) {
	list, err := a.Alerts.Channels(r.Context())
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channels": list})
}

// POST /api/v1/alerts/channels
func (a *API) createChannel(w http.ResponseWriter, r *http.Request) {
	var b channelBody
	if !decode(w, r, &b) {
		return
	}
	b.Channel.Enabled = enabledOr(b.Enabled, true)
	c, err := a.Alerts.CreateChannel(r.Context(), b.Channel)
	if err != nil {
		a.alertErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

// PUT /api/v1/alerts/channels/{name}
func (a *API) updateChannel(w http.ResponseWriter, r *http.Request) {
	var b channelBody
	if !decode(w, r, &b) {
		return
	}
	b.Channel.Enabled = enabledOr(b.Enabled, true)
	c, err := a.Alerts.UpdateChannel(r.Context(), r.PathValue("name"), b.Channel)
	if err != nil {
		a.alertErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// DELETE /api/v1/alerts/channels/{name}
func (a *API) deleteChannel(w http.ResponseWriter, r *http.Request) {
	if err := a.Alerts.DeleteChannel(r.Context(), r.PathValue("name")); err != nil {
		a.alertErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/alerts/channels/{name}/test sends a test notification now.
// A delivery failure is reported in the body ({ok: false, error}).
func (a *API) testChannel(w http.ResponseWriter, r *http.Request) {
	err := a.Alerts.TestChannel(r.Context(), r.PathValue("name"))
	if errors.Is(err, alerts.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ------------------------------------------------------------------ rules ---

type ruleBody struct {
	alerts.RuleSpec
	Enabled *bool `json:"enabled"`
}

// GET /api/v1/alerts/rules
func (a *API) alertRules(w http.ResponseWriter, r *http.Request) {
	list, err := a.Alerts.Rules(r.Context())
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": list})
}

// GET /api/v1/alerts/rules/{id}
func (a *API) alertRule(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	v, err := a.Alerts.Rule(r.Context(), id)
	if err != nil {
		a.alertErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// POST /api/v1/alerts/rules
func (a *API) createRule(w http.ResponseWriter, r *http.Request) {
	var b ruleBody
	if !decode(w, r, &b) {
		return
	}
	v, err := a.Alerts.CreateRule(r.Context(), b.RuleSpec, enabledOr(b.Enabled, true))
	if err != nil {
		a.alertErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

// PUT /api/v1/alerts/rules/{id}
func (a *API) updateRule(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var b ruleBody
	if !decode(w, r, &b) {
		return
	}
	v, err := a.Alerts.UpdateRule(r.Context(), id, b.RuleSpec, enabledOr(b.Enabled, true))
	if err != nil {
		a.alertErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// DELETE /api/v1/alerts/rules/{id}
func (a *API) deleteRule(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := a.Alerts.DeleteRule(r.Context(), id); err != nil {
		a.alertErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/alerts/rules/preview evaluates a rule without saving it.
func (a *API) previewRule(w http.ResponseWriter, r *http.Request) {
	var b ruleBody
	if !decode(w, r, &b) {
		return
	}
	samples, err := a.Alerts.PreviewRule(r.Context(), b.RuleSpec)
	if err != nil {
		a.alertErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"samples": samples, "condition": b.Condition()})
}

// GET /api/v1/alerts/firing: pending/firing rule series and failing checks.
func (a *API) firing(w http.ResponseWriter, r *http.Request) {
	rules, err := a.Alerts.Firing(r.Context())
	if err != nil {
		a.internal(w, err)
		return
	}
	down, err := a.Uptime.Down(r.Context())
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": rules, "uptime": down})
}

// GET /api/v1/alerts/notifications?limit
func (a *API) notifications(w http.ResponseWriter, r *http.Request) {
	list, err := a.Alerts.Notifications(r.Context(), intParam(r, "limit", 100))
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"notifications": list})
}

// --------------------------------------------------------------- silences ---

// GET /api/v1/alerts/silences?all=true
func (a *API) silences(w http.ResponseWriter, r *http.Request) {
	all, _ := strconv.ParseBool(r.URL.Query().Get("all"))
	list, err := a.Alerts.Silences(r.Context(), all)
	if err != nil {
		a.internal(w, err)
		return
	}
	now := time.Now()
	type item struct {
		alerts.Silence
		Active bool `json:"active"`
	}
	out := make([]item, len(list))
	for i := range list {
		out[i] = item{Silence: list[i], Active: list[i].Active(now)}
	}
	writeJSON(w, http.StatusOK, map[string]any{"silences": out})
}

// POST /api/v1/alerts/silences
func (a *API) createSilence(w http.ResponseWriter, r *http.Request) {
	var s alerts.Silence
	if !decode(w, r, &s) {
		return
	}
	if p, _ := r.Context().Value(principalKey{}).(Principal); p.User != nil {
		s.CreatedBy = p.User.Email
	}
	out, err := a.Alerts.CreateSilence(r.Context(), s)
	if err != nil {
		a.alertErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// PUT /api/v1/alerts/silences/{id}
func (a *API) updateSilence(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var s alerts.Silence
	if !decode(w, r, &s) {
		return
	}
	out, err := a.Alerts.UpdateSilence(r.Context(), id, s)
	if err != nil {
		a.alertErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// DELETE /api/v1/alerts/silences/{id}
func (a *API) deleteSilence(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := a.Alerts.DeleteSilence(r.Context(), id); err != nil {
		a.alertErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ----------------------------------------------------------------- uptime ---

type checkBody struct {
	uptime.CheckSpec
	Enabled *bool `json:"enabled"`
}

// GET /api/v1/uptime/checks
func (a *API) uptimeChecks(w http.ResponseWriter, r *http.Request) {
	list, err := a.Uptime.Checks(r.Context())
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"checks": list})
}

// GET /api/v1/uptime/checks/{id}
func (a *API) uptimeCheck(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	v, err := a.Uptime.Check(r.Context(), id)
	if err != nil {
		a.alertErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// POST /api/v1/uptime/checks
func (a *API) createCheck(w http.ResponseWriter, r *http.Request) {
	var b checkBody
	if !decode(w, r, &b) {
		return
	}
	v, err := a.Uptime.Create(r.Context(), b.CheckSpec, enabledOr(b.Enabled, true))
	if err != nil {
		a.alertErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

// PUT /api/v1/uptime/checks/{id}
func (a *API) updateCheck(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var b checkBody
	if !decode(w, r, &b) {
		return
	}
	v, err := a.Uptime.Update(r.Context(), id, b.CheckSpec, enabledOr(b.Enabled, true))
	if err != nil {
		a.alertErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// DELETE /api/v1/uptime/checks/{id}
func (a *API) deleteCheck(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := a.Uptime.Delete(r.Context(), id); err != nil {
		a.alertErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GET /api/v1/uptime/checks/{id}/results?from&to (default: the last 24h)
func (a *API) uptimeResults(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	from, to, err := timeRange(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if r.URL.Query().Get("from") == "" {
		from = to.Add(-24 * time.Hour)
	}
	points, failures, err := a.Uptime.History(r.Context(), id, from, to, 200)
	if err != nil {
		a.alertErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"points": points, "failures": failures, "from": from.UTC(), "to": to.UTC()})
}
