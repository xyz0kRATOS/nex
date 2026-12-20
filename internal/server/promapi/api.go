// Package promapi serves the subset of the Prometheus HTTP API that
// Grafana's Prometheus data source uses, under /prometheus/api/v1, backed by
// nex's metric storage and a built-in PromQL subset (see docs/grafana.md).
//
// Every endpoint is read-only and needs a read token (Authorization: Bearer
// nexr_...) or a dashboard session. POSTs (Grafana's default for queries)
// carry form-encoded parameters, which a cross-site HTML form can also send;
// a cookie-authenticated POST must therefore come from the same origin
// (Sec-Fetch-Site or Origin). Bearer-token requests carry no ambient
// credentials and need no such check.
package promapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/version"
)

// Prefix is where the API is mounted: Grafana's data source URL is
// <nex base URL>/prometheus.
const Prefix = "/prometheus"

// SessionCookie is the dashboard session cookie (same as the REST API's).
const SessionCookie = "nex_session"

const (
	maxBodyBytes   = 256 << 10
	maxQueryLength = 16 << 10
	// listLimit caps /series, /labels and /label/../values results.
	listLimit = 10_000
	// emulatedVersion is reported by /status/buildinfo; Grafana uses it to
	// pick API features.
	emulatedVersion = "2.53.0"
)

// Limits bound one query's cost.
type Limits struct {
	Timeout       time.Duration
	MaxSeries     int // series selected per query
	MaxPoints     int // steps per series in a range query
	MaxSamples    int // samples loaded plus points computed per query
	MaxConcurrent int // queries evaluated at once; others wait
}

// Handler serves the API.
type Handler struct {
	Auth   *auth.Auth
	Limits Limits
	Log    *slog.Logger

	q   querier
	sq  *storeQuerier
	sem chan struct{}
	now func() time.Time
}

// New returns a handler reading s.
func New(s store.TelemetryStore, a *auth.Auth, ret Retention, lim Limits, log *slog.Logger) *Handler {
	sq := newStoreQuerier(s, ret)
	return newHandler(sq, sq, a, lim, log)
}

func newHandler(q querier, sq *storeQuerier, a *auth.Auth, lim Limits, log *slog.Logger) *Handler {
	if lim.Timeout <= 0 {
		lim.Timeout = 30 * time.Second
	}
	if lim.MaxSeries <= 0 {
		lim.MaxSeries = 500
	}
	if lim.MaxPoints <= 0 {
		lim.MaxPoints = 11_000
	}
	if lim.MaxSamples <= 0 {
		lim.MaxSamples = 5_000_000
	}
	if lim.MaxConcurrent <= 0 {
		lim.MaxConcurrent = 4
	}
	if log == nil {
		log = slog.Default()
	}
	return &Handler{Auth: a, Limits: lim, Log: log, q: q, sq: sq, sem: make(chan struct{}, lim.MaxConcurrent), now: time.Now}
}

// Register mounts the API on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	p := Prefix + "/api/v1"
	for _, m := range []string{"GET", "POST"} {
		mux.Handle(m+" "+p+"/query", h.auth(h.query))
		mux.Handle(m+" "+p+"/query_range", h.auth(h.queryRange))
		mux.Handle(m+" "+p+"/series", h.auth(h.series))
		mux.Handle(m+" "+p+"/labels", h.auth(h.labelNames))
		mux.Handle(m+" "+p+"/query_exemplars", h.auth(h.empty(func() any { return []any{} })))
		mux.Handle(m+" "+p+"/format_query", h.auth(h.formatQuery))
	}
	mux.Handle("GET "+p+"/label/{name}/values", h.auth(h.labelValues))
	mux.Handle("GET "+p+"/metadata", h.auth(h.metadata))
	mux.Handle("GET "+p+"/status/buildinfo", h.auth(h.buildInfo))
	mux.Handle("GET "+p+"/rules", h.auth(h.empty(func() any { return map[string]any{"groups": []any{}} })))
	mux.Handle("GET "+p+"/alerts", h.auth(h.empty(func() any { return map[string]any{"alerts": []any{}} })))
	mux.Handle(Prefix+"/", h.auth(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "unknown or unsupported Prometheus API endpoint")
	}))
}

