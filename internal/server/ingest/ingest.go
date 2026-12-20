// Package ingest converts OTLP export requests into storage rows: it
// deduplicates resources and metric series, fingerprints warning-and-above
// log messages, records container lifecycle events, summarises traces, and
// feeds the per-minute RED, edge and metric aggregators.
package ingest

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/xyz0kRATOS/nex/internal/fingerprint"
	"github.com/xyz0kRATOS/nex/internal/otlprecv"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
	"github.com/xyz0kRATOS/nex/internal/sampling"
	"github.com/xyz0kRATOS/nex/internal/server/logmetric"
	"github.com/xyz0kRATOS/nex/internal/server/quota"
	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// UnknownService is used when a resource has no service.name.
const UnknownService = "unknown_service"

// Ingester implements otlprecv.Sink on top of the store.
type Ingester struct {
	s   *store.Store
	w   *store.Writer
	agg *Aggregator

	// SubmitTimeout bounds how long a request waits for writer capacity
	// before the client is told to back off.
	SubmitTimeout time.Duration

	// Window bounds accepted record timestamps. Storage creates one file per
	// day of data, so without it a single request with scattered timestamps
	// could create thousands of partitions (and future-dated ones would
	// never age out).
	Window Window

	// LogMetrics, when set, counts records matching log-based metric
	// definitions. With none defined it costs one atomic load per request.
	LogMetrics *logmetric.Registry

	// Quota rate-limits requests per ingest token (nil: unlimited).
	Quota *quota.Limiter
	// Attrs bounds the attributes stored per record.
	Attrs AttrLimits
	// Sampling stores a share of the traces sent straight to the server.
	Sampling Sampling
	// Log receives cardinality warnings (nil: discarded).
	Log *slog.Logger

	fpMu sync.Mutex
	fps  map[fpKey]*fpStat

	warnMu sync.Mutex
	warned map[string]time.Time // cardinality warnings, at most one a minute per key

	logs, spans, points, unsupported, outOfRange           atomic.Int64
	sampledOut, resOverflow, seriesOverflow, seriesDropped atomic.Int64
	attrsDropped, attrsTruncated                           atomic.Int64
}

// AttrLimits bounds attributes per log record, span, resource and metric
// point. Zero values are unlimited.
type AttrLimits struct {
	MaxAttributes int // per record; the rest are dropped
	MaxValueBytes int // longer values are cut at a UTF-8 boundary
}

// Sampling is head sampling for spans that did not pass an agent's tail
// sampler. Unsampled spans still feed RED and edge aggregation.
type Sampling struct {
	Enabled     bool
	Probability float64
	KeepErrors  bool
}

// keep reports whether a span of traceID is stored.
func (s Sampling) keep(traceID []byte, isErr bool) bool {
	return !s.Enabled || (s.KeepErrors && isErr) || sampling.Keep(traceID, s.Probability)
}

// Window is how far from the receive time a record may be stamped. Records
// outside it are dropped and counted. A zero past bound means "no limit".
type Window struct {
	Logs, Spans, Points time.Duration // oldest accepted age, per signal
	Future              time.Duration // furthest accepted time ahead (clock skew)
}

// inWindow reports whether ts (unix nanos) is acceptable given maxAge.
func (in *Ingester) inWindow(ts, now int64, maxAge time.Duration) bool {
	if ts <= 0 || ts > now+in.Window.Future.Nanoseconds() {
		in.outOfRange.Add(1)
		return false
	}
	if maxAge > 0 && ts < now-maxAge.Nanoseconds() {
		in.outOfRange.Add(1)
		return false
	}
	return true
}

type fpKey struct {
	fp      int64
	service string
}

type fpStat struct {
	template    string
	sev         int32
	first, last int64
	count       int64
}

// New returns an Ingester.
func New(s *store.Store, w *store.Writer, agg *Aggregator) *Ingester {
	return &Ingester{
		s: s, w: w, agg: agg, SubmitTimeout: 5 * time.Second, Window: Window{Future: time.Hour},
		fps: map[fpKey]*fpStat{}, warned: map[string]time.Time{},
	}
}

func (in *Ingester) submit(ctx context.Context, b *store.Batch) error {
	ctx, cancel := context.WithTimeout(ctx, in.SubmitTimeout)
	defer cancel()
	if err := in.w.Submit(ctx, b); err != nil {
		if errors.Is(err, store.ErrBusy) {
			return otlprecv.ErrBusy
		}
		return err
	}
	return nil
}

