package store

import (
	"context"
	"time"

	"github.com/xyz0kRATOS/nex/internal/sketch"
)

// TelemetryStore is the telemetry data plane: logs, spans and traces, metric
// points, the rollups computed at ingest (metric, RED, edge and error
// counts), deploy/lifecycle events, and the dimension tables (resources,
// services, metric series, error signatures) queries resolve against.
//
// Control-plane state (users, tokens, incidents, alert rules, dashboards,
// saved searches, SLO definitions, ...) is not part of it: it lives in
// meta.db behind its own repositories whatever the telemetry backend.
//
// Every method may be called concurrently, except that Write is only called
// by the Writer goroutine (one call at a time).
//
// Time conventions: logs, spans and events use unix nanoseconds; raw metric
// points unix milliseconds; rollup rows unix seconds at the start of their
// minute or hour. Ranges are half-open [From, To) unless stated otherwise.
// Scan callbacks run synchronously; returning an error stops the scan and
// returns that error.
type TelemetryStore interface {
	TelemetryWriter
	Dimensions
	LogReader
	TraceReader
	MetricReader
	RollupReader
	EventReader
	Maintenance
}

// BatchWriter stores coalesced batches; the Writer calls it.
type BatchWriter interface {
	// Write stores every row of b. Trace summaries are merged into any
	// stored summary of the same trace (see TraceRow); spans, points and
	// histograms with an existing key (trace+span id, series+ts) replace it.
	Write(ctx context.Context, b *Batch) error
}

// TelemetryWriter is the write side.
type TelemetryWriter interface {
	BatchWriter
	// MergeRollups adds r into the 1-minute rollups: counts, sums and
	// sketches add to an existing row, min/max combine, sev takes the max
	// and last replaces. Data replayed late (an agent's spool) is therefore
	// counted, not overwritten.
	MergeRollups(ctx context.Context, r *Rollups) error
	// PutRollups stores r at res, replacing rows with the same key (the
	// hourly rollup job rebuilds whole hours).
	PutRollups(ctx context.Context, res Resolution, r *Rollups) error
	// InsertEvents stores events (also written as part of a Batch).
	InsertEvents(ctx context.Context, rows []EventRow) error
	// UpsertFingerprints merges error signature counts: sev max, first
	// min, last max, count added; the template is kept from the first row.
	UpsertFingerprints(ctx context.Context, rows []FingerprintRow) error
}

// Dimensions are the resource, service and metric series identities that
// telemetry rows refer to by id. Id lookups are on the ingest hot path and
// must be cached by the implementation.
type Dimensions interface {
	// ResourceID returns the id for r, creating it on first sight. It
	// returns ErrCardinality when r is new and the resource cap is reached.
	ResourceID(ctx context.Context, r Resource) (int64, error)
	// OverflowResourceID returns the overflow resource for a service, used
	// when ResourceID hits the cap.
	OverflowResourceID(ctx context.Context, service string) (int64, error)
	// SeriesID returns the id for sr, creating it on first sight, or
	// ErrCardinality when sr is new and a series cap is reached.
	SeriesID(ctx context.Context, sr Series) (int64, error)
	// OverflowSeriesID returns the overflow series for sr's metric and
	// resource, or ErrCardinality past the overflow budget.
	OverflowSeriesID(ctx context.Context, sr Series) (int64, error)
	// SetLimits applies cardinality caps. Call before ingesting.
	SetLimits(l Limits)
	// Cardinality returns cache sizes and the top n metrics by active series.
	Cardinality(n int) Cardinality
	// TouchService records activity for a service (persisted by FlushMeta).
	TouchService(name, namespace string, ts int64)
	// ServiceList returns every known service, including ones not yet
	// persisted, sorted by name.
	ServiceList() []ServiceInfo
	// FlushMeta persists batched last-seen updates and sweeps idle cache
	// entries.
	FlushMeta(ctx context.Context) error

	// Resources resolves resource ids (unknown ids are absent).
	Resources(ctx context.Context, ids []int64) (map[int64]ResourceInfo, error)
	// ResourceIDs returns resources whose host matches any of hosts and
	// whose container name matches any of containers (an empty list is no
	// condition; at least one list must be non-empty). Patterns containing
	// * are globs and, like SQL LIKE, ASCII case-insensitive; others match
	// exactly.
	ResourceIDs(ctx context.Context, hosts, containers []string) ([]int64, error)
	// ServicesWithResourceAttr lists, sorted, the distinct services of
	// resources carrying attribute key=value.
	ServicesWithResourceAttr(ctx context.Context, key, value string) ([]string, error)
}

