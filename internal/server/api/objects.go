package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/logmetric"
	"github.com/xyz0kRATOS/nex/internal/server/saved"
	"github.com/xyz0kRATOS/nex/internal/server/slo"
)

// Saved searches, dashboards, SLOs and log-based metrics.
//
// Reads accept a read token or a session; tokens see shared objects only.
// Writes need a signed-in session with Content-Type application/json.
// Any user may own private saved searches and dashboards; shared ones, SLOs
// and log metrics need an admin.

func (a *API) registerObjects(mux *http.ServeMux) {
	read, user, admin := a.requireRead, a.requireUser, a.requireAdmin
	h := func(f http.HandlerFunc) http.Handler { return f }

	mux.Handle("GET /api/v1/saved-searches", read(h(a.listSearches)))
	mux.Handle("POST /api/v1/saved-searches", user(h(a.createSearch)))
	mux.Handle("PUT /api/v1/saved-searches/{id}", user(h(a.updateSearch)))
	mux.Handle("DELETE /api/v1/saved-searches/{id}", user(h(a.deleteSearch)))

	mux.Handle("GET /api/v1/dashboards", read(h(a.listDashboards)))
	mux.Handle("GET /api/v1/dashboards/{id}", read(h(a.getDashboard)))
	mux.Handle("POST /api/v1/dashboards", user(h(a.createDashboard)))
	mux.Handle("PUT /api/v1/dashboards/{id}", user(h(a.updateDashboard)))
	mux.Handle("DELETE /api/v1/dashboards/{id}", user(h(a.deleteDashboard)))

	mux.Handle("GET /api/v1/slos", read(h(a.listSLOs)))
	mux.Handle("GET /api/v1/slos/{id}", read(h(a.getSLO)))
	mux.Handle("POST /api/v1/slos", admin(h(a.createSLO)))
	mux.Handle("PUT /api/v1/slos/{id}", admin(h(a.updateSLO)))
	mux.Handle("DELETE /api/v1/slos/{id}", admin(h(a.deleteSLO)))

	mux.Handle("GET /api/v1/log-metrics", read(h(a.listLogMetrics)))
	mux.Handle("POST /api/v1/log-metrics", admin(h(a.createLogMetric)))
	mux.Handle("PUT /api/v1/log-metrics/{id}", admin(h(a.updateLogMetric)))
	mux.Handle("DELETE /api/v1/log-metrics/{id}", admin(h(a.deleteLogMetric)))
}

// requireUser admits signed-in sessions only (not tokens: 401) and requires
// JSON on every write, DELETE included, so cross-site forms can't forge them.
func (a *API) requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := a.principal(r)
		if !ok || p.User == nil {
			writeErr(w, http.StatusUnauthorized, "a signed-in session is required")
			return
		}
		if r.Method != http.MethodGet && !isJSON(r) {
			writeErr(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}

// requireAdmin is requireUser for admins (403 for other users): configuration
// changes can't be made with API tokens. Every mutating admin request is
// recorded in the audit log, as are non-admins' attempts.
func (a *API) requireAdmin(next http.Handler) http.Handler {
	audited := a.auditAdminRequest(next)
	return a.requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p, _ := r.Context().Value(principalKey{}).(Principal); p.User == nil || p.User.Role != auth.RoleAdmin {
			a.recordDenied(r)
			writeErr(w, http.StatusForbidden, "an admin session is required")
			return
		}
		audited.ServeHTTP(w, r)
	}))
}

func callerOf(r *http.Request) saved.Caller {
	p, _ := r.Context().Value(principalKey{}).(Principal)
	if p.User == nil {
		return saved.Caller{}
	}
	return saved.Caller{UserID: p.User.ID, Admin: p.User.Role == auth.RoleAdmin}
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "id must be a positive number")
		return 0, false
	}
	return id, true
}

// decodeBody reads a JSON body of at most 128 KiB.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

// objErr maps repository errors to HTTP responses.
func (a *API) objErr(w http.ResponseWriter, err error) {
	var br interface{ BadRequest() bool }
	switch {
	case errors.Is(err, saved.ErrNotFound), errors.Is(err, slo.ErrNotFound), errors.Is(err, logmetric.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not found")
	case errors.Is(err, saved.ErrForbidden):
		writeErr(w, http.StatusForbidden, "not allowed: only admins may create or change shared objects")
	case errors.As(err, &br) && br.BadRequest():
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		a.internal(w, err)
	}
}

// ------------------------------------------------------- saved searches ---

func (a *API) listSearches(w http.ResponseWriter, r *http.Request) {
	out, err := a.Saved.Searches(r.Context(), callerOf(r))
	if err != nil {
		a.objErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"searches": out})
}