// ------------------------------------------------------------- resources ---

type res struct {
	id        int64
	service   string
	namespace string
	host      string
	container string
}

func (in *Ingester) resource(ctx context.Context, r *resourcepb.Resource) (res, error) {
	attrs := in.attrMap(r.GetAttributes())
	svc := attrs["service.name"]
	if svc == "" {
		svc = UnknownService
	}
	id, err := in.s.ResourceID(ctx, store.Resource{
		Service: svc, Namespace: attrs["service.namespace"], Host: attrs["host.name"],
		ContainerID: attrs["container.id"], ContainerName: attrs["container.name"], Attrs: attrs,
	})
	if errors.Is(err, store.ErrCardinality) {
		in.resOverflow.Add(1)
		in.warnCardinality("resources", "resource cap reached; new resources share an overflow resource", "service", svc)
		id, err = in.s.OverflowResourceID(ctx, svc)
	}
	if err != nil {
		return res{}, fmt.Errorf("resource: %w", err)
	}
	return res{id: id, service: svc, namespace: attrs["service.namespace"], host: attrs["host.name"], container: attrs["container.name"]}, nil
}

// ------------------------------------------------------------------ logs ---

// ConsumeLogs implements otlprecv.Sink.
func (in *Ingester) ConsumeLogs(ctx context.Context, req *collogspb.ExportLogsServiceRequest) error {
	n := 0
	for _, rl := range req.ResourceLogs {
		for _, sl := range rl.ScopeLogs {
			n += len(sl.LogRecords)
		}
	}
	if err := in.Quota.Allow(ctx, quota.Logs, n, req); err != nil {
		return err
	}
	b := &store.Batch{}
	now := time.Now().UnixNano()
	lm := in.LogMetrics.Current()
	for _, rl := range req.ResourceLogs {
		r, err := in.resource(ctx, rl.GetResource())
		if err != nil {
			return err
		}
		var newest int64
		for _, sl := range rl.ScopeLogs {
			for _, lr := range sl.LogRecords {
				if !in.inWindow(logTS(lr, now), now, in.Window.Logs) {
					continue
				}
				row := in.logRow(r, lr, now)
				b.Logs = append(b.Logs, row)
				newest = max(newest, row.TS)
				if lm != nil {
					lm.Observe(ctx, &logmetric.Record{
						TS: row.TS, Service: row.Service, Host: r.host, Container: r.container, Sev: row.Sev,
						Body: row.Body, TraceID: row.TraceID, SpanID: row.SpanID, FP: row.FP, Attrs: row.Attrs,
					})
				}
				if ev, ok := eventFrom(r, lr, row); ok {
					b.Events = append(b.Events, ev)
				}
			}
		}
		in.s.TouchService(r.service, r.namespace, newest)
	}
	in.logs.Add(int64(len(b.Logs)))
	return in.submit(ctx, b)
}

// logTS is a record's event time, falling back to observed then receive time.
// Values past MaxInt64 wrap negative and are rejected by inWindow.
func logTS(lr *logspb.LogRecord, now int64) int64 {
	ts := int64(lr.TimeUnixNano) //nolint:gosec // nanos since 1970 fit in int64
	if ts == 0 {
		ts = int64(lr.ObservedTimeUnixNano) //nolint:gosec // see above
	}
	if ts == 0 {
		ts = now
	}
	return ts
}

func (in *Ingester) logRow(r res, lr *logspb.LogRecord, now int64) store.LogRow {
	ts := logTS(lr, now)
	observed := int64(lr.ObservedTimeUnixNano) //nolint:gosec // see above
	if observed == 0 {
		observed = now
	}
	sev := int32(lr.SeverityNumber)
	sevText := lr.SeverityText
	if sevText == "" {
		sevText = severityText(sev)
	} else {
		sevText = strings.ToUpper(sevText)
	}
	body := anyString(lr.Body)
	row := store.LogRow{
		TS: ts, Observed: observed, ResourceID: r.id, Service: r.service,
		Sev: sev, SevText: sevText, Body: body,
		TraceID: validID(lr.TraceId, 16), SpanID: validID(lr.SpanId, 8),
		Attrs: in.attrJSON(lr.Attributes),
	}
	// Fingerprint warnings and errors: that's what incidents group by, and
	// skipping info/debug keeps the per-line CPU cost low.
	if sev >= int32(logspb.SeverityNumber_SEVERITY_NUMBER_WARN) {
		tmpl, fp := fingerprint.Of(body)
		row.FP = fp
		in.countFingerprint(fpKey{fp, r.service}, tmpl, sev, ts)
		in.agg.Error(r.service, fp, sev, ts)
	}
	return row
}

