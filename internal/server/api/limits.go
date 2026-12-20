package api

import "net/http"

func (a *API) registerLimits(mux *http.ServeMux) {
	mux.Handle("GET /api/v1/metrics/cardinality", a.requireRead(http.HandlerFunc(a.cardinality)))
}

// cardinality reports active resources and metric series against their caps
// (server.limits) and the metrics with the most active series, so the
// source of a cardinality explosion can be found.
func (a *API) cardinality(w http.ResponseWriter, r *http.Request) {
	n := min(max(intParam(r, "limit", 20), 1), 1000)
	writeJSON(w, http.StatusOK, a.Store.Cardinality(n))
}
