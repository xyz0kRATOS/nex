package query

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// Engine runs read queries against a telemetry store backend.
type Engine struct {
	s store.TelemetryStore

	resMu sync.Mutex
	res   map[int64]Resource

	base baselineCache
}

// NewEngine returns a query engine.
func NewEngine(s store.TelemetryStore) *Engine { return &Engine{s: s, res: map[int64]Resource{}} }

// Resource is the display form of a telemetry source.
type Resource struct {
	Service       string `json:"service"`
	Namespace     string `json:"namespace,omitempty"`
	Host          string `json:"host,omitempty"`
	ContainerID   string `json:"container_id,omitempty"`
	ContainerName string `json:"container_name,omitempty"`
}

// resources resolves ids to display info (cached; resources are immutable).
func (e *Engine) resources(ctx context.Context, ids []int64) (map[int64]Resource, error) {
	out := map[int64]Resource{}
	var missing []int64
	e.resMu.Lock()
	for _, id := range ids {
		if r, ok := e.res[id]; ok {
			out[id] = r
		} else {
			missing = append(missing, id)
		}
	}
	e.resMu.Unlock()
	if len(missing) == 0 {
		return out, nil
	}
	found, err := e.s.Resources(ctx, missing)
	if err != nil {
		return nil, err
	}
	e.resMu.Lock()
	for id, ri := range found {
		r := Resource{Service: ri.Service, Namespace: ri.Namespace, Host: ri.Host, ContainerID: ri.ContainerID, ContainerName: ri.ContainerName}
		out[id] = r
		e.res[id] = r
	}
	e.resMu.Unlock()
	return out, nil
}

// ResourceIDs finds resources matching host/container patterns (* wildcards).
func (e *Engine) ResourceIDs(ctx context.Context, hosts, containers []string) ([]int64, error) {
	return e.s.ResourceIDs(ctx, hosts, containers)
}

// ------------------------------------------------------------------ logs ---

// LogQuery selects log records.
type LogQuery struct {
	Filter   Filter
	From, To time.Time
	Limit    int
	Cursor   string // from a previous LogResult.Next
}

// LogEntry is one log record.
type LogEntry struct {
	Time     time.Time         `json:"time"`
	Service  string            `json:"service"`
	Severity string            `json:"severity"`
	SevNum   int32             `json:"severity_number"`
	Body     string            `json:"body"`
	TraceID  string            `json:"trace_id,omitempty"`
	SpanID   string            `json:"span_id,omitempty"`
	FP       string            `json:"fingerprint,omitempty"`
	Attrs    map[string]string `json:"attributes,omitempty"`
	Resource Resource          `json:"resource"`
}

// LogResult is a page of logs, newest first.
type LogResult struct {
	Logs []LogEntry `json:"logs"`
	Next string     `json:"next,omitempty"` // cursor for the next (older) page
}

// Logs searches logs newest first across partitions.
func (e *Engine) Logs(ctx context.Context, q LogQuery) (LogResult, error) {
	limit := q.Limit
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	f, err := e.logFilter(ctx, q.Filter)
	if err != nil {
		return LogResult{}, err
	}
	page, err := e.s.SearchLogs(ctx, store.LogSearch{Filter: f, From: q.From, To: q.To, Limit: limit, Cursor: q.Cursor})
	if err != nil {
		return LogResult{}, err
	}
	res := LogResult{Logs: []LogEntry{}, Next: page.Next}
	ids := make([]int64, len(page.Logs))
	for i, r := range page.Logs {
		ids[i] = r.ResourceID
	}
	rmap, err := e.resources(ctx, ids)
	if err != nil {
		return LogResult{}, err
	}
	for _, r := range page.Logs {
		le := LogEntry{
			Time: time.Unix(0, r.TS).UTC(), Service: r.Service, Severity: r.SevText, SevNum: r.Sev, Body: r.Body,
			TraceID: hexOrEmpty(r.TraceID), SpanID: hexOrEmpty(r.SpanID), Resource: rmap[r.ResourceID],
		}
		if r.FP != 0 {
			le.FP = strconv.FormatInt(r.FP, 10)
		}
		if r.Attrs != "" {
			_ = json.Unmarshal([]byte(r.Attrs), &le.Attrs)
		}
		res.Logs = append(res.Logs, le)
	}
	return res, nil
}

// logFilter converts a parsed search to the backend form, resolving host
// and container terms to resource ids (an empty non-nil list when nothing
// matches).
func (e *Engine) logFilter(ctx context.Context, f Filter) (store.LogFilter, error) {
	out := store.LogFilter{
		Words: f.Words, NotWords: f.NotWords, Services: f.Services, NotServices: f.NotServices,
		MinSev: f.MinSev, MaxSev: f.MaxSev, TraceID: f.TraceID, SpanID: f.SpanID, FP: f.FP,
	}
	for _, a := range f.Attrs {
		out.Attrs = append(out.Attrs, store.AttrMatch{Key: a.Key, Value: a.Value, Neg: a.Neg})
	}
	if len(f.Hosts)+len(f.Containers) > 0 {
		ids, err := e.ResourceIDs(ctx, f.Hosts, f.Containers)
		if err != nil {
			return out, err
		}
		if ids == nil {
			ids = []int64{}
		}
		out.ResourceIDs = ids
	}
	return out, nil
}

func hexOrEmpty(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return hex.EncodeToString(b)
}

// ---------------------------------------------------------------- traces ---