func (in *Ingester) countFingerprint(k fpKey, tmpl string, sev int32, ts int64) {
	in.fpMu.Lock()
	defer in.fpMu.Unlock()
	st := in.fps[k]
	if st == nil {
		in.fps[k] = &fpStat{template: tmpl, sev: sev, first: ts, last: ts, count: 1}
		return
	}
	st.count++
	st.first, st.last = min(st.first, ts), max(st.last, ts)
	st.sev = max(st.sev, sev)
}

// FlushFingerprints merges fingerprint counts into meta.db.
func (in *Ingester) FlushFingerprints(ctx context.Context) error {
	in.fpMu.Lock()
	pending := in.fps
	in.fps = map[fpKey]*fpStat{}
	in.fpMu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	tx, err := in.s.Meta.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for k, st := range pending {
		if _, err := tx.ExecContext(ctx, `INSERT INTO log_fingerprints (fp, service, template, sev, first_seen, last_seen, count)
			VALUES (?,?,?,?,?,?,?)
			ON CONFLICT(fp, service) DO UPDATE SET sev = max(sev, excluded.sev),
			first_seen = min(first_seen, excluded.first_seen), last_seen = max(last_seen, excluded.last_seen),
			count = count + excluded.count`,
			k.fp, k.service, st.template, st.sev, st.first, st.last, st.count); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// eventFrom recognises lifecycle events emitted by the agent's Docker
// collector (event.name = container.<action>, nex.event = true).
func eventFrom(r res, lr *logspb.LogRecord, row store.LogRow) (store.EventRow, bool) {
	var name string
	isEvent := false
	for _, a := range lr.Attributes {
		switch a.Key {
		case "event.name":
			name = a.Value.GetStringValue()
		case "nex.event":
			isEvent = a.Value.GetBoolValue() || a.Value.GetStringValue() == "true"
		}
	}
	if !isEvent || name == "" {
		return store.EventRow{}, false
	}
	return store.EventRow{
		TS: row.TS, Kind: strings.TrimPrefix(name, "container."), Service: r.service,
		ResourceID: r.id, Title: row.Body, Attrs: row.Attrs,
	}, true
}

// ----------------------------------------------------------------- spans ---

// ConsumeTraces implements otlprecv.Sink.
func (in *Ingester) ConsumeTraces(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) error {
	n := 0
	for _, rs := range req.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			n += len(ss.Spans)
		}
	}
	if err := in.Quota.Allow(ctx, quota.Spans, n, req); err != nil {
		return err
	}
	b := &store.Batch{}
	traces := map[string]*store.TraceRow{}
	now := time.Now().UnixNano()
	for _, rs := range req.ResourceSpans {
		r, err := in.resource(ctx, rs.GetResource())
		if err != nil {
			return err
		}
		var newest int64
		for _, ss := range rs.ScopeSpans {
			// Spans an agent's tail sampler already decided on skip head sampling.
			decided := sampling.ScopeDecided(ss.Scope)
			for _, sp := range ss.Spans {
				row, isErr, stub, ok := in.spanRow(r, sp)
				if !ok || !in.inWindow(row.Start, now, in.Window.Spans) {
					continue
				}
				if stub || (!decided && !in.Sampling.keep(row.TraceID, isErr)) {
					// Sampled out: count it in RED and edges, store nothing.
					in.aggregateOnly(row, isErr)
					newest = max(newest, row.Start)
					continue
				}
				b.Spans = append(b.Spans, row)
				newest = max(newest, row.Start)
				in.agg.Span(&b.Spans[len(b.Spans)-1], isErr)

				t := traces[string(row.TraceID)]
				if t == nil {
					t = &store.TraceRow{TraceID: row.TraceID, Start: row.Start, End: row.Start + row.Dur}
					traces[string(row.TraceID)] = t
				}
				t.Start, t.End = min(t.Start, row.Start), max(t.End, row.Start+row.Dur)
				t.Spans++
				if isErr {
					t.Errors++
				}
				if len(row.ParentSpanID) == 0 {
					t.RootService, t.RootName = row.Service, row.Name
				}
			}
		}
		in.s.TouchService(r.service, r.namespace, newest)
	}
	for _, t := range traces {
		b.Traces = append(b.Traces, *t)
	}
	in.spans.Add(int64(len(b.Spans)))
	return in.submit(ctx, b)
}

