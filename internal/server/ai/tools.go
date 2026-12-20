package ai

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/xyz0kRATOS/nex/internal/analysis"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/incidents"
	"github.com/xyz0kRATOS/nex/internal/server/query"
)

// ToolSet is what the ask loop can call. Every tool is read-only.
type ToolSet interface {
	Defs() []anthropic.BetaToolUnionParam
	// Call runs a tool. The result is text for the model; links point at
	// the same data in the dashboard.
	Call(ctx context.Context, name string, input json.RawMessage) (string, []analysis.Link, error)
}

// Limits on tool use.
const (
	// MaxToolResult bounds one tool result sent to the model (bytes).
	MaxToolResult = 12 << 10
	// maxRange bounds the time range of one tool call.
	maxRange = 7 * 24 * time.Hour
	// defaultRange is used when a tool call names no range.
	defaultRange = time.Hour
)

// DataTools answers tool calls from the query engine and incident store.
type DataTools struct {
	Q         *query.Engine
	Incidents *incidents.Repo
	Retention query.Retention
	Now       func() time.Time
}

type toolDef struct {
	name, desc string
	props      map[string]any
	required   []string
}

var (
	rangeProps = map[string]any{
		"from": map[string]any{"type": "string", "description": "Start: RFC 3339 time, or now-<duration> like now-2h. Default: one hour before `to`."},
		"to":   map[string]any{"type": "string", "description": "End: RFC 3339 time, now, or now-<duration>. Default: now."},
	}
	str  = func(d string) map[string]any { return map[string]any{"type": "string", "description": d} }
	num  = func(d string) map[string]any { return map[string]any{"type": "integer", "description": d} }
	flag = func(d string) map[string]any { return map[string]any{"type": "boolean", "description": d} }
)

func withRange(m map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range rangeProps {
		out[k] = v
	}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// toolDefs is sorted by name so the tool list (and the prompt cache) is stable.
var toolDefs = []toolDef{
	{
		"get_incident", "One incident with its rule-based root-cause analysis, signals and timeline.",
		map[string]any{"id": num("Incident id.")},
		[]string{"id"},
	},
	{
		"get_trace", "All spans of one trace (up to 80, errors first) with status messages.",
		map[string]any{"trace_id": str("32 hex characters.")},
		[]string{"trace_id"},
	},
	{
		"list_dependencies", "Service-to-service calls over a time range: calls, error rate, latency percentiles.",
		withRange(nil), nil,
	},
	{
		"list_events", "Deploys and container events (crash exits, OOM kills, restarts, health) in a time range, newest first.",
		withRange(map[string]any{"service": str("Only this service.")}), nil,
	},
	{
		"list_incidents", "Incidents overlapping a time range, newest first, with their likely root cause.",
		withRange(map[string]any{"status": str("open or resolved; empty for both.")}), nil,
	},
	{
		"list_metrics", "Metric names (with type and unit), optionally for one service.",
		map[string]any{"service": str("Only metrics of this service.")},
		nil,
	},
	{
		"list_services", "Every service with request rate, error rate and latency percentiles over a time range.",
		withRange(nil), nil,
	},
	{
		"query_metric", "One metric aggregated per time step.",
		withRange(map[string]any{
			"name":     str("Metric name from list_metrics."),
			"service":  str("Only this service."),
			"agg":      str("avg (default), min, max, sum, last or rate (per-second increase of a counter)."),
			"group_by": str("Comma-separated label keys, or service, host, container."),
			"step":     str("Bucket size such as 1m or 1h. Default: chosen from the range."),
		}),
		[]string{"name"},
	},
	{
		"search_logs", "Log records newest first. Query syntax: words to match plus filters like service:payments level:>=warn trace_id:<hex> attr.http.route:/pay -excluded.",
		withRange(map[string]any{"query": str("Search query; empty for all."), "limit": num("Max records, 1-50. Default 30.")}), nil,
	},
	{
		"search_traces", "Trace summaries newest first (or slowest first).",
		withRange(map[string]any{
			"service":         str("Traces with any span in this service."),
			"errors_only":     flag("Only traces with an error."),
			"min_duration_ms": num("Only traces at least this long."),
			"slowest":         flag("Sort by duration instead of time."),
			"limit":           num("Max traces, 1-30. Default 15."),
		}), nil,
	},
	{
		"service_red", "Request rate, error rate and latency of one service per time step.",
		withRange(map[string]any{"service": str("Service name."), "step": str("Bucket size such as 1m or 5m. Default: chosen from the range.")}),
		[]string{"service"},
	},
	{
		"top_errors", "Most frequent warning-and-above log signatures (message templates) in a time range.",
		withRange(map[string]any{"service": str("Only this service."), "limit": num("Max signatures, 1-30. Default 15.")}), nil,
	},
}

// Defs returns the tool definitions.
func (DataTools) Defs() []anthropic.BetaToolUnionParam { return defs() }

func defs() []anthropic.BetaToolUnionParam {
	out := make([]anthropic.BetaToolUnionParam, len(toolDefs))
	for i, d := range toolDefs {
		t := anthropic.BetaToolParam{
			Name:        d.name,
			Description: anthropic.String(d.desc),
			InputSchema: anthropic.BetaToolInputSchemaParam{Properties: d.props, Required: d.required},
		}
		out[i] = anthropic.BetaToolUnionParam{OfTool: &t}
	}
	return out
}

// toolInput is the union of every tool's parameters.
type toolInput struct {
	From, To      string
	ID            int64
	TraceID       string `json:"trace_id"`
	Service       string
	Status        string
	Name          string
	Agg           string
	GroupBy       string `json:"group_by"`
	Step          string
	Query         string
	Limit         int
	ErrorsOnly    bool  `json:"errors_only"`
	MinDurationMs int64 `json:"min_duration_ms"`
	Slowest       bool
}

// InputError is a tool call with bad arguments; the model sees the message.
type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }

