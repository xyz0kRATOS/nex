package query

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// Engine runs read queries against the store.
type Engine struct {
	s *store.Store

	resMu sync.Mutex
	res   map[int64]Resource

	base baselineCache
}

// NewEngine returns a query engine.
func NewEngine(s *store.Store) *Engine { return &Engine{s: s, res: map[int64]Resource{}} }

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
	var missing []any
	e.resMu.Lock()
	for _, id := range ids {
		if r, ok := e.res[id]; ok {
			out[id] = r
		} else {
			missing = append(missing, id)
		}
	}
	e.resMu.Unlock()
	for len(missing) > 0 {
		chunk := missing[:min(len(missing), 500)]
		missing = missing[len(chunk):]
		rows, err := e.s.Meta.QueryContext(ctx, `SELECT id, service, namespace, host, container_id, container_name FROM resources WHERE id IN (`+placeholders(len(chunk))+`)`, chunk...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var r Resource
			if err := rows.Scan(&id, &r.Service, &r.Namespace, &r.Host, &r.ContainerID, &r.ContainerName); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = r
			e.resMu.Lock()
			e.res[id] = r
			e.resMu.Unlock()
		}
		rows.Close()
	}
	return out, nil
}

// ResourceIDs finds resources matching host/container patterns (* wildcards).
func (e *Engine) ResourceIDs(ctx context.Context, hosts, containers []string) ([]int64, error) {
	var where []string
	var args []any
	if len(hosts) > 0 {
		where = append(where, "("+likeAny("host", hosts, &args)+")")
	}
	if len(containers) > 0 {
		where = append(where, "("+likeAny("container_name", containers, &args)+")")
	}
	rows, err := e.s.Meta.QueryContext(ctx, "SELECT id FROM resources WHERE "+strings.Join(where, " AND "), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func likeAny(col string, patterns []string, args *[]any) string {
	parts := make([]string, len(patterns))
	for i, p := range patterns {
		if strings.Contains(p, "*") {
			parts[i] = col + ` LIKE ? ESCAPE '\'`
			*args = append(*args, globToLike(p))
		} else {
			parts[i] = col + " = ?"
			*args = append(*args, p)
		}
	}
	return strings.Join(parts, " OR ")
}

func placeholders(n int) string {
	if n <= 0 {
		return "NULL"
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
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
	var curTS, curID int64
	if q.Cursor != "" {
		ts, id, ok := strings.Cut(q.Cursor, ":")
		var err1, err2 error
		curTS, err1 = strconv.ParseInt(ts, 10, 64)
		curID, err2 = strconv.ParseInt(id, 10, 64)
		if !ok || err1 != nil || err2 != nil {
			return LogResult{}, fmt.Errorf("invalid cursor")
		}
	}
	f := q.Filter
	var resIDs []int64
	if len(f.Hosts)+len(f.Containers) > 0 {
		ids, err := e.ResourceIDs(ctx, f.Hosts, f.Containers)
		if err != nil {
			return LogResult{}, err
		}
		if len(ids) == 0 {
			return LogResult{Logs: []LogEntry{}}, nil
		}
		resIDs = ids
	}

	to := q.To
	if curTS != 0 && time.Unix(0, curTS+1).Before(to) {
		to = time.Unix(0, curTS+1)
	}
	res := LogResult{Logs: []LogEntry{}}
	type raw struct {
		e       LogEntry
		rid, id int64
	}
	var rows []raw
	for _, k := range e.s.Logs.Keys(q.From, to) {
		if len(rows) >= limit+1 {
			break
		}
		where := []string{"l.ts >= ?", "l.ts < ?"}
		args := []any{q.From.UnixNano(), to.UnixNano()}
		if curTS != 0 {
			where = append(where, "(l.ts < ? OR (l.ts = ? AND l.id < ?))")
			args = append(args, curTS, curTS, curID)
		}
		cw, ca := logConditions(f, resIDs)
		where, args = append(where, cw...), append(args, ca...)
		args = append(args, limit+1-len(rows))
		sqlText := `SELECT l.id, l.ts, l.service, l.sev, l.sev_text, l.body, l.trace_id, l.span_id, l.fp, l.attrs, l.resource_id
			FROM logs l WHERE ` + strings.Join(where, " AND ") + ` ORDER BY l.ts DESC, l.id DESC LIMIT ?`

		err := withPartition(ctx, e.s.Logs, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, sqlText, args...)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var id, ts, fp, rid int64
				var le LogEntry
				var tid, sid []byte
				var attrs sql.NullString
				if err := rs.Scan(&id, &ts, &le.Service, &le.SevNum, &le.Severity, &le.Body, &tid, &sid, &fp, &attrs, &rid); err != nil {
					return err
				}
				le.Time = time.Unix(0, ts).UTC()
				le.TraceID, le.SpanID = hexOrEmpty(tid), hexOrEmpty(sid)
				if fp != 0 {
					le.FP = strconv.FormatInt(fp, 10)
				}
				if attrs.Valid {
					_ = json.Unmarshal([]byte(attrs.String), &le.Attrs)
				}
				rows = append(rows, raw{le, rid, id})
			}
			return rs.Err()
		})
		if err != nil {
			return LogResult{}, err
		}
	}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		res.Next = strconv.FormatInt(last.e.Time.UnixNano(), 10) + ":" + strconv.FormatInt(last.id, 10)
	}
	ids := make([]int64, len(rows))
	for i, r := range rows {
		ids[i] = r.rid
	}
	rmap, err := e.resources(ctx, ids)
	if err != nil {
		return LogResult{}, err
	}
	for _, r := range rows {
		r.e.Resource = rmap[r.rid]
		res.Logs = append(res.Logs, r.e)
	}
	return res, nil
}