func (in *Ingester) aggregateOnly(row store.SpanRow, isErr bool) {
	in.sampledOut.Add(1)
	in.agg.Span(&row, isErr)
}

// spanRow converts a span; ok is false for spans without valid ids. stub
// reports a span an agent sampled out (sampling.StubAttr): its attributes
// and events are not encoded since it won't be stored.
func (in *Ingester) spanRow(r res, sp *tracepb.Span) (row store.SpanRow, isErr, stub, ok bool) {
	tid, sid := validID(sp.TraceId, 16), validID(sp.SpanId, 8)
	if tid == nil || sid == nil {
		return store.SpanRow{}, false, false, false
	}
	start := int64(sp.StartTimeUnixNano) //nolint:gosec // nanos since 1970 fit
	end := int64(sp.EndTimeUnixNano)     //nolint:gosec // see above
	dur := max(end-start, 0)
	attrs := in.attrMap(sp.Attributes)
	stub = attrs[sampling.StubAttr] == "true"
	httpStatus := firstInt(attrs, "http.response.status_code", "http.status_code")
	status := int32(sp.Status.GetCode())
	kind := int32(sp.Kind)
	isErr = status == int32(tracepb.Status_STATUS_CODE_ERROR) ||
		(httpStatus >= 500 && (kind == kindServer || kind == kindClient))
	row = store.SpanRow{
		TraceID: tid, SpanID: sid, ParentSpanID: validID(sp.ParentSpanId, 8),
		Service: r.service, Name: sp.Name, Kind: kind, Start: start, Dur: dur,
		Status: status, StatusMsg: sp.Status.GetMessage(), HTTPStatus: int32(httpStatus), //nolint:gosec // HTTP codes are small
		Peer: peerOf(attrs), ResourceID: r.id,
	}
	if !stub {
		if len(attrs) > 0 {
			b, _ := json.Marshal(attrs) // the map built above; no second conversion
			row.Attrs = string(b)
		}
		row.Events = in.eventsJSON(sp.Events)
	}
	return row, isErr, stub, true
}

// peerOf names the remote side of a client span when the callee may not be
// instrumented (databases, caches, external APIs).
func peerOf(a map[string]string) string {
	if v := a["peer.service"]; v != "" {
		return v
	}
	if v := a["db.system"]; v != "" {
		if n := a["db.name"]; n != "" {
			return v + ":" + n
		}
		return v
	}
	if v := a["messaging.system"]; v != "" {
		return v
	}
	for _, k := range []string{"server.address", "net.peer.name", "http.host"} {
		if v := a[k]; v != "" {
			return v
		}
	}
	return ""
}

func (in *Ingester) eventsJSON(evs []*tracepb.Span_Event) string {
	if len(evs) == 0 {
		return ""
	}
	type ev struct {
		Name  string            `json:"name"`
		Time  int64             `json:"time"`
		Attrs map[string]string `json:"attrs,omitempty"`
	}
	out := make([]ev, 0, min(len(evs), 32))
	for _, e := range evs[:min(len(evs), 32)] {
		out = append(out, ev{Name: e.Name, Time: int64(e.TimeUnixNano), Attrs: in.attrMap(e.Attributes)}) //nolint:gosec // nanos fit
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// --------------------------------------------------------------- metrics ---

// ConsumeMetrics implements otlprecv.Sink.
func (in *Ingester) ConsumeMetrics(ctx context.Context, req *colmetricspb.ExportMetricsServiceRequest) error {
	n := 0
	for _, rm := range req.ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				n += otlpx.DataPoints(m)
			}
		}
	}
	if err := in.Quota.Allow(ctx, quota.Points, n, req); err != nil {
		return err
	}
	b := &store.Batch{}
	for _, rm := range req.ResourceMetrics {
		r, err := in.resource(ctx, rm.GetResource())
		if err != nil {
			return err
		}
		// Host-level metrics (no service.name) belong to a host, not a service.
		if r.service == UnknownService {
			r.service = ""
		}
		var newest int64
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				n, err := in.metric(ctx, r, m, b)
				if err != nil {
					return err
				}
				newest = max(newest, n)
			}
		}
		in.s.TouchService(r.service, r.namespace, newest)
	}
	in.points.Add(int64(len(b.Points) + len(b.Hists)))
	return in.submit(ctx, b)
}

