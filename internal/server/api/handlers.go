package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/query"
	"github.com/xyz0kRATOS/nex/internal/server/store"
)

func (a *API) retention() query.Retention {
	return query.Retention{Raw: a.Retention.MetricsRaw.Std(), OneMinute: a.Retention.Metrics1m.Std()}
}

func (a *API) status(w http.ResponseWriter, _ *http.Request) {
	st := map[string]any{}
	if a.Status != nil {
		st = a.Status()
	}
	writeJSON(w, http.StatusOK, st)
}

// GET /api/v1/services?from&to
func (a *API) services(w http.ResponseWriter, r *http.Request) {
	from, to, err := timeRange(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	out, err := a.Engine.Services(r.Context(), from, to)
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"services": out})
}

// GET /api/v1/services/{name}/red?operation&from&to&step
func (a *API) red(w http.ResponseWriter, r *http.Request) {
	format, ok := exportFormat(w, r)
	if !ok {
		return
	}
	from, to, err := timeRange(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	step, err := durParam(r, "step")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "step: "+err.Error())
		return
	}
	pts, err := a.Engine.RED(r.Context(), r.PathValue("name"), r.URL.Query().Get("operation"), from, to, step)
	if err != nil {
		a.internal(w, err)
		return
	}
	if format == "csv" {
		writeREDCSV(w, r.PathValue("name"), pts)
		return
	}
	if format == "json" {
		w.Header().Set("Content-Disposition", attachment("nex-red", "json"))
	}
	writeJSON(w, http.StatusOK, map[string]any{"service": r.PathValue("name"), "points": pts})
}

// GET /api/v1/edges?from&to
func (a *API) edges(w http.ResponseWriter, r *http.Request) {
	from, to, err := timeRange(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	out, err := a.Engine.Edges(r.Context(), from, to)
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"edges": out})
}

// GET /api/v1/logs?q&from&to&limit&cursor
func (a *API) logs(w http.ResponseWriter, r *http.Request) {
	format, ok := exportFormat(w, r)
	if !ok {
		return
	}
	from, to, err := timeRange(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	f, err := query.Parse(r.URL.Query().Get("q"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "q: "+err.Error())
		return
	}
	if format != "" {
		a.exportLogs(w, r, format, f, from, to)
		return
	}
	res, err := a.Engine.Logs(r.Context(), query.LogQuery{Filter: f, From: from, To: to, Limit: intParam(r, "limit", 200), Cursor: r.URL.Query().Get("cursor")})
	if err != nil {
		if strings.Contains(err.Error(), "cursor") {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// GET /api/v1/errors?service&from&to&limit
func (a *API) topErrors(w http.ResponseWriter, r *http.Request) {
	from, to, err := timeRange(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	out, err := a.Engine.TopErrors(r.Context(), from, to, r.URL.Query().Get("service"), intParam(r, "limit", 20))
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"errors": out})
}

// GET /api/v1/traces?service&root_service&name&min_duration&errors&from&to&limit
func (a *API) traces(w http.ResponseWriter, r *http.Request) {
	format, ok := exportFormat(w, r)
	if !ok {
		return
	}
	from, to, err := timeRange(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	minDur, err := durParam(r, "min_duration")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "min_duration: "+err.Error())
		return
	}
	q := r.URL.Query()
	out, err := a.Engine.Traces(r.Context(), query.TraceSearch{
		Service: q.Get("service"), RootService: q.Get("root_service"), Name: q.Get("name"),
		MinDuration: minDur, ErrorsOnly: q.Get("errors") == "true", From: from, To: to, Limit: intParam(r, "limit", 50),
		SortByDuration: q.Get("sort") == "duration",
	})
	if err != nil {
		a.internal(w, err)
		return
	}
	if format == "csv" {
		writeTracesCSV(w, out)
		return
	}
	if format == "json" {
		w.Header().Set("Content-Disposition", attachment("nex-traces", "json"))
	}
	writeJSON(w, http.StatusOK, map[string]any{"traces": out})
}

// GET /api/v1/traces/{id}
func (a *API) trace(w http.ResponseWriter, r *http.Request) {
	id, ok := decodeHexID(r.PathValue("id"), 16)
	if !ok {
		writeErr(w, http.StatusBadRequest, "trace id must be 32 hex characters")
		return
	}
	spans, err := a.Engine.Trace(r.Context(), id)
	if errors.Is(err, query.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "trace not found")
		return
	}
	if err != nil {
		a.internal(w, err)
		return
	}
	// Linked logs: everything carrying this trace id within retention.
	f := query.Filter{TraceID: id}
	from := spans[0].Start.Add(-time.Hour)
	to := spans[len(spans)-1].Start.Add(time.Hour)
	logs, err := a.Engine.Logs(r.Context(), query.LogQuery{Filter: f, From: from, To: to, Limit: 500})
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"trace_id": r.PathValue("id"), "spans": spans, "logs": logs.Logs, "analysis": query.Analyze(spans),
	})
}