func badInput(format string, a ...any) error { return &InputError{Msg: fmt.Sprintf(format, a...)} }

// parseTime accepts RFC 3339, unix seconds, "now" and "now-<duration>".
func parseTime(s string, now, def time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return def, nil
	case s == "now":
		return now, nil
	case strings.HasPrefix(s, "now-"):
		d, err := config.ParseDuration(s[4:])
		if err != nil {
			return time.Time{}, err
		}
		return now.Add(-d.Std()), nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Unix(n, 0), nil
	}
	return time.Parse(time.RFC3339Nano, s)
}

// timeRange resolves from/to; ranges are at most maxRange and not in the future.
func timeRange(in toolInput, now time.Time) (time.Time, time.Time, error) {
	to, err := parseTime(in.To, now, now)
	if err != nil {
		return time.Time{}, time.Time{}, badInput("to: use RFC 3339 or now-<duration>")
	}
	if to.After(now) {
		to = now
	}
	from, err := parseTime(in.From, now, to.Add(-defaultRange))
	if err != nil {
		return time.Time{}, time.Time{}, badInput("from: use RFC 3339 or now-<duration>")
	}
	if !from.Before(to) {
		return time.Time{}, time.Time{}, badInput("from must be before to")
	}
	if to.Sub(from) > maxRange {
		from = to.Add(-maxRange)
	}
	return from, to, nil
}

func clamp(v, lo, hi, def int) int {
	if v <= 0 {
		return def
	}
	return min(max(v, lo), hi)
}

func rangeParams(from, to time.Time, kv ...string) map[string]string {
	m := map[string]string{"from": strconv.FormatInt(from.UnixMilli(), 10), "to": strconv.FormatInt(to.UnixMilli(), 10)}
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			m[kv[i]] = kv[i+1]
		}
	}
	return m
}

func round(v float64) float64 {
	if v != v { // NaN
		return 0
	}
	f, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'g', 4, 64), 64)
	return f
}