// LogReader searches and counts log records.
type LogReader interface {
	// SearchLogs returns matching records newest first (ties: newest
	// written first), at most q.Limit, and an opaque cursor for the next
	// (older) page when there are more.
	SearchLogs(ctx context.Context, q LogSearch) (LogPage, error)
	// CountLogs counts matching records in [from, to).
	CountLogs(ctx context.Context, f LogFilter, from, to time.Time) (int64, error)
	// LogHistogram counts matching records in [from, to) per bucket of
	// step (a whole number of seconds), keyed by bucket start in unix
	// seconds; empty buckets are absent.
	LogHistogram(ctx context.Context, f LogFilter, from, to time.Time, step time.Duration) (map[int64]float64, error)
	// FingerprintTemplate returns an error signature's message template
	// ("" and no error when unknown).
	FingerprintTemplate(ctx context.Context, fp int64, service string) (string, error)
}

// TraceReader reads spans and trace summaries.
type TraceReader interface {
	// SearchTraces returns trace summaries newest first (slowest first with
	// SortByDuration), at most q.Limit. A trace whose summary is stored in
	// several time partitions appears once, with spans and errors added.
	SearchTraces(ctx context.Context, q TraceQuery) ([]TraceRow, error)
	// TraceSpans returns every span of a trace (empty when unknown), oldest
	// storage period first.
	TraceSpans(ctx context.Context, traceID []byte) ([]SpanRow, error)
	// FailingTraceIDs returns up to max distinct trace ids of failing spans
	// (status error, or HTTP 5xx on a server/client span) of service in
	// [from, to), newest first.
	FailingTraceIDs(ctx context.Context, service string, from, to time.Time, max int) ([][]byte, error)
	// SpanAttrCounts counts the spans of q.Service with kind q.Kind in
	// [q.From, q.To) per combination of the values of q.Keys (missing
	// attributes are ""), calling fn per combination; a combination may be
	// reported more than once (once per storage partition).
	SpanAttrCounts(ctx context.Context, q SpanQuery, fn func(values []string, n int64)) error
	// SlowestSpans returns a superset of the q.Limit longest spans of
	// q.Service with kind q.Kind in [q.From, q.To), in no particular order.
	SlowestSpans(ctx context.Context, q SpanQuery) ([]SlowSpan, error)
}

// MetricReader reads metric series and raw samples.
type MetricReader interface {
	// FindSeries returns series matching f, ordered by id.
	FindSeries(ctx context.Context, f SeriesFilter) ([]SeriesInfo, error)
	// MetricNames lists metrics per (name, type, unit) ordered by name,
	// optionally only those with series of one service.
	MetricNames(ctx context.Context, service string) ([]MetricFamily, error)
	// MetricCatalog lists metrics per (name, type) ordered by name, with
	// Monotonic and Unit the maximum over their series.
	MetricCatalog(ctx context.Context) ([]MetricFamily, error)
	// ScanPoints calls fn for each raw point of q.SeriesIDs in [q.From, q.To).
	ScanPoints(ctx context.Context, q PointQuery, fn func(PointRow) error) error
	// ScanHistograms calls fn for each raw histogram point of q.SeriesIDs
	// in [q.From, q.To).
	ScanHistograms(ctx context.Context, q PointQuery, fn func(HistRow) error) error
	// HistogramBounds returns, per series, the explicit bucket bounds of a
	// histogram point stored in a storage partition overlapping [from, to)
	// (unix ms), preferring the oldest such partition and its newest point.
	HistogramBounds(ctx context.Context, seriesIDs []int64, from, to int64) (map[int64][]float64, error)
}

// RollupReader reads the 1-minute and 1-hour rollups.
type RollupReader interface {
	// ScanRED calls fn for each RED or edge row matching q.
	ScanRED(ctx context.Context, q REDQuery, fn func(REDRow) error) error
	// REDPairs returns the distinct key pairs (service, operation) or
	// (parent, child) with rows matching q, sorted.
	REDPairs(ctx context.Context, q REDQuery) ([][2]string, error)
	// ScanMetricRollups calls fn for each metric rollup row of q.SeriesIDs.
	ScanMetricRollups(ctx context.Context, q MetricRollupQuery, fn func(MetricRollupRow) error) error
	// ErrorCounts calls fn for each error signature count row matching q.
	ErrorCounts(ctx context.Context, q ErrorCountQuery, fn func(ErrorCountRow) error) error
}