func (in *Ingester) metric(ctx context.Context, r res, m *metricspb.Metric, b *store.Batch) (int64, error) {
	var newest int64
	now := time.Now().UnixNano()
	number := func(typ, temporality int, monotonic bool, pts []*metricspb.NumberDataPoint) error {
		for _, p := range pts {
			if !in.inWindow(int64(p.TimeUnixNano), now, in.Window.Points) { //nolint:gosec // overflow goes negative and is rejected
				continue
			}
			id, ok, err := in.seriesID(ctx, store.Series{
				Name: m.Name, Type: typ, Temporality: temporality, Monotonic: monotonic, Unit: m.Unit,
				ResourceID: r.id, Service: r.service, Labels: in.attrMap(p.Attributes),
			})
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			var v float64
			switch x := p.Value.(type) {
			case *metricspb.NumberDataPoint_AsDouble:
				v = x.AsDouble
			case *metricspb.NumberDataPoint_AsInt:
				v = float64(x.AsInt)
			}
			ts := int64(p.TimeUnixNano / 1e6) //nolint:gosec // ms since 1970 fit
			newest = max(newest, ts*1e6)
			b.Points = append(b.Points, store.PointRow{SeriesID: id, TS: ts, Value: v})
			in.agg.Point(id, ts, v)
		}
		return nil
	}
	switch d := m.Data.(type) {
	case *metricspb.Metric_Gauge:
		return newest, number(store.MetricGauge, 0, false, d.Gauge.DataPoints)
	case *metricspb.Metric_Sum:
		return newest, number(store.MetricSum, int(d.Sum.AggregationTemporality), d.Sum.IsMonotonic, d.Sum.DataPoints)
	case *metricspb.Metric_Histogram:
		for _, p := range d.Histogram.DataPoints {
			if !in.inWindow(int64(p.TimeUnixNano), now, in.Window.Points) { //nolint:gosec // overflow goes negative and is rejected
				continue
			}
			id, ok, err := in.seriesID(ctx, store.Series{
				Name: m.Name, Type: store.MetricHistogram, Temporality: int(d.Histogram.AggregationTemporality),
				Unit: m.Unit, ResourceID: r.id, Service: r.service, Labels: in.attrMap(p.Attributes),
			})
			if err != nil {
				return newest, err
			}
			if !ok {
				continue
			}
			bounds, _ := json.Marshal(p.ExplicitBounds)
			counts, _ := json.Marshal(p.BucketCounts)
			ts := int64(p.TimeUnixNano / 1e6) //nolint:gosec // ms since 1970 fit
			newest = max(newest, ts*1e6)
			b.Hists = append(b.Hists, store.HistRow{
				SeriesID: id, TS: ts, Count: int64(p.Count), Sum: p.GetSum(), //nolint:gosec // counts fit
				Bounds: string(bounds), Counts: string(counts),
			})
		}
	default:
		// Exponential histograms and summaries are not stored yet.
		in.unsupported.Add(1)
	}
	return newest, nil
}