// ------------------------------------------------------------------- auth ---

func bearer(r *http.Request) string {
	hv := r.Header.Get("Authorization")
	if len(hv) > 7 && strings.EqualFold(hv[:7], "bearer ") {
		return strings.TrimSpace(hv[7:])
	}
	return ""
}

// sameOrigin reports whether a browser request came from this server's own
// pages. Browsers send Sec-Fetch-Site; older ones at least send Origin on POST.
func sameOrigin(r *http.Request) bool {
	if s := r.Header.Get("Sec-Fetch-Site"); s != "" {
		return s == "same-origin"
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return false
	}
	u, err := url.Parse(o)
	return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
}

func (h *Handler) auth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tok := bearer(r); tok != "" {
			if _, _, err := h.Auth.VerifyToken(r.Context(), tok, auth.KindRead); err != nil {
				writeError(w, http.StatusUnauthorized, "unauthorized", "a valid read token is required (Authorization: Bearer nexr_...)")
				return
			}
			next(w, r)
			return
		}
		c, err := r.Cookie(SessionCookie)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required: a read token (Authorization: Bearer nexr_...) or a session")
			return
		}
		if _, err := h.Auth.SessionUser(r.Context(), c.Value); err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "session expired")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !sameOrigin(r) {
			writeError(w, http.StatusForbidden, "forbidden", "cross-origin POST with a session cookie; use a read token")
			return
		}
		next(w, r)
	})
}

// ------------------------------------------------------------- responses ---

type apiError struct {
	typ  string
	code int
	msg  string
}

func (e *apiError) Error() string { return e.msg }

func badData(format string, args ...any) *apiError {
	return &apiError{"bad_data", http.StatusBadRequest, fmt.Sprintf(format, args...)}
}

func writeError(w http.ResponseWriter, code int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(struct {
		Status    string `json:"status"`
		ErrorType string `json:"errorType"`
		Error     string `json:"error"`
	}{"error", typ, msg})
}

func (h *Handler) fail(w http.ResponseWriter, err error) {
	var ae *apiError
	var pe *parseError
	switch {
	case errors.As(err, &ae):
		writeError(w, ae.code, ae.typ, ae.msg)
	case errors.As(err, &pe):
		writeError(w, http.StatusBadRequest, "bad_data", pe.msg)
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusServiceUnavailable, "timeout", "query timed out in expression evaluation")
	case errors.Is(err, context.Canceled):
		writeError(w, http.StatusServiceUnavailable, "canceled", "query was canceled")
	case isLimit(err):
		writeError(w, http.StatusUnprocessableEntity, "execution", err.Error())
	default:
		h.Log.Error("prometheus api error", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
	}
}

func writeSuccess(w http.ResponseWriter, data any, warnings []string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	// Field order as Prometheus writes it.
	_ = json.NewEncoder(w).Encode(struct {
		Status   string   `json:"status"`
		Data     any      `json:"data"`
		Warnings []string `json:"warnings,omitempty"`
	}{"success", data, warnings})
}

func (h *Handler) empty(data func() any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { writeSuccess(w, data(), nil) }
}

// rawJSON is pre-rendered JSON.
type rawJSON []byte

func (r rawJSON) MarshalJSON() ([]byte, error) { return r, nil }

// ------------------------------------------------------------ parameters ---

func parseForm(w http.ResponseWriter, r *http.Request) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := r.ParseForm(); err != nil {
		return badData("invalid parameters: %v", err)
	}
	return nil
}

// parseTime accepts unix seconds (with fraction) or RFC 3339.
func parseTime(s string) (time.Time, error) {
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		if math.IsNaN(f) || math.IsInf(f, 0) || f > 1e13 || f < -1e13 {
			return time.Time{}, badData("cannot parse %q to a valid timestamp", s)
		}
		sec, frac := math.Modf(f)
		return time.Unix(int64(sec), int64(math.Round(frac*1e9))).UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Time{}, badData("cannot parse %q to a valid timestamp", s)
}