// EventReader reads lifecycle and deploy events.
type EventReader interface {
	// Events lists events with from <= ts <= to (inclusive: an event posted
	// "now" shows in a query ending "now"), newest first, at most limit.
	Events(ctx context.Context, q EventQuery) ([]EventRow, error)
}

// Maintenance is retention, small persistent state and health.
type Maintenance interface {
	// KV reads a small persistent value ("" if absent).
	KV(ctx context.Context, key string) (string, error)
	// SetKV writes a small persistent value.
	SetKV(ctx context.Context, key, value string) error
	// Oldest returns the start of the oldest stored period of kind (at or
	// before its oldest row), false when there is none.
	Oldest(kind Kind) (time.Time, bool)
	// DropExpired deletes data of kind whose whole storage period ended at
	// or before cutoff, returning the start of each period dropped. Data in
	// use may be kept until a later call.
	DropExpired(ctx context.Context, kind Kind, cutoff time.Time) ([]time.Time, error)
	// PruneFingerprints deletes error signatures last seen before (unix nanos).
	PruneFingerprints(ctx context.Context, before int64) error
	// PruneEvents deletes events older than before (unix nanos).
	PruneEvents(ctx context.Context, before int64) error
	// Usage reports bytes on disk per area.
	Usage() map[string]int64
	// Ping checks the store answers (readiness).
	Ping(ctx context.Context) error
	// Close releases everything.
	Close() error
}

// Kind is a class of telemetry data with its own retention.
type Kind int

// Kinds.
const (
	KindLogs Kind = iota
	KindSpans
	KindPoints
	KindRollup1m
	KindRollup1h
)

// Resolution of rollup data.
type Resolution int

// Resolutions.
const (
	Res1m Resolution = iota
	Res1h
)

// REDTable selects request (RED) or edge rollups.
type REDTable int

// RED tables.
const (
	// REDServices rows are keyed (service, operation).
	REDServices REDTable = iota
	// REDEdges rows are keyed (parent, child).
	REDEdges
)

// Rollups are rows of the rollup tables, for MergeRollups and PutRollups.
type Rollups struct {
	RED     []REDCell
	Edges   []REDCell
	Metrics []MetricCell
	Errors  []ErrorCell
}

// Len is the number of rows.
func (r *Rollups) Len() int { return len(r.RED) + len(r.Edges) + len(r.Metrics) + len(r.Errors) }

// REDCell is one RED (A=service, B=operation) or edge (A=parent, B=child)
// rollup row.
type REDCell struct {
	TS            int64 // unix seconds
	A, B          string
	Calls, Errors uint64
	DurSum        float64 // ms
	Sketch        *sketch.Sketch
}

// MetricCell is one metric rollup row.
type MetricCell struct {
	TS, SeriesID        int64
	Min, Max, Sum, Last float64
	Count               int64
}

// ErrorCell is one error signature count row.
type ErrorCell struct {
	TS      int64
	Service string
	FP      int64
	Sev     int32
	Count   int64
}

// FingerprintRow is an error signature's counts since the last flush.
type FingerprintRow struct {
	FP          int64
	Service     string
	Template    string
	Sev         int32
	First, Last int64 // unix nanos
	Count       int64
}

// ResourceInfo is the display form of a resource.
type ResourceInfo struct {
	Service       string
	Namespace     string
	Host          string
	ContainerID   string
	ContainerName string
}

// AttrMatch is an equality (or, with Neg, inequality) test on an attribute.
// A missing attribute matches Neg.
type AttrMatch struct {
	Key, Value string
	Neg        bool
}

// LogFilter selects log records (backend-neutral form of a parsed search).
type LogFilter struct {
	// Words must all appear in the body as full-text tokens/phrases
	// (case-insensitive); NotWords must not. Without Words, NotWords are
	// substring tests (* globs allowed), still case-insensitive for ASCII.
	Words, NotWords []string
	// Services and NotServices are service names; * globs match
	// ASCII case-insensitively.
	Services, NotServices []string
	MinSev, MaxSev        int32 // 0 = no bound
	TraceID, SpanID       []byte
	FP                    int64
	// ResourceIDs restricts to these resources when non-nil; an empty
	// non-nil slice matches nothing.
	ResourceIDs []int64
	Attrs       []AttrMatch
}

