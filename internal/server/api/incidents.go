package api

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/incidents"
)

// GET /api/v1/incidents?status=open|resolved&from&to&limit
// Without from/to, the most recent incidents are returned.
func (a *API) incidents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := incidents.Filter{Status: q.Get("status"), Limit: intParam(r, "limit", 100)}
	if f.Status != "" && f.Status != incidents.StatusOpen && f.Status != incidents.StatusResolved {
		writeErr(w, http.StatusBadRequest, "status: expected open or resolved")
		return
	}
	if q.Get("from") != "" || q.Get("to") != "" {
		from, to, err := timeRange(r)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		f.From, f.To = from, to
	}
	list, err := a.Incidents.List(r.Context(), f)
	if err != nil {
		a.internal(w, err)
		return
	}
	// The list omits the timeline and candidates; fetch one incident for those.
	type item struct {
		incidents.Incident
		RootCause any `json:"root_cause,omitempty"`
	}
	out := make([]item, len(list))
	open := 0
	for i, inc := range list {
		if inc.Status == incidents.StatusOpen {
			open++
		}
		rc := inc.Analysis.RootCause
		inc.Analysis.Timeline, inc.Analysis.Candidates = nil, nil
		out[i] = item{Incident: inc}
		if rc != nil {
			out[i].RootCause = map[string]any{"name": rc.Name, "kind": rc.Kind, "confidence": rc.Confidence, "summary": rc.Summary}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"incidents": out, "open": open, "now": time.Now().UTC()})
}

// GET /api/v1/incidents/{id}
func (a *API) incident(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "id: expected a positive integer")
		return
	}
	inc, err := a.Incidents.Get(r.Context(), id)
	if errors.Is(err, incidents.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "incident not found")
		return
	}
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, inc)
}
