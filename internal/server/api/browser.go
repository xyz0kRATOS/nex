package api

import (
	"net/http"

	"github.com/xyz0kRATOS/nex/internal/server/query"
)

// BrowserInfo describes browser monitoring for the dashboard's setup panel.
type BrowserInfo struct {
	Enabled    bool   `json:"enabled"`
	ScriptPath string `json:"script_path"` // content-hashed script path, "" if not built
	Endpoint   string `json:"endpoint"`    // beacon path
}

func (a *API) registerBrowser(mux *http.ServeMux) {
	mux.Handle("GET /api/v1/browser", a.requireRead(http.HandlerFunc(a.browser)))
}

// GET /api/v1/browser?service&from&to: page loads, Core Web Vitals, top
// JavaScript errors and breakdowns for one browser service.
func (a *API) browser(w http.ResponseWriter, r *http.Request) {
	from, to, err := timeRange(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := a.Engine.Browser(r.Context(), r.URL.Query().Get("service"), from, to)
	if err != nil {
		a.internal(w, err)
		return
	}
	errs := []query.ErrorGroup{}
	var jsErrors int64
	if res.Service != "" {
		all, err := a.Engine.TopErrors(r.Context(), from, to, res.Service, 200)
		if err != nil {
			a.internal(w, err)
			return
		}
		for _, g := range all {
			jsErrors += g.Count
		}
		errs = all[:min(len(all), 10)]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"overview": res, "errors": errs, "js_errors": jsErrors, "setup": a.Browser,
	})
}

// ClientKey is the rate-limit key for a request's client (its address, or
// IPv6 /64), honouring TrustedProxies.
func (a *API) ClientKey(r *http.Request) string { return a.clientKey(r) }