func (a *API) createSearch(w http.ResponseWriter, r *http.Request) {
	var s saved.Search
	if !decodeBody(w, r, &s) {
		return
	}
	out, err := a.Saved.CreateSearch(r.Context(), callerOf(r), s)
	if err != nil {
		a.objErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (a *API) updateSearch(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var s saved.Search
	if !ok || !decodeBody(w, r, &s) {
		return
	}
	s.ID = id
	out, err := a.Saved.UpdateSearch(r.Context(), callerOf(r), s)
	if err != nil {
		a.objErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) deleteSearch(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := a.Saved.DeleteSearch(r.Context(), callerOf(r), id); err != nil {
		a.objErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ----------------------------------------------------------- dashboards ---

func (a *API) listDashboards(w http.ResponseWriter, r *http.Request) {
	out, err := a.Saved.Dashboards(r.Context(), callerOf(r))
	if err != nil {
		a.objErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dashboards": out})
}

func (a *API) getDashboard(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	d, err := a.Saved.Dashboard(r.Context(), callerOf(r), id)
	if err != nil {
		a.objErr(w, err)
		return
	}
	if r.URL.Query().Get("format") == "json" {
		// Export: just what's needed to import it again.
		w.Header().Set("Content-Disposition", attachment("nex-dashboard-"+strconv.FormatInt(id, 10), "json"))
		writeJSON(w, http.StatusOK, map[string]any{"name": d.Name, "spec": d.Spec})
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (a *API) createDashboard(w http.ResponseWriter, r *http.Request) {
	var d saved.Dashboard
	if !decodeBody(w, r, &d) {
		return
	}
	out, err := a.Saved.CreateDashboard(r.Context(), callerOf(r), d)
	if err != nil {
		a.objErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (a *API) updateDashboard(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var d saved.Dashboard
	if !ok || !decodeBody(w, r, &d) {
		return
	}
	d.ID = id
	out, err := a.Saved.UpdateDashboard(r.Context(), callerOf(r), d)
	if err != nil {
		a.objErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) deleteDashboard(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := a.Saved.DeleteDashboard(r.Context(), callerOf(r), id); err != nil {
		a.objErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ----------------------------------------------------------------- SLOs ---

type sloView struct {
	slo.SLO
	Status   slo.Status    `json:"status"`
	Burndown *[][2]float64 `json:"burndown,omitempty"` // [unix seconds, budget remaining]
}

// GET /api/v1/slos?service — every SLO with its current status.
func (a *API) listSLOs(w http.ResponseWriter, r *http.Request) {
	list, err := a.SLOs.List(r.Context(), r.URL.Query().Get("service"))
	if err != nil {
		a.objErr(w, err)
		return
	}
	out := make([]sloView, 0, len(list))
	for _, s := range list {
		st, _, err := a.SLOs.Evaluate(r.Context(), s, false)
		if err != nil {
			a.internal(w, err)
			return
		}
		out = append(out, sloView{SLO: s, Status: st})
	}
	writeJSON(w, http.StatusOK, map[string]any{"slos": out})
}

// GET /api/v1/slos/{id} — one SLO with status and budget burn-down.
func (a *API) getSLO(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	s, err := a.SLOs.Get(r.Context(), id)
	if err != nil {
		a.objErr(w, err)
		return
	}
	st, bd, err := a.SLOs.Evaluate(r.Context(), s, true)
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sloView{SLO: s, Status: st, Burndown: &bd})
}

func adminID(r *http.Request) int64 { return callerOf(r).UserID }

func (a *API) createSLO(w http.ResponseWriter, r *http.Request) {
	var s slo.SLO
	if !decodeBody(w, r, &s) {
		return
	}
	out, err := a.SLOs.Create(r.Context(), s, adminID(r))
	if err != nil {
		a.objErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (a *API) updateSLO(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var s slo.SLO
	if !ok || !decodeBody(w, r, &s) {
		return
	}
	s.ID = id
	out, err := a.SLOs.Update(r.Context(), s)
	if err != nil {
		a.objErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) deleteSLO(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := a.SLOs.Delete(r.Context(), id); err != nil {
		a.objErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------- log metrics ---

func (a *API) listLogMetrics(w http.ResponseWriter, r *http.Request) {
	out, err := a.LogMetrics.List(r.Context())
	if err != nil {
		a.objErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"log_metrics": out})
}

func (a *API) createLogMetric(w http.ResponseWriter, r *http.Request) {
	var d logmetric.Definition
	if !decodeBody(w, r, &d) {
		return
	}
	out, err := a.LogMetrics.Create(r.Context(), d, adminID(r))
	if err != nil {
		a.objErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (a *API) updateLogMetric(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var d logmetric.Definition
	if !ok || !decodeBody(w, r, &d) {
		return
	}
	d.ID = id
	out, err := a.LogMetrics.Update(r.Context(), d)
	if err != nil {
		a.objErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) deleteLogMetric(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := a.LogMetrics.Delete(r.Context(), id); err != nil {
		a.objErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
