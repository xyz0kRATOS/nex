// Package store defines nex-server's telemetry storage boundary: the row
// types written at ingest, the TelemetryStore interface every storage
// backend implements (see backend.go), and the Writer that serializes and
// coalesces writes.
//
// The only implementation today is embedded SQLite (store/sqlite). The
// interface is shaped by what ingest, the query engine, the Prometheus API
// and the background jobs need, in domain terms rather than SQL, so another
// backend (ClickHouse, see docs/storage-backends.md) can be added without
// touching them. store/storetest holds the conformance suite a backend must
// pass.
package store

import (
	"errors"
	"time"
)

// LogRow is one stored log record.
type LogRow struct {
	TS, Observed int64 // unix nanos
	ResourceID   int64
	Service      string
	Sev          int32
	SevText      string
	Body         string
	FP           int64 // error signature (warning+ only), 0 otherwise
	TraceID      []byte
	SpanID       []byte
	Attrs        string // JSON object, or ""
}

// SpanRow is one stored span.
type SpanRow struct {
	TraceID, SpanID, ParentSpanID []byte
	Service, Name                 string
	Kind                          int32
	Start, Dur                    int64 // unix nanos, nanos
	Status                        int32
	StatusMsg                     string
	HTTPStatus                    int32
	Peer                          string
	ResourceID                    int64
	Attrs, Events                 string // JSON object / array, or ""
}

// TraceRow is a per-batch trace summary merged into the stored trace
// summary (start = min, end = max, spans and errors added; a non-empty root
// replaces the root).
type TraceRow struct {
	TraceID     []byte
	Start, End  int64 // unix nanos
	RootService string
	RootName    string
	Spans       int
	Errors      int
}

// PointRow is a numeric metric sample (ts in unix milliseconds).
type PointRow struct {
	SeriesID int64
	TS       int64
	Value    float64
}

// HistRow is a histogram sample (ts in unix milliseconds).
type HistRow struct {
	SeriesID int64
	TS       int64
	Count    int64
	Sum      float64
	Bounds   string // JSON array
	Counts   string // JSON array
}

// EventRow is a lifecycle or deploy event.
type EventRow struct {
	TS         int64 // unix nanos
	Kind       string
	Service    string
	ResourceID int64
	Title      string
	Attrs      string // JSON object, or ""
}

// Batch is a unit of work for the writer.
type Batch struct {
	Logs   []LogRow
	Spans  []SpanRow
	Traces []TraceRow
	Points []PointRow
	Hists  []HistRow
	Events []EventRow
}

// Rows is the number of records in b (trace summaries are not counted).
func (b *Batch) Rows() int {
	return len(b.Logs) + len(b.Spans) + len(b.Points) + len(b.Hists) + len(b.Events)
}

func (b *Batch) empty() bool { return b.Rows() == 0 && len(b.Traces) == 0 }

func (b *Batch) append(o *Batch) {
	b.Logs = append(b.Logs, o.Logs...)
	b.Spans = append(b.Spans, o.Spans...)
	b.Traces = append(b.Traces, o.Traces...)
	b.Points = append(b.Points, o.Points...)
	b.Hists = append(b.Hists, o.Hists...)
	b.Events = append(b.Events, o.Events...)
}

// ErrBusy means the writer queue is full; the client should retry.
var ErrBusy = errors.New("storage busy")

// ErrCardinality is returned for a new resource or metric series when a
// cardinality cap (Limits) is reached.
var ErrCardinality = errors.New("cardinality limit reached")

// Resource is a deduplicated telemetry source (service instance, container, host).
type Resource struct {
	Service       string
	Namespace     string
	Host          string
	ContainerID   string
	ContainerName string
	Attrs         map[string]string
}

// OverflowAttr marks the resource and metric series that absorb data past a
// cardinality cap (the OpenTelemetry convention, Prometheus-style name).
const OverflowAttr = "otel_metric_overflow"

// Metric types stored with each series.
const (
	MetricGauge     = 1
	MetricSum       = 2
	MetricHistogram = 3
)

// Series identifies one metric time series.
type Series struct {
	Name        string
	Type        int
	Temporality int // OTLP AggregationTemporality (1 delta, 2 cumulative)
	Monotonic   bool
	Unit        string
	ResourceID  int64
	Service     string
	Labels      map[string]string
}

// Limits caps the distinct active resources and metric series. A zero cap
// is unlimited. Entries unseen for ActiveWindow leave the cache (and stop
// counting) at the next FlushMeta.
type Limits struct {
	MaxResources       int
	MaxSeries          int
	MaxSeriesPerMetric int
	ActiveWindow       time.Duration
}

// NameCount is the number of active series of one metric.
type NameCount struct {
	Name     string `json:"name"`
	Series   int    `json:"series"`
	Rejected int64  `json:"rejected"` // new series refused by a cap since start
}

// CacheStats describes one bounded id cache.
type CacheStats struct {
	Active        int   `json:"active"`
	Limit         int   `json:"limit"` // 0 = unlimited
	PerNameLimit  int   `json:"per_name_limit,omitempty"`
	Overflow      int   `json:"overflow"`
	OverflowLimit int   `json:"overflow_limit"`
	Rejected      int64 `json:"rejected"`
}

// Cardinality reports active resources and series, and the top metric names
// by active series.
type Cardinality struct {
	Resources CacheStats  `json:"resources"`
	Series    CacheStats  `json:"series"`
	Top       []NameCount `json:"top"`
}

// ServiceInfo is a known service and when it was seen.
type ServiceInfo struct {
	Name, Namespace string
	First, Last     int64 // unix nanos
}