// Call runs one tool.
func (t DataTools) Call(ctx context.Context, name string, raw json.RawMessage) (string, []analysis.Link, error) {
	var in toolInput
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			return "", nil, badInput("invalid input: %v", err)
		}
	}
	now := time.Now()
	if t.Now != nil {
		now = t.Now()
	}
	from, to, err := timeRange(in, now)
	if err != nil {
		return "", nil, err
	}
	v, links, err := t.call(ctx, name, in, from, to)
	if err != nil {
		return "", nil, err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", nil, err
	}
	return cut(string(b), MaxToolResult), links, nil
}

func (t DataTools) call(ctx context.Context, name string, in toolInput, from, to time.Time) (any, []analysis.Link, error) {
	switch name {
	case "list_services":
		svcs, err := t.Q.Services(ctx, from, to)
		if err != nil {
			return nil, nil, err
		}
		type row struct {
			Name      string  `json:"name"`
			Calls     uint64  `json:"calls"`
			ErrorRate float64 `json:"error_rate"`
			P95       float64 `json:"p95_ms"`
			P99       float64 `json:"p99_ms"`
		}
		out := []row{}
		for _, s := range svcs {
			out = append(out, row{s.Name, s.Calls, round(s.ErrorRate), round(s.P95), round(s.P99)})
		}
		return map[string]any{"from": from.UTC(), "to": to.UTC(), "services": out}, nil, nil

	case "service_red":
		if in.Service == "" {
			return nil, nil, badInput("service is required")
		}
		step, err := stepFor(in.Step, from, to)
		if err != nil {
			return nil, nil, err
		}
		pts, err := t.Q.RED(ctx, in.Service, "", from, to, step)
		if err != nil {
			return nil, nil, err
		}
		rows := [][]any{}
		for _, p := range pts {
			if p.Calls > 0 {
				rows = append(rows, []any{p.Time.UTC().Format(time.RFC3339), p.Calls, round(p.ErrorRate), round(p.P95)})
			}
		}
		if len(rows) > 120 {
			rows = rows[len(rows)-120:]
		}
		return map[string]any{"service": in.Service, "step": step.String(), "columns": []string{"time", "calls", "error_rate", "p95_ms"}, "points": rows},
			[]analysis.Link{{Type: "service", Label: in.Service, Params: rangeParams(from, to, "name", in.Service)}}, nil

	case "list_dependencies":
		edges, err := t.Q.Edges(ctx, from, to)
		if err != nil {
			return nil, nil, err
		}
		type row struct {
			Parent    string  `json:"caller"`
			Child     string  `json:"callee"`
			Calls     uint64  `json:"calls"`
			ErrorRate float64 `json:"error_rate"`
			P95       float64 `json:"p95_ms"`
		}
		out := []row{}
		for _, e := range edges {
			out = append(out, row{e.Parent, e.Child, e.Calls, round(e.ErrorRate), round(e.P95)})
		}
		if len(out) > 150 {
			out = out[:150]
		}
		return map[string]any{"dependencies": out}, nil, nil

	case "search_logs":
		f, err := query.Parse(in.Query)
		if err != nil {
			return nil, nil, badInput("query: %v", err)
		}
		res, err := t.Q.Logs(ctx, query.LogQuery{Filter: f, From: from, To: to, Limit: clamp(in.Limit, 1, 50, 30)})
		if err != nil {
			return nil, nil, err
		}
		type row struct {
			Time     string `json:"time"`
			Service  string `json:"service"`
			Severity string `json:"severity"`
			Body     string `json:"body"`
			TraceID  string `json:"trace_id,omitempty"`
		}
		out := []row{}
		for _, l := range res.Logs {
			out = append(out, row{l.Time.UTC().Format(time.RFC3339Nano), l.Service, l.Severity, cut(l.Body, 400), l.TraceID})
		}
		label := "Logs"
		if in.Query != "" {
			label = "Logs: " + cut(in.Query, 60)
		}
		return map[string]any{"logs": out, "more": res.Next != ""},
			[]analysis.Link{{Type: "logs", Label: label, Params: rangeParams(from, to, "q", in.Query)}}, nil

	case "top_errors":
		groups, err := t.Q.TopErrors(ctx, from, to, in.Service, clamp(in.Limit, 1, 30, 15))
		if err != nil {
			return nil, nil, err
		}
		type row struct {
			Service   string `json:"service"`
			Count     int64  `json:"count"`
			Template  string `json:"template"`
			FirstSeen string `json:"first_seen"`
			LastSeen  string `json:"last_seen"`
		}
		out := []row{}
		for _, g := range groups {
			out = append(out, row{g.Service, g.Count, cut(g.Template, 300), g.FirstSeen.UTC().Format(time.RFC3339), g.LastSeen.UTC().Format(time.RFC3339)})
		}
		q := "level:>=warn"
		if in.Service != "" {
			q = "service:" + in.Service + " " + q
		}
		return map[string]any{"errors": out}, []analysis.Link{{Type: "logs", Label: "Warnings and errors", Params: rangeParams(from, to, "q", q)}}, nil

	case "search_traces":
		res, err := t.Q.Traces(ctx, query.TraceSearch{
			Service: in.Service, ErrorsOnly: in.ErrorsOnly, MinDuration: time.Duration(max(0, in.MinDurationMs)) * time.Millisecond,
			From: from, To: to, Limit: clamp(in.Limit, 1, 30, 15), SortByDuration: in.Slowest,
		})
		if err != nil {
			return nil, nil, err
		}
		errs := ""
		if in.ErrorsOnly {
			errs = "1"
		}
		sort := ""
		if in.Slowest {
			sort = "duration"
		}
		return map[string]any{"traces": res}, []analysis.Link{{Type: "traces", Label: "Traces", Params: rangeParams(from, to, "service", in.Service, "errors", errs, "sort", sort)}}, nil

	case "get_trace":
		id, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(in.TraceID)))
		if err != nil || len(id) != 16 {
			return nil, nil, badInput("trace_id must be 32 hex characters")
		}
		spans, err := t.Q.Trace(ctx, id)
		if errors.Is(err, query.ErrNotFound) {
			return nil, nil, badInput("trace not found")
		}
		if err != nil {
			return nil, nil, err
		}
		return traceView(spans), []analysis.Link{{Type: "trace", Label: "Trace " + hex.EncodeToString(id)[:8], Params: map[string]string{"id": hex.EncodeToString(id)}}}, nil

	case "list_metrics":
		names, err := t.Q.MetricNames(ctx, in.Service)
		if err != nil {
			return nil, nil, err
		}
		if len(names) > 200 {
			names = names[:200]
		}
		return map[string]any{"metrics": names}, nil, nil

	case "query_metric":
		if in.Name == "" {
			return nil, nil, badInput("name is required")
		}
		switch in.Agg {
		case "", "avg", "min", "max", "sum", "last", "rate":
		default:
			return nil, nil, badInput("agg must be avg, min, max, sum, last or rate")
		}
		step, err := stepFor(in.Step, from, to)
		if err != nil {
			return nil, nil, err
		}
		var groupBy []string
		for g := range strings.SplitSeq(in.GroupBy, ",") {
			if g = strings.TrimSpace(g); g != "" {
				groupBy = append(groupBy, g)
			}
		}
		res, err := t.Q.Metric(ctx, query.MetricQuery{Name: in.Name, Service: in.Service, From: from, To: to, Step: step, Agg: in.Agg, GroupBy: groupBy}, t.Retention)
		if err != nil {
			return nil, nil, badInput("%v", err)
		}
		if len(res.Series) > 10 {
			res.Series, res.Truncated = res.Series[:10], true
		}
		for i := range res.Series {
			pts := res.Series[i].Points
			if len(pts) > 120 {
				pts = pts[len(pts)-120:]
			}
			for j := range pts {
				pts[j][1] = round(pts[j][1])
			}
			res.Series[i].Points = pts
		}
		return res, []analysis.Link{{Type: "metric", Label: in.Name, Params: rangeParams(from, to, "name", in.Name, "service", in.Service)}}, nil

	case "list_events":
		evs, err := t.Q.Events(ctx, from, to, in.Service, 50)
		if err != nil {
			return nil, nil, err
		}
		return map[string]any{"events": evs}, nil, nil

	case "list_incidents":
		if in.Status != "" && in.Status != incidents.StatusOpen && in.Status != incidents.StatusResolved {
			return nil, nil, badInput("status must be open or resolved")
		}
		list, err := t.Incidents.List(ctx, incidents.Filter{Status: in.Status, From: from, To: to, Limit: 30})
		if err != nil {
			return nil, nil, err
		}
		type row struct {
			ID        int64      `json:"id"`
			Status    string     `json:"status"`
			Severity  string     `json:"severity"`
			Title     string     `json:"title"`
			Started   time.Time  `json:"started_at"`
			Resolved  *time.Time `json:"resolved_at,omitempty"`
			Services  []string   `json:"services"`
			RootCause string     `json:"likely_root_cause,omitempty"`
		}
		out := []row{}
		for _, inc := range list {
			r := row{ID: inc.ID, Status: inc.Status, Severity: inc.Severity, Title: inc.Title, Started: inc.StartedAt, Resolved: inc.ResolvedAt, Services: inc.Services}
			if rc := inc.Analysis.RootCause; rc != nil {
				r.RootCause = rc.Summary
			}
			out = append(out, r)
		}
		return map[string]any{"incidents": out}, nil, nil

	case "get_incident":
		inc, err := t.Incidents.Get(ctx, in.ID)
		if errors.Is(err, incidents.ErrNotFound) {
			return nil, nil, badInput("incident not found")
		}
		if err != nil {
			return nil, nil, err
		}
		an := inc.Analysis
		if len(an.Timeline) > 40 {
			an.Timeline = an.Timeline[:40]
		}
		if len(an.Candidates) > 5 {
			an.Candidates = an.Candidates[:5]
		}
		return map[string]any{
				"id": inc.ID, "status": inc.Status, "severity": inc.Severity, "title": inc.Title,
				"started_at": inc.StartedAt, "resolved_at": inc.ResolvedAt, "services": inc.Services,
				"signals": inc.Signals, "root_cause": an.RootCause, "candidates": an.Candidates, "timeline": an.Timeline,
			}, []analysis.Link{{Type: "incident", Label: fmt.Sprintf("Incident #%d", inc.ID), Params: map[string]string{"id": strconv.FormatInt(inc.ID, 10)}}},
			nil
	}
	return nil, nil, badInput("unknown tool %q", name)
}

