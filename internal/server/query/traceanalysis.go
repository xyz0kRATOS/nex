package query

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"sort"
	"time"

	"github.com/xyz0kRATOS/nex/internal/analysis"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

// SpanError reports whether a span counts as failed: an explicit error status,
// or a 5xx on a server or client span (the same rule as ingestion).
func SpanError(s Span) bool {
	return s.Status == "error" || (s.HTTPStatus >= 500 && (s.Kind == "server" || s.Kind == "client"))
}

// Analyze runs the trace analysis on spans from Engine.Trace.
func Analyze(spans []Span) analysis.Trace {
	in := make([]analysis.Span, len(spans))
	for i, s := range spans {
		start := s.Start.UnixNano()
		in[i] = analysis.Span{
			ID: s.SpanID, Parent: s.ParentSpanID, Service: s.Service, Name: s.Name, Kind: s.Kind,
			Start: start, End: start + int64(s.DurationMs*1e6), Error: SpanError(s), Peer: s.Peer,
		}
	}
	return analysis.Analyze(in)
}

// ErrorOrigin is one place where errors start, aggregated over traces.
type ErrorOrigin struct {
	Service   string `json:"service"`
	Operation string `json:"operation"`
	// Peer is set when the failing span is a call to something not
	// instrumented (a database, an external API).
	Peer    string `json:"peer,omitempty"`
	Message string `json:"message,omitempty"`
	// Traces is how many sampled failing traces contained this origin.
	Traces       int    `json:"traces"`
	ExampleTrace string `json:"example_trace"`
	// Downstream is true when the origin is in another service than the one
	// asked about: that service's failures are caused by a dependency.
	Downstream bool `json:"downstream"`
}

// ErrorOriginsResult explains a service's failures.
type ErrorOriginsResult struct {
	Service       string        `json:"service"`
	SampledTraces int           `json:"sampled_traces"`
	Origins       []ErrorOrigin `json:"origins"`
}

// ErrorOrigins samples up to maxTraces recent failing traces that touch
// service and aggregates where their errors originated.
func (e *Engine) ErrorOrigins(ctx context.Context, service string, from, to time.Time, maxTraces int) (ErrorOriginsResult, error) {
	if maxTraces <= 0 || maxTraces > 500 {
		maxTraces = 100
	}
	res := ErrorOriginsResult{Service: service, Origins: []ErrorOrigin{}}

	// 1. Failing spans of the service, newest first, one per trace.
	var ids [][]byte
	seen := map[string]bool{}
	for _, k := range e.s.Spans.Keys(from, to) {
		if len(ids) >= maxTraces {
			break
		}
		err := withPartition(ctx, e.s.Spans, k, func(db *sql.DB) error {
			rs, err := db.QueryContext(ctx, `SELECT trace_id FROM spans
				WHERE service = ? AND start >= ? AND start < ? AND (status = 2 OR (http_status >= 500 AND kind IN (2, 3)))
				ORDER BY start DESC LIMIT ?`, service, from.UnixNano(), to.UnixNano(), maxTraces*3)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() && len(ids) < maxTraces {
				var id []byte
				if err := rs.Scan(&id); err != nil {
					return err
				}
				if !seen[string(id)] {
					seen[string(id)] = true
					ids = append(ids, id)
				}
			}
			return rs.Err()
		})
		if err != nil {
			return res, err
		}
	}
	res.SampledTraces = len(ids)
	if len(ids) == 0 {
		return res, nil
	}

	// 2. Analyze each trace and count its origins (once per trace).
	type key struct{ svc, op, peer, msg string }
	agg := map[key]*ErrorOrigin{}
	for _, id := range ids {
		spans, err := e.Trace(ctx, id)
		if err != nil {
			continue // trace expired between the two queries
		}
		byID := make(map[string]Span, len(spans))
		for _, s := range spans {
			byID[s.SpanID] = s
		}
		counted := map[key]bool{}
		for _, oid := range Analyze(spans).ErrorOrigins {
			s := byID[oid]
			k := key{s.Service, s.Name, "", errorMessage(s)}
			if s.Kind == "client" || s.Kind == "producer" {
				k.peer = s.Peer
			}
			if counted[k] {
				continue
			}
			counted[k] = true
			o := agg[k]
			if o == nil {
				o = &ErrorOrigin{
					Service: k.svc, Operation: k.op, Peer: k.peer, Message: k.msg,
					ExampleTrace: hex.EncodeToString(id), Downstream: k.svc != service,
				}
				agg[k] = o
			}
			o.Traces++
		}
	}
	for _, o := range agg {
		res.Origins = append(res.Origins, *o)
	}
	sort.Slice(res.Origins, func(i, j int) bool {
		if res.Origins[i].Traces != res.Origins[j].Traces {
			return res.Origins[i].Traces > res.Origins[j].Traces
		}
		return res.Origins[i].Service+res.Origins[i].Operation < res.Origins[j].Service+res.Origins[j].Operation
	})
	return res, nil
}

// errorMessage is the span's status message, or failing that the message of
// its recorded exception (HTTP instrumentation often resets the status
// description when it sets the error status from the response code).
func errorMessage(s Span) string {
	if s.StatusMsg != "" {
		return s.StatusMsg
	}
	var evs []struct {
		Name  string            `json:"name"`
		Attrs map[string]string `json:"attrs"`
	}
	if len(s.Events) > 0 && json.Unmarshal(s.Events, &evs) == nil {
		for _, e := range evs {
			if e.Name == "exception" {
				if m := e.Attrs["exception.message"]; m != "" {
					return m
				}
				return e.Attrs["exception.type"]
			}
		}
	}
	return ""
}

// EdgeRED returns call rate, errors and latency over time for one edge.
func (e *Engine) EdgeRED(ctx context.Context, parent, child string, from, to time.Time, step time.Duration) ([]REDPoint, error) {
	step = normalizeStep(from, to, step)
	buckets := map[int64]*redAcc{}
	err := e.redRows(ctx, "service_edges", "parent = ? AND child = ?", []any{parent, child}, from, to, step,
		func(ts int64, _, _ string, calls, errs uint64, sk *sketch.Sketch) {
			k := ts / int64(step.Seconds()) * int64(step.Seconds())
			a := buckets[k]
			if a == nil {
				a = &redAcc{sk: sketch.New()}
				buckets[k] = a
			}
			a.calls += calls
			a.errors += errs
			a.sk.Merge(sk)
		})
	if err != nil {
		return nil, err
	}
	return bucketsToPoints(buckets, step), nil
}

func bucketsToPoints(buckets map[int64]*redAcc, step time.Duration) []REDPoint {
	out := make([]REDPoint, 0, len(buckets))
	now := time.Now()
	for k, a := range buckets {
		start := time.Unix(k, 0).UTC()
		secs := step.Seconds()
		if elapsed := now.Sub(start).Seconds(); elapsed > 0 && elapsed < secs {
			secs = elapsed // the newest bucket is still filling
		}
		out = append(out, a.point(start, secs))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out
}
