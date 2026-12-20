package api

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/query"
)

// Export: list endpoints accept format=csv or format=json. The response is
// then a download (Content-Disposition: attachment). JSON is the same
// document the endpoint returns normally; CSV is one row per record or
// point. Logs export pages through results server-side and streams up to
// limit (default 10,000, at most 50,000) records.

const (
	defaultLogExport = 10_000
	maxLogExport     = 50_000
)

// exportFormat returns "", "csv" or "json"; ok is false (and a 400 sent)
// for anything else.
func exportFormat(w http.ResponseWriter, r *http.Request) (string, bool) {
	switch f := r.URL.Query().Get("format"); f {
	case "", "csv", "json":
		return f, true
	default:
		writeErr(w, http.StatusBadRequest, "format must be csv or json")
		return "", false
	}
}

// attachment builds a Content-Disposition value; name must be ASCII-safe.
func attachment(name, ext string) string {
	return fmt.Sprintf(`attachment; filename="%s-%s.%s"`, name, time.Now().UTC().Format("20060102T150405Z"), ext)
}

func startDownload(w http.ResponseWriter, name, format string) {
	h := w.Header()
	h.Set("Content-Disposition", attachment(name, format))
	h.Set("Cache-Control", "no-store")
	if format == "csv" {
		h.Set("Content-Type", "text/csv; charset=utf-8")
	} else {
		h.Set("Content-Type", "application/json")
	}
}