// stepFor parses a step or picks one giving at most ~120 buckets.
func stepFor(s string, from, to time.Time) (time.Duration, error) {
	if s != "" {
		d, err := config.ParseDuration(s)
		if err != nil || d.Std() < time.Minute {
			return 0, badInput("step: a duration of at least 1m, like 5m")
		}
		return d.Std(), nil
	}
	for _, d := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, 6 * time.Hour} {
		if to.Sub(from)/d <= 120 {
			return d, nil
		}
	}
	return 24 * time.Hour, nil
}

// traceView is a compact trace: errors first, at most 80 spans.
func traceView(spans []query.Span) map[string]any {
	type row struct {
		Service string  `json:"service"`
		Name    string  `json:"name"`
		Kind    string  `json:"kind"`
		Start   string  `json:"start"`
		Dur     float64 `json:"duration_ms"`
		Status  string  `json:"status"`
		Msg     string  `json:"status_message,omitempty"`
		HTTP    int     `json:"http_status,omitempty"`
		Peer    string  `json:"peer,omitempty"`
		Parent  string  `json:"parent_span_id,omitempty"`
		SpanID  string  `json:"span_id"`
	}
	sorted := append([]query.Span(nil), spans...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Status == "error" && sorted[j].Status != "error" })
	out := []row{}
	for i, s := range sorted {
		if i == 80 {
			break
		}
		out = append(out, row{s.Service, cut(s.Name, 150), s.Kind, s.Start.UTC().Format(time.RFC3339Nano), round(s.DurationMs), s.Status, cut(s.StatusMsg, 300), s.HTTPStatus, s.Peer, s.ParentSpanID, s.SpanID})
	}
	return map[string]any{"spans_total": len(spans), "spans": out}
}