// parseStep accepts seconds (with fraction) or a duration such as 15s.
func parseStep(s string) (time.Duration, error) {
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		if math.IsNaN(f) || math.IsInf(f, 0) || f > 1e10 {
			return 0, badData("cannot parse %q to a valid duration", s)
		}
		return time.Duration(f * float64(time.Second)), nil
	}
	ms, err := parseDuration(s)
	if err != nil {
		return 0, badData("cannot parse %q to a valid duration", s)
	}
	return time.Duration(ms) * time.Millisecond, nil
}

func (h *Handler) timeParam(r *http.Request, name string, def time.Time) (time.Time, error) {
	v := r.Form.Get(name)
	if v == "" {
		return def, nil
	}
	t, err := parseTime(v)
	if err != nil {
		return time.Time{}, badData("invalid parameter %q: %v", name, err)
	}
	return t, nil
}

func (h *Handler) queryParam(r *http.Request) (expr, error) {
	q := r.Form.Get("query")
	if strings.TrimSpace(q) == "" {
		return nil, badData("invalid parameter \"query\": empty query")
	}
	if len(q) > maxQueryLength {
		return nil, badData("query is too long (max %d bytes)", maxQueryLength)
	}
	return parseQuery(q)
}

// withLimits runs fn with the query timeout and the concurrency limit.
func (h *Handler) withLimits(r *http.Request, fn func(ctx context.Context) error) error {
	timeout := h.Limits.Timeout
	if v := r.Form.Get("timeout"); v != "" {
		if d, err := parseStep(v); err == nil && d > 0 && d < timeout {
			timeout = d
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	select {
	case h.sem <- struct{}{}:
		defer func() { <-h.sem }()
	case <-ctx.Done():
		return ctx.Err()
	}
	return fn(ctx)
}

// --------------------------------------------------------------- queries ---

func (h *Handler) newEvaluator(ctx context.Context, start, end time.Time, step time.Duration) *evaluator {
	ev := &evaluator{
		ctx: ctx, q: h.q, start: start.UnixMilli(), end: end.UnixMilli(), step: step.Milliseconds(),
		lookback: defaultLookback, maxSeries: h.Limits.MaxSeries, maxSamples: h.Limits.MaxSamples,
	}
	ev.n = 1
	if ev.step > 0 {
		ev.n = int((ev.end-ev.start)/ev.step) + 1
	} else {
		ev.step = 1
	}
	return ev
}

func (h *Handler) query(w http.ResponseWriter, r *http.Request) {
	if err := parseForm(w, r); err != nil {
		h.fail(w, err)
		return
	}
	e, err := h.queryParam(r)
	if err != nil {
		h.fail(w, err)
		return
	}
	ts, err := h.timeParam(r, "time", h.now())
	if err != nil {
		h.fail(w, err)
		return
	}
	var data rawJSON
	err = h.withLimits(r, func(ctx context.Context) error {
		ev := h.newEvaluator(ctx, ts, ts, 0)
		v, err := ev.eval(e)
		if err != nil {
			return err
		}
		data = renderInstant(v, ev.start)
		return nil
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	writeSuccess(w, data, nil)
}

func (h *Handler) queryRange(w http.ResponseWriter, r *http.Request) {
	if err := parseForm(w, r); err != nil {
		h.fail(w, err)
		return
	}
	e, err := h.queryParam(r)
	if err != nil {
		h.fail(w, err)
		return
	}
	for _, p := range []string{"start", "end", "step"} {
		if r.Form.Get(p) == "" {
			h.fail(w, badData("invalid parameter %q: missing", p))
			return
		}
	}
	start, err := h.timeParam(r, "start", time.Time{})
	if err != nil {
		h.fail(w, err)
		return
	}
	end, err := h.timeParam(r, "end", time.Time{})
	if err != nil {
		h.fail(w, err)
		return
	}
	if end.Before(start) {
		h.fail(w, badData("invalid parameter \"end\": end timestamp must not be before start time"))
		return
	}
	step, err := parseStep(r.Form.Get("step"))
	if err != nil {
		h.fail(w, badData("invalid parameter \"step\": %v", err))
		return
	}
	if step < time.Millisecond {
		h.fail(w, badData("invalid parameter \"step\": zero or negative query resolution step widths are not accepted. Try a positive integer"))
		return
	}
	if end.Sub(start)/step >= time.Duration(h.Limits.MaxPoints) {
		h.fail(w, badData("exceeded maximum resolution of %d points per timeseries. Try decreasing the query resolution (?step=XX)", h.Limits.MaxPoints))
		return
	}
	if t := e.Type(); t != typeScalar && t != typeVector {
		h.fail(w, badData("invalid expression type %q for range query, must be scalar or instant vector", t.String()))
		return
	}
	var data rawJSON
	err = h.withLimits(r, func(ctx context.Context) error {
		ev := h.newEvaluator(ctx, start, end, step)
		v, err := ev.eval(e)
		if err != nil {
			return err
		}
		data = renderRange(v, ev)
		return nil
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	writeSuccess(w, data, nil)
}

func (h *Handler) formatQuery(w http.ResponseWriter, r *http.Request) {
	if err := parseForm(w, r); err != nil {
		h.fail(w, err)
		return
	}
	e, err := h.queryParam(r)
	if err != nil {
		h.fail(w, err)
		return
	}
	writeSuccess(w, e.String(), nil)
}

// ------------------------------------------------------------- rendering ---

func appendTime(b []byte, ms int64) []byte {
	return strconv.AppendFloat(b, float64(ms)/1000, 'f', -1, 64)
}

func appendPoint(b []byte, ms int64, v float64) []byte {
	b = append(b, '[')
	b = appendTime(b, ms)
	b = append(b, ",\""...)
	b = append(b, formatFloat(v)...)
	return append(b, "\"]"...)
}

func appendLabels(b []byte, ls labels) []byte {
	j, _ := ls.MarshalJSON()
	return append(b, j...)
}

func sortedVector(v vectorVal) vectorVal {
	sort.SliceStable(v, func(i, j int) bool { return v[i].lbls.less(v[j].lbls) })
	return v
}

func renderInstant(v any, t int64) rawJSON {
	var b bytes.Buffer
	switch x := v.(type) {
	case scalarVal:
		b.WriteString(`{"resultType":"scalar","result":`)
		b.Write(appendPoint(nil, t, x[0]))
	case string:
		b.WriteString(`{"resultType":"string","result":[`)
		b.Write(appendTime(nil, t))
		b.WriteByte(',')
		s, _ := json.Marshal(x)
		b.Write(s)
		b.WriteByte(']')
	case vectorVal:
		b.WriteString(`{"resultType":"vector","result":[`)
		first := true
		for _, s := range sortedVector(x) {
			if !s.has[0] {
				continue
			}
			if !first {
				b.WriteByte(',')
			}
			first = false
			b.WriteString(`{"metric":`)
			b.Write(appendLabels(nil, s.lbls))
			b.WriteString(`,"value":`)
			b.Write(appendPoint(nil, t, s.vals[0]))
			b.WriteByte('}')
		}
		b.WriteByte(']')
	case matrixVal:
		b.WriteString(`{"resultType":"matrix","result":[`)
		for i, s := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`{"metric":`)
			b.Write(appendLabels(nil, s.lbls))
			b.WriteString(`,"values":[`)
			buf := make([]byte, 0, 64)
			for j, smp := range s.samples {
				if j > 0 {
					b.WriteByte(',')
				}
				b.Write(appendPoint(buf[:0], smp.t, smp.v))
			}
			b.WriteString(`]}`)
		}
		b.WriteByte(']')
	}
	b.WriteByte('}')
	return b.Bytes()
}

func renderRange(v any, ev *evaluator) rawJSON {
	var b bytes.Buffer
	b.WriteString(`{"resultType":"matrix","result":[`)
	buf := make([]byte, 0, 64)
	writeSeries := func(first bool, ls labels, vals []float64, has []bool) {
		if !first {
			b.WriteByte(',')
		}
		b.WriteString(`{"metric":`)
		b.Write(appendLabels(buf[:0], ls))
		b.WriteString(`,"values":[`)
		n := 0
		for i := range vals {
			if has != nil && !has[i] {
				continue
			}
			if n > 0 {
				b.WriteByte(',')
			}
			n++
			b.Write(appendPoint(buf[:0], ev.ts(i), vals[i]))
		}
		b.WriteString(`]}`)
	}
	switch x := v.(type) {
	case scalarVal:
		writeSeries(true, labels{}, x, nil)
	case vectorVal:
		first := true
		for _, s := range sortedVector(x) {
			writeSeries(first, s.lbls, s.vals, s.has)
			first = false
		}
	}
	b.WriteString(`]}`)
	return b.Bytes()
}

// ------------------------------------------------------------- metadata ---

func (h *Handler) matchParams(r *http.Request) ([][]*matcher, error) {
	var out [][]*matcher
	for _, m := range r.Form["match[]"] {
		if len(m) > maxQueryLength {
			return nil, badData("match[] is too long")
		}
		vs, err := parseSelector(m)
		if err != nil {
			return nil, err
		}
		out = append(out, vs.matchers)
	}
	if len(out) > 20 {
		return nil, badData("too many match[] parameters (max 20)")
	}
	return out, nil
}

func (h *Handler) listRange(r *http.Request) (int64, int64, error) {
	now := h.now()
	end, err := h.timeParam(r, "end", now)
	if err != nil {
		return 0, 0, err
	}
	start, err := h.timeParam(r, "start", end.Add(-24*time.Hour))
	if err != nil {
		return 0, 0, err
	}
	return start.UnixMilli(), end.UnixMilli(), nil
}

func limitParam(r *http.Request) int {
	if n, err := strconv.Atoi(r.Form.Get("limit")); err == nil && n > 0 && n < listLimit {
		return n
	}
	return listLimit
}

// collect lists series for every match[] (or all series when none).
func (h *Handler) collect(ctx context.Context, sets [][]*matcher, from, to int64, limit int) ([]labels, bool, error) {
	if h.sq == nil {
		return nil, false, nil
	}
	if len(sets) == 0 {
		return h.sq.listSeries(ctx, nil, from, to, limit)
	}
	seen := map[string]bool{}
	var out []labels
	truncated := false
	for _, ms := range sets {
		ls, tr, err := h.sq.listSeries(ctx, ms, from, to, limit-len(out))
		if err != nil {
			return nil, false, err
		}
		truncated = truncated || tr
		for _, l := range ls {
			if k := l.key(); !seen[k] {
				seen[k] = true
				out = append(out, l)
			}
		}
		if len(out) >= limit {
			return out, true, nil
		}
	}
	return out, truncated, nil
}

func truncWarning(t bool) []string {
	if t {
		return []string{"results truncated; add match[] selectors or a limit"}
	}
	return nil
}

func (h *Handler) series(w http.ResponseWriter, r *http.Request) {
	if err := parseForm(w, r); err != nil {
		h.fail(w, err)
		return
	}
	sets, err := h.matchParams(r)
	if err != nil {
		h.fail(w, err)
		return
	}
	if len(sets) == 0 {
		h.fail(w, badData("no match[] parameter provided"))
		return
	}
	from, to, err := h.listRange(r)
	if err != nil {
		h.fail(w, err)
		return
	}
	var out []labels
	var truncated bool
	err = h.withLimits(r, func(ctx context.Context) error {
		out, truncated, err = h.collect(ctx, sets, from, to, limitParam(r))
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	sort.Slice(out, func(i, j int) bool { return out[i].less(out[j]) })
	if out == nil {
		out = []labels{}
	}
	writeSuccess(w, out, truncWarning(truncated))
}

func (h *Handler) labelNames(w http.ResponseWriter, r *http.Request) {
	if err := parseForm(w, r); err != nil {
		h.fail(w, err)
		return
	}
	sets, err := h.matchParams(r)
	if err != nil {
		h.fail(w, err)
		return
	}
	from, to, err := h.listRange(r)
	if err != nil {
		h.fail(w, err)
		return
	}
	var ls []labels
	var truncated bool
	err = h.withLimits(r, func(ctx context.Context) error {
		ls, truncated, err = h.collect(ctx, sets, from, to, listLimit)
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	names := map[string]bool{}
	for _, l := range ls {
		for _, x := range l {
			names[x.name] = true
		}
	}
	out := make([]string, 0, len(names))
	for n := range names {
		out = append(out, n)
	}
	sort.Strings(out)
	if n := limitParam(r); len(out) > n {
		out, truncated = out[:n], true
	}
	writeSuccess(w, out, truncWarning(truncated))
}

func (h *Handler) labelValues(w http.ResponseWriter, r *http.Request) {
	if err := parseForm(w, r); err != nil {
		h.fail(w, err)
		return
	}
	name := r.PathValue("name")
	sets, err := h.matchParams(r)
	if err != nil {
		h.fail(w, err)
		return
	}
	from, to, err := h.listRange(r)
	if err != nil {
		h.fail(w, err)
		return
	}
	values := map[string]bool{}
	truncated := false
	err = h.withLimits(r, func(ctx context.Context) error {
		if name == nameLabel && len(sets) == 0 && h.sq != nil {
			// Fast path for Grafana's metric picker: the catalog of names.
			es, err := h.sq.entries(ctx)
			if err != nil {
				return err
			}
			for _, e := range es {
				values[e.prom] = true
			}
			return nil
		}
		ls, tr, err := h.collect(ctx, sets, from, to, listLimit)
		if err != nil {
			return err
		}
		truncated = tr
		for _, l := range ls {
			if v := l.get(name); v != "" {
				values[v] = true
			}
		}
		return nil
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	out := make([]string, 0, len(values))
	for v := range values {
		out = append(out, v)
	}
	sort.Strings(out)
	if n := limitParam(r); len(out) > n {
		out, truncated = out[:n], true
	}
	writeSuccess(w, out, truncWarning(truncated))
}

type metaEntry struct {
	Type string `json:"type"`
	Help string `json:"help"`
	Unit string `json:"unit"`
}

func (h *Handler) metadata(w http.ResponseWriter, r *http.Request) {
	if err := parseForm(w, r); err != nil {
		h.fail(w, err)
		return
	}
	out := map[string][]metaEntry{}
	if h.sq != nil {
		es, err := h.sq.entries(r.Context())
		if err != nil {
			h.fail(w, err)
			return
		}
		want := r.Form.Get("metric")
		for _, e := range es {
			if want != "" && e.family != want {
				continue
			}
			if _, ok := out[e.family]; ok {
				continue
			}
			help := e.help
			if help == "" && len(e.otel) > 0 {
				help = "nex metric " + e.otel[0]
			}
			out[e.family] = []metaEntry{{Type: e.typ, Help: help, Unit: e.unit}}
		}
	}
	if n, err := strconv.Atoi(r.Form.Get("limit")); err == nil && n > 0 && len(out) > n {
		keys := make([]string, 0, len(out))
		for k := range out {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys[n:] {
			delete(out, k)
		}
	}
	writeSuccess(w, out, nil)
}

func (h *Handler) buildInfo(w http.ResponseWriter, _ *http.Request) {
	v := version.Get()
	writeSuccess(w, map[string]string{
		"version":   emulatedVersion,
		"revision":  "nex-" + v.Version + "-" + v.Commit,
		"branch":    "nex",
		"buildUser": "nex",
		"buildDate": v.Date,
		"goVersion": runtime.Version(),
	}, nil)
}