// logConditions translates a filter (except the time range) into SQL
// conditions on the logs table aliased "l". resIDs, when non-nil, restricts
// the resource ids (from the host/container filters).
func logConditions(f Filter, resIDs []int64) ([]string, []any) {
	var where []string
	var args []any
	if expr, ok := f.FTS(); ok {
		where = append(where, "l.id IN (SELECT rowid FROM logs_fts WHERE logs_fts MATCH ?)")
		args = append(args, expr)
	} else {
		for _, w := range f.NotWords {
			where = append(where, `l.body NOT LIKE ? ESCAPE '\'`)
			args = append(args, "%"+globToLike(w)+"%")
		}
	}
	if len(f.Services) > 0 {
		where = append(where, "("+likeAny("l.service", f.Services, &args)+")")
	}
	if len(f.NotServices) > 0 {
		where = append(where, "NOT ("+likeAny("l.service", f.NotServices, &args)+")")
	}
	if f.MinSev > 0 {
		where = append(where, "l.sev >= ?")
		args = append(args, f.MinSev)
	}
	if f.MaxSev > 0 {
		where = append(where, "l.sev <= ?")
		args = append(args, f.MaxSev)
	}
	if f.TraceID != nil {
		where = append(where, "l.trace_id = ?")
		args = append(args, f.TraceID)
	}
	if f.SpanID != nil {
		where = append(where, "l.span_id = ?")
		args = append(args, f.SpanID)
	}
	if f.FP != 0 {
		// "fp <> 0" lets SQLite use the partial fingerprint index.
		where = append(where, "l.fp <> 0 AND l.fp = ?")
		args = append(args, f.FP)
	}
	if resIDs != nil {
		where = append(where, "l.resource_id IN ("+placeholders(len(resIDs))+")")
		for _, id := range resIDs {
			args = append(args, id)
		}
	}
	for _, a := range f.Attrs {
		op := "="
		if a.Neg {
			op = "IS NOT"
		}
		where = append(where, "json_extract(l.attrs, ?) "+op+" ?")
		args = append(args, `$."`+strings.ReplaceAll(a.Key, `"`, ``)+`"`, a.Value)
	}
	return where, args
}

func hexOrEmpty(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return hex.EncodeToString(b)
}