// LogSearch is a page request for SearchLogs.
type LogSearch struct {
	Filter   LogFilter
	From, To time.Time
	Limit    int
	Cursor   string // from a previous LogPage.Next
}

// LogPage is a page of log records, newest first.
type LogPage struct {
	Logs []LogRow
	Next string // cursor for the next (older) page, "" when done
}

// TraceQuery selects trace summaries.
type TraceQuery struct {
	Service     string // any span in this service
	RootService string
	Name        string // root span name; * globs (ASCII case-insensitive)
	MinDuration time.Duration
	ErrorsOnly  bool
	From, To    time.Time // trace start
	Limit       int
	// SortByDuration returns the slowest traces first instead of the newest.
	SortByDuration bool
}

// SpanQuery selects spans of one service and kind.
type SpanQuery struct {
	Service  string
	Kind     int32
	From, To time.Time
	Keys     []string // SpanAttrCounts: attributes to group by
	AttrKey  string   // SlowestSpans: attribute returned as SlowSpan.Attr
	Limit    int      // SlowestSpans
}

// SlowSpan is a span from SlowestSpans.
type SlowSpan struct {
	TraceID    []byte
	Name       string
	Start, Dur int64
	Attr       string // value of SpanQuery.AttrKey, "" if absent
	// Linked is true when the trace also has spans of another service.
	Linked bool
}

// SeriesFilter selects metric series.
type SeriesFilter struct {
	Names     []string // required: series with any of these names
	Service   string   // "" = any
	SeenSince int64    // unix nanos; series last seen before are skipped (0 = no bound)
}

// SeriesInfo is a stored metric series.
type SeriesInfo struct {
	ID          int64
	Name        string
	Type        int
	Temporality int
	Monotonic   bool
	Unit        string
	ResourceID  int64
	Service     string
	Labels      map[string]string // never nil
}

// MetricFamily is a metric name with its type and unit.
type MetricFamily struct {
	Name      string
	Type      int
	Unit      string
	Monotonic bool     // MetricCatalog only
	Services  []string // MetricNames only
}

// PointQuery selects raw points or histogram points.
type PointQuery struct {
	SeriesIDs []int64
	From, To  int64 // unix ms
	// Ordered delivers each series' rows in ascending ts order within each
	// storage partition, partitions newest first.
	Ordered bool
}

// REDQuery selects RED or edge rollup rows.
type REDQuery struct {
	Table      REDTable
	Resolution Resolution
	From, To   int64 // unix seconds
	// A and B, when non-nil, are equality conditions on the first (service
	// / parent) and second (operation / child) key.
	A, B *string
	// WithSketch fills REDRow.Sketch (otherwise nil).
	WithSketch bool
	// Ordered delivers rows in ascending ts order within each storage
	// partition, partitions newest first.
	Ordered bool
}

// REDRow is one RED or edge rollup row.
type REDRow struct {
	TS            int64 // unix seconds
	A, B          string
	Calls, Errors uint64
	DurSum        float64
	Sketch        []byte // encoded sketch.Sketch (sketch.Decode)
}

// MetricRollupQuery selects metric rollup rows.
type MetricRollupQuery struct {
	Resolution Resolution
	SeriesIDs  []int64
	AllSeries  bool  // ignore SeriesIDs: every series
	From, To   int64 // unix seconds
	// Ordered delivers rows in ascending ts order within each storage
	// partition, partitions newest first.
	Ordered bool
}

// MetricRollupRow is one metric rollup row.
type MetricRollupRow struct {
	SeriesID, TS        int64
	Min, Max, Sum, Last float64
	Count               int64
}

// ErrorCountQuery selects error signature count rows.
type ErrorCountQuery struct {
	Resolution Resolution
	From, To   int64  // unix seconds
	Service    string // "" = any
	// Totals aggregates per (service, signature) within each storage
	// partition: Sev max, Count sum, TS min and LastTS max. Callers merge
	// rows of the same key.
	Totals bool
}

// ErrorCountRow is one error signature count row (or total).
type ErrorCountRow struct {
	TS, LastTS int64 // unix seconds (equal unless Totals)
	Service    string
	FP         int64
	Sev        int32
	Count      int64
}

// EventQuery selects events.
type EventQuery struct {
	From, To time.Time // inclusive
	Service  string    // "" = any
	Limit    int
}