// seriesID resolves a series, folding it into the metric's overflow series
// when a cardinality cap is reached. ok is false when the point must be
// dropped (the overflow budget is exhausted too).
func (in *Ingester) seriesID(ctx context.Context, sr store.Series) (id int64, ok bool, err error) {
	id, err = in.s.SeriesID(ctx, sr)
	if !errors.Is(err, store.ErrCardinality) {
		return id, err == nil, err
	}
	in.warnCardinality("metric:"+sr.Name, "metric series cap reached; new series go to the overflow series", "metric", sr.Name)
	id, err = in.s.OverflowSeriesID(ctx, sr)
	if errors.Is(err, store.ErrCardinality) {
		in.seriesDropped.Add(1)
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	in.seriesOverflow.Add(1)
	return id, true, nil
}

// warnCardinality logs at most once a minute per key.
func (in *Ingester) warnCardinality(key, msg string, args ...any) {
	if in.Log == nil {
		return
	}
	now := time.Now()
	in.warnMu.Lock()
	if last, ok := in.warned[key]; ok && now.Sub(last) < time.Minute {
		in.warnMu.Unlock()
		return
	}
	if len(in.warned) >= 10_000 { // keys are metric names: bound the map
		clear(in.warned)
	}
	in.warned[key] = now
	in.warnMu.Unlock()
	in.Log.Warn(msg, args...)
}

// Stats reports items ingested since start.
type Stats struct {
	Logs        int64 `json:"logs"`
	Spans       int64 `json:"spans"`
	Points      int64 `json:"points"`
	Unsupported int64 `json:"unsupported_metrics"`
	OutOfRange  int64 `json:"out_of_range"` // dropped: timestamp outside Window
	// SampledOut spans were counted in RED/edges but not stored.
	SampledOut int64 `json:"sampled_out_spans"`
	// ResourceOverflow requests used an overflow resource (cap reached).
	ResourceOverflow int64 `json:"resource_overflow"`
	// SeriesOverflow points went to an overflow series; SeriesDropped points
	// were dropped because the overflow budget was exhausted too.
	SeriesOverflow int64 `json:"series_overflow_points"`
	SeriesDropped  int64 `json:"series_dropped_points"`
	// AttrsDropped / AttrsTruncated count attributes over the limits.
	AttrsDropped   int64 `json:"attributes_dropped"`
	AttrsTruncated int64 `json:"attributes_truncated"`
}

// Stats returns counters.
func (in *Ingester) Stats() Stats {
	return Stats{
		Logs: in.logs.Load(), Spans: in.spans.Load(), Points: in.points.Load(),
		Unsupported: in.unsupported.Load(), OutOfRange: in.outOfRange.Load(),
		SampledOut: in.sampledOut.Load(), ResourceOverflow: in.resOverflow.Load(),
		SeriesOverflow: in.seriesOverflow.Load(), SeriesDropped: in.seriesDropped.Load(),
		AttrsDropped: in.attrsDropped.Load(), AttrsTruncated: in.attrsTruncated.Load(),
	}
}

// ---------------------------------------------------------------- helpers ---

func validID(b []byte, n int) []byte {
	if len(b) != n {
		return nil
	}
	for _, c := range b {
		if c != 0 {
			return b
		}
	}
	return nil
}

func attrMap(kvs []*commonpb.KeyValue) map[string]string {
	m := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		m[kv.Key] = anyString(kv.Value)
	}
	return m
}

// attrMap converts attributes, applying the attribute limits.
func (in *Ingester) attrMap(kvs []*commonpb.KeyValue) map[string]string {
	n := len(kvs)
	if lim := in.Attrs.MaxAttributes; lim > 0 && n > lim {
		in.attrsDropped.Add(int64(n - lim))
		n = lim
	}
	m := make(map[string]string, n)
	truncated := 0
	for _, kv := range kvs[:n] {
		v := anyString(kv.Value)
		if lim := in.Attrs.MaxValueBytes; lim > 0 && len(v) > lim {
			v = truncateUTF8(v, lim)
			truncated++
		}
		m[kv.Key] = v
	}
	if truncated > 0 {
		in.attrsTruncated.Add(int64(truncated))
	}
	return m
}

// truncateUTF8 cuts s to at most n bytes without splitting a character.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func (in *Ingester) attrJSON(kvs []*commonpb.KeyValue) string {
	if len(kvs) == 0 {
		return ""
	}
	b, _ := json.Marshal(in.attrMap(kvs))
	return string(b)
}

func anyString(v *commonpb.AnyValue) string {
	if v == nil {
		return ""
	}
	switch x := v.Value.(type) {
	case *commonpb.AnyValue_StringValue:
		return x.StringValue
	case *commonpb.AnyValue_BoolValue:
		return strconv.FormatBool(x.BoolValue)
	case *commonpb.AnyValue_IntValue:
		return strconv.FormatInt(x.IntValue, 10)
	case *commonpb.AnyValue_DoubleValue:
		return strconv.FormatFloat(x.DoubleValue, 'g', -1, 64)
	case *commonpb.AnyValue_BytesValue:
		return hex.EncodeToString(x.BytesValue)
	case *commonpb.AnyValue_ArrayValue:
		parts := make([]string, len(x.ArrayValue.Values))
		for i, e := range x.ArrayValue.Values {
			parts[i] = anyString(e)
		}
		b, _ := json.Marshal(parts)
		return string(b)
	case *commonpb.AnyValue_KvlistValue:
		b, _ := json.Marshal(attrMap(x.KvlistValue.Values))
		return string(b)
	}
	return ""
}

func firstInt(a map[string]string, keys ...string) int {
	for _, k := range keys {
		if v, err := strconv.Atoi(a[k]); err == nil {
			return v
		}
	}
	return 0
}

func severityText(n int32) string {
	switch {
	case n == 0:
		return ""
	case n <= 4:
		return "TRACE"
	case n <= 8:
		return "DEBUG"
	case n <= 12:
		return "INFO"
	case n <= 16:
		return "WARN"
	case n <= 20:
		return "ERROR"
	default:
		return "FATAL"
	}
}