// csvSafe neutralises spreadsheet formula injection: a cell that starts
// with = + - @ (or a tab / carriage return, which some spreadsheets skip
// before parsing) is prefixed with a single quote.
func csvSafe(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

func fnum(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

func labelString(l map[string]string) string {
	keys := make([]string, 0, len(l))
	for k := range l {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+l[k])
	}
	return strings.Join(parts, ",")
}

// csvWriter writes rows whose text columns (flagged in text) are made safe.
type csvWriter struct {
	w    *csv.Writer
	text []bool
}

func newCSV(w http.ResponseWriter, header []string, text ...int) *csvWriter {
	c := &csvWriter{w: csv.NewWriter(w), text: make([]bool, len(header))}
	for _, i := range text {
		c.text[i] = true
	}
	_ = c.w.Write(header)
	return c
}

func (c *csvWriter) row(cols ...string) {
	for i := range cols {
		if i < len(c.text) && c.text[i] {
			cols[i] = csvSafe(cols[i])
		}
	}
	_ = c.w.Write(cols)
}

func (c *csvWriter) flush() { c.w.Flush() }

// ------------------------------------------------------------------ logs ---

// exportLogs streams up to limit matching records, newest first.
func (a *API) exportLogs(w http.ResponseWriter, r *http.Request, format string, f query.Filter, from, to time.Time) {
	limit := intParam(r, "limit", defaultLogExport)
	if limit <= 0 || limit > maxLogExport {
		limit = defaultLogExport
	}
	// Fetch the first page before committing to a 200, so errors stay JSON.
	page, err := a.Engine.Logs(r.Context(), query.LogQuery{Filter: f, From: from, To: to, Limit: min(1000, limit)})
	if err != nil {
		a.internal(w, err)
		return
	}
	startDownload(w, "nex-logs", format)
	flusher, _ := w.(http.Flusher)
	var c *csvWriter
	enc := json.NewEncoder(w)
	if format == "csv" {
		c = newCSV(w, []string{"time", "service", "severity", "body", "trace_id", "span_id", "host", "container", "attributes"}, 1, 2, 3, 6, 7, 8)
	} else {
		_, _ = w.Write([]byte(`{"logs":[`))
	}
	n := 0
	for {
		for _, l := range page.Logs {
			if c != nil {
				attrs := ""
				if len(l.Attrs) > 0 {
					b, _ := json.Marshal(l.Attrs)
					attrs = string(b)
				}
				c.row(l.Time.Format(time.RFC3339Nano), l.Service, l.Severity, l.Body, l.TraceID, l.SpanID,
					l.Resource.Host, l.Resource.ContainerName, attrs)
			} else {
				if n > 0 {
					_, _ = w.Write([]byte{','})
				}
				_ = enc.Encode(l)
			}
			n++
		}
		if c != nil {
			c.flush()
		}
		if flusher != nil {
			flusher.Flush()
		}
		if page.Next == "" || n >= limit || r.Context().Err() != nil {
			break
		}
		page, err = a.Engine.Logs(r.Context(), query.LogQuery{Filter: f, From: from, To: to, Limit: min(1000, limit-n), Cursor: page.Next})
		if err != nil {
			a.Log.Warn("log export stopped", "err", err, "rows", n)
			break
		}
	}
	if c == nil {
		_, _ = w.Write([]byte("]}\n"))
	}
}

// GET /api/v1/logs/count?q&from&to&step[&format] — matching records over time.
func (a *API) logCount(w http.ResponseWriter, r *http.Request) {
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
	f, err := query.Parse(r.URL.Query().Get("q"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "q: "+err.Error())
		return
	}
	pts, stepSecs, err := a.Engine.LogCount(r.Context(), f, from, to, step)
	if err != nil {
		if strings.Contains(err.Error(), "at most") {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		a.internal(w, err)
		return
	}
	if format == "csv" {
		startDownload(w, "nex-log-count", format)
		c := newCSV(w, []string{"time", "count"})
		for _, p := range pts {
			c.row(time.Unix(int64(p[0]), 0).UTC().Format(time.RFC3339), fnum(p[1]))
		}
		c.flush()
		return
	}
	if format == "json" {
		w.Header().Set("Content-Disposition", attachment("nex-log-count", "json"))
	}
	writeJSON(w, http.StatusOK, map[string]any{"step_seconds": stepSecs, "points": pts})
}

// ---------------------------------------------------------------- traces ---

func writeTracesCSV(w http.ResponseWriter, traces []query.TraceSummary) {
	startDownload(w, "nex-traces", "csv")
	c := newCSV(w, []string{"trace_id", "start", "duration_ms", "root_service", "root_name", "spans", "errors"}, 3, 4)
	for _, t := range traces {
		c.row(t.TraceID, t.Start.Format(time.RFC3339Nano), fnum(t.DurationMs), t.RootService, t.RootName,
			strconv.Itoa(t.Spans), strconv.Itoa(t.Errors))
	}
	c.flush()
}

// --------------------------------------------------------------- metrics ---

func writeMetricCSV(w http.ResponseWriter, res query.MetricResult) {
	startDownload(w, "nex-metric", "csv")
	c := newCSV(w, []string{"time", "metric", "series", "value"}, 1, 2)
	for _, s := range res.Series {
		ls := labelString(s.Labels)
		for _, p := range s.Points {
			c.row(time.Unix(int64(p[0]), 0).UTC().Format(time.RFC3339), res.Name, ls, fnum(p[1]))
		}
	}
	c.flush()
}

func writeREDCSV(w http.ResponseWriter, service string, pts []query.REDPoint) {
	startDownload(w, "nex-red", "csv")
	c := newCSV(w, []string{"time", "service", "calls", "errors", "rate_per_sec", "error_rate", "p50_ms", "p95_ms", "p99_ms"}, 1)
	for _, p := range pts {
		c.row(p.Time.UTC().Format(time.RFC3339), service, strconv.FormatUint(p.Calls, 10), strconv.FormatUint(p.Errors, 10),
			fnum(p.Rate), fnum(p.ErrorRate), fnum(p.P50), fnum(p.P95), fnum(p.P99))
	}
	c.flush()
}

// ---------------------------------------------------------------- deploys ---

// GET /api/v1/services/{name}/deploys?from&to&window — each deploy in the
// range with RED for window (default 15m) before and after, and a verdict.
func (a *API) deploys(w http.ResponseWriter, r *http.Request) {
	from, to, err := timeRange(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	win, err := durParam(r, "window")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "window: "+err.Error())
		return
	}
	out, err := a.Engine.DeployChecks(r.Context(), r.PathValue("name"), from, to, win, time.Now())
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"service": r.PathValue("name"), "deploys": out})
}