// withPartition runs fn against an existing partition (no-op if absent).
func withPartition(ctx context.Context, p *store.Partitions, k store.Key, fn func(*sql.DB) error) error {
	h, err := p.Acquire(ctx, k, false)
	if err != nil || h == nil {
		return err
	}
	defer h.Release()
	return fn(h.DB)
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
	merged := map[string]*TraceSummary{}
	var order []string
	orderBy := "t.start DESC"
	if q.SortByDuration {
		orderBy = "(t.end - t.start) DESC"
	}
	for _, k := range e.s.Spans.Keys(q.From, q.To) {
		// Newest-first can stop early; slowest-first needs every partition's top N.
		if len(order) >= limit && !q.SortByDuration {
			break
		}
		where := []string{"t.start >= ?", "t.start < ?"}
		args := []any{q.From.UnixNano(), q.To.UnixNano()}
		if q.RootService != "" {
			where = append(where, "t.root_service = ?")
			args = append(args, q.RootService)
		}
		if q.Name != "" {
			where = append(where, `t.root_name LIKE ? ESCAPE '\'`)
			args = append(args, globToLike(q.Name))
		}
		if q.MinDuration > 0 {
			where = append(where, "(t.end - t.start) >= ?")
			args = append(args, q.MinDuration.Nanoseconds())
		}
		if q.ErrorsOnly {
			where = append(where, "t.errors > 0")
		}
		if q.Service != "" {
			where = append(where, "t.trace_id IN (SELECT trace_id FROM spans WHERE service = ? AND start >= ? AND start < ?)")
			args = append(args, q.Service, q.From.UnixNano(), q.To.UnixNano())
		}
		args = append(args, limit)
		err := withPartition(ctx, e.s.Spans, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, `SELECT t.trace_id, t.start, t.end, t.root_service, t.root_name, t.spans, t.errors
				FROM traces t WHERE `+strings.Join(where, " AND ")+` ORDER BY `+orderBy+` LIMIT ?`, args...)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var id []byte
				var start, end int64
				var t TraceSummary
				if err := rs.Scan(&id, &start, &end, &t.RootService, &t.RootName, &t.Spans, &t.Errors); err != nil {
					return err
				}
				key := hex.EncodeToString(id)
				if m, ok := merged[key]; ok { // trace crossing midnight
					m.Spans += t.Spans
					m.Errors += t.Errors
					continue
				}
				t.TraceID, t.Start, t.DurationMs = key, time.Unix(0, start).UTC(), float64(end-start)/1e6
				merged[key] = &t
				order = append(order, key)
			}
			return rs.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	out := make([]TraceSummary, 0, len(order))
	for _, k := range order {
		out = append(out, *merged[k])
	}
	if q.SortByDuration {
		sort.Slice(out, func(i, j int) bool { return out[i].DurationMs > out[j].DurationMs })
	}
	return out[:min(len(out), limit)], nil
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
	var spans []Span
	var rids []int64
	for _, k := range e.s.Spans.All() {
		err := withPartition(ctx, e.s.Spans, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, `SELECT span_id, parent_span_id, service, name, kind, start, dur, status, status_msg,
				http_status, peer, attrs, events, resource_id FROM spans WHERE trace_id = ?`, traceID)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var sid, pid []byte
				var kind, status int
				var start, dur, rid int64
				var attrs, events sql.NullString
				var sp Span
				if err := rs.Scan(&sid, &pid, &sp.Service, &sp.Name, &kind, &start, &dur, &status, &sp.StatusMsg,
					&sp.HTTPStatus, &sp.Peer, &attrs, &events, &rid); err != nil {
					return err
				}
				sp.SpanID, sp.ParentSpanID = hexOrEmpty(sid), hexOrEmpty(pid)
				sp.Kind, sp.Status = enumName(spanKinds, kind), enumName(statusNames, status)
				sp.Start, sp.DurationMs = time.Unix(0, start).UTC(), float64(dur)/1e6
				if attrs.Valid {
					_ = json.Unmarshal([]byte(attrs.String), &sp.Attrs)
				}
				if events.Valid {
					sp.Events = json.RawMessage(events.String)
				}
				spans = append(spans, sp)
				rids = append(rids, rid)
			}
			return rs.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	if len(spans) == 0 {
		return nil, ErrNotFound
	}
	rmap, err := e.resources(ctx, rids)
	if err != nil {
		return nil, err
	}
	for i := range spans {
		spans[i].Resource = rmap[rids[i]]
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
	where, args := "ts >= ? AND ts <= ?", []any{from.UnixNano(), to.UnixNano()}
	if service != "" {
		where += " AND service = ?"
		args = append(args, service)
	}
	args = append(args, limit)
	rs, err := e.s.Meta.QueryContext(ctx, "SELECT ts, kind, service, title, attrs FROM events WHERE "+where+" ORDER BY ts DESC LIMIT ?", args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []Event{}
	for rs.Next() {
		var ts int64
		var ev Event
		var attrs sql.NullString
		if err := rs.Scan(&ts, &ev.Kind, &ev.Service, &ev.Title, &attrs); err != nil {
			return nil, err
		}
		ev.Time = time.Unix(0, ts).UTC()
		if attrs.Valid {
			_ = json.Unmarshal([]byte(attrs.String), &ev.Attrs)
		}
		out = append(out, ev)
	}
	return out, rs.Err()
}