// TraceSearch selects traces.
type TraceSearch struct {
	Service     string // any span in this service
	RootService string
	Name        string // root span name glob
	MinDuration time.Duration
	ErrorsOnly  bool
	From, To    time.Time
	Limit       int
	// SortByDuration returns the slowest traces first instead of the newest.
	SortByDuration bool
}

// TraceSummary is one trace in a search result.
type TraceSummary struct {
	TraceID     string    `json:"trace_id"`
	Start       time.Time `json:"start"`
	DurationMs  float64   `json:"duration_ms"`
	RootService string    `json:"root_service"`
	RootName    string    `json:"root_name"`
	Spans       int       `json:"spans"`
	Errors      int       `json:"errors"`
}

// Traces searches trace summaries newest first.
func (e *Engine) Traces(ctx context.Context, q TraceSearch) ([]TraceSummary, error) {
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := e.s.SearchTraces(ctx, store.TraceQuery{
		Service: q.Service, RootService: q.RootService, Name: q.Name, MinDuration: q.MinDuration, ErrorsOnly: q.ErrorsOnly,
		From: q.From, To: q.To, Limit: limit, SortByDuration: q.SortByDuration,
	})
	if err != nil {
		return nil, err
	}
	out := make([]TraceSummary, 0, len(rows))
	for _, t := range rows {
		out = append(out, TraceSummary{
			TraceID: hex.EncodeToString(t.TraceID), Start: time.Unix(0, t.Start).UTC(), DurationMs: float64(t.End-t.Start) / 1e6,
			RootService: t.RootService, RootName: t.RootName, Spans: t.Spans, Errors: t.Errors,
		})
	}
	return out, nil
}

// Span is one span of a trace.
type Span struct {
	SpanID       string            `json:"span_id"`
	ParentSpanID string            `json:"parent_span_id,omitempty"`
	Service      string            `json:"service"`
	Name         string            `json:"name"`
	Kind         string            `json:"kind"`
	Start        time.Time         `json:"start"`
	DurationMs   float64           `json:"duration_ms"`
	Status       string            `json:"status"`
	StatusMsg    string            `json:"status_message,omitempty"`
	HTTPStatus   int               `json:"http_status,omitempty"`
	Peer         string            `json:"peer,omitempty"`
	Attrs        map[string]string `json:"attributes,omitempty"`
	Events       json.RawMessage   `json:"events,omitempty"`
	Resource     Resource          `json:"resource"`
}

// ErrNotFound is returned for unknown ids.
var ErrNotFound = errors.New("not found")

var (
	spanKinds   = []string{"unspecified", "internal", "server", "client", "producer", "consumer"}
	statusNames = []string{"unset", "ok", "error"}
)

// Trace returns all spans of a trace ordered by start time.
func (e *Engine) Trace(ctx context.Context, traceID []byte) ([]Span, error) {
	rows, err := e.s.TraceSpans(ctx, traceID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrNotFound
	}
	rids := make([]int64, len(rows))
	for i, r := range rows {
		rids[i] = r.ResourceID
	}
	rmap, err := e.resources(ctx, rids)
	if err != nil {
		return nil, err
	}
	spans := make([]Span, len(rows))
	for i, r := range rows {
		sp := Span{
			SpanID: hexOrEmpty(r.SpanID), ParentSpanID: hexOrEmpty(r.ParentSpanID), Service: r.Service, Name: r.Name,
			Kind: enumName(spanKinds, int(r.Kind)), Start: time.Unix(0, r.Start).UTC(), DurationMs: float64(r.Dur) / 1e6,
			Status: enumName(statusNames, int(r.Status)), StatusMsg: r.StatusMsg, HTTPStatus: int(r.HTTPStatus), Peer: r.Peer,
			Resource: rmap[r.ResourceID],
		}
		if r.Attrs != "" {
			_ = json.Unmarshal([]byte(r.Attrs), &sp.Attrs)
		}
		if r.Events != "" {
			sp.Events = json.RawMessage(r.Events)
		}
		spans[i] = sp
	}
	sort.SliceStable(spans, func(i, j int) bool { return spans[i].Start.Before(spans[j].Start) })
	return spans, nil
}

func enumName(names []string, i int) string {
	if i >= 0 && i < len(names) {
		return names[i]
	}
	return strconv.Itoa(i)
}

// ---------------------------------------------------------------- events ---

// Event is a lifecycle or deploy event.
type Event struct {
	Time    time.Time         `json:"time"`
	Kind    string            `json:"kind"`
	Service string            `json:"service,omitempty"`
	Title   string            `json:"title"`
	Attrs   map[string]string `json:"attributes,omitempty"`
}

// Events lists events in [from, to), newest first.
func (e *Engine) Events(ctx context.Context, from, to time.Time, service string, limit int) ([]Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	// Inclusive upper bound: an event posted "now" must show up in a query
	// ending "now", even when the clock hasn't ticked in between (Windows).
	rows, err := e.s.Events(ctx, store.EventQuery{From: from, To: to, Service: service, Limit: limit})
	if err != nil {
		return nil, err
	}
	out := make([]Event, 0, len(rows))
	for _, r := range rows {
		ev := Event{Time: time.Unix(0, r.TS).UTC(), Kind: r.Kind, Service: r.Service, Title: r.Title}
		if r.Attrs != "" {
			_ = json.Unmarshal([]byte(r.Attrs), &ev.Attrs)
		}
		out = append(out, ev)
	}
	return out, nil
}