// GET /api/v1/edges/red?parent&child&from&to&step
func (a *API) edgeRED(w http.ResponseWriter, r *http.Request) {
	from, to, err := timeRange(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	step, err := durParam(r, "step")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "step: "+err.Error())
		return
	}
	parent, child := r.URL.Query().Get("parent"), r.URL.Query().Get("child")
	if parent == "" || child == "" {
		writeErr(w, http.StatusBadRequest, "parent and child are required")
		return
	}
	pts, err := a.Engine.EdgeRED(r.Context(), parent, child, from, to, step)
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"parent": parent, "child": child, "points": pts})
}

// GET /api/v1/services/{name}/error-origins?from&to&traces
func (a *API) errorOrigins(w http.ResponseWriter, r *http.Request) {
	from, to, err := timeRange(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := a.Engine.ErrorOrigins(r.Context(), r.PathValue("name"), from, to, intParam(r, "traces", 100))
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// GET /api/v1/metrics?service
func (a *API) metricNames(w http.ResponseWriter, r *http.Request) {
	out, err := a.Engine.MetricNames(r.Context(), r.URL.Query().Get("service"))
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"metrics": out})
}

// GET /api/v1/metrics/query?name&service&label.<k>=v&host&container&from&to&step&agg&group_by
func (a *API) metricQuery(w http.ResponseWriter, r *http.Request) {
	format, ok := exportFormat(w, r)
	if !ok {
		return
	}
	from, to, err := timeRange(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	step, err := durParam(r, "step")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "step: "+err.Error())
		return
	}
	q := r.URL.Query()
	labels := map[string]string{}
	for k, v := range q {
		if strings.HasPrefix(k, "label.") && len(v) > 0 {
			labels[k[len("label."):]] = v[0]
		}
	}
	for _, k := range []string{"host", "container"} {
		if v := q.Get(k); v != "" {
			labels[k] = v
		}
	}
	var groupBy []string
	if g := q.Get("group_by"); g != "" {
		groupBy = strings.Split(g, ",")
	}
	agg := q.Get("agg")
	switch agg {
	case "", "avg", "min", "max", "sum", "last", "rate":
	default:
		writeErr(w, http.StatusBadRequest, "agg must be avg, min, max, sum, last or rate")
		return
	}
	res, err := a.Engine.Metric(r.Context(), query.MetricQuery{
		Name: q.Get("name"), Service: q.Get("service"), Labels: labels, From: from, To: to, Step: step, Agg: agg, GroupBy: groupBy,
	}, a.retention())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if format == "csv" {
		writeMetricCSV(w, res)
		return
	}
	if format == "json" {
		w.Header().Set("Content-Disposition", attachment("nex-metric", "json"))
	}
	writeJSON(w, http.StatusOK, res)
}

// GET /api/v1/events?service&from&to&limit
func (a *API) events(w http.ResponseWriter, r *http.Request) {
	from, to, err := timeRange(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	out, err := a.Engine.Events(r.Context(), from, to, r.URL.Query().Get("service"), intParam(r, "limit", 200))
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": out})
}

// POST /api/v1/events {kind, service, title, time?, attributes?}
// Typically called from CI after a deploy: kind "deploy".
func (a *API) postEvent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind    string            `json:"kind"`
		Service string            `json:"service"`
		Title   string            `json:"title"`
		Time    *time.Time        `json:"time"`
		Attrs   map[string]string `json:"attributes"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "expected JSON {kind, service, title, time?, attributes?}")
		return
	}
	if body.Kind == "" {
		body.Kind = "deploy"
	}
	if body.Title == "" {
		writeErr(w, http.StatusBadRequest, "title is required")
		return
	}
	ts := time.Now()
	if body.Time != nil {
		ts = *body.Time
	}
	var attrs string
	if len(body.Attrs) > 0 {
		b, _ := json.Marshal(body.Attrs)
		attrs = string(b)
	}
	if err := a.Store.InsertEvents(r.Context(), []store.EventRow{{TS: ts.UnixNano(), Kind: body.Kind, Service: body.Service, Title: body.Title, Attrs: attrs}}); err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"time": ts.UTC(), "kind": body.Kind})
}

// GET /api/v1/health?to — every service's health over the 15 minutes ending at to.
func (a *API) health(w http.ResponseWriter, r *http.Request) {
	_, to, err := timeRange(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := a.Engine.Health(r.Context(), to)
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
