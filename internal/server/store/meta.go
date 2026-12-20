package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
)

// Resource is a deduplicated telemetry source (service instance, container, host).
type Resource struct {
	Service       string
	Namespace     string
	Host          string
	ContainerID   string
	ContainerName string
	Attrs         map[string]string
}

// FNV-1a, 64-bit (inlined: hash/fnv's interface and []byte conversions
// allocate on every call, and this runs for every metric point).
const (
	fnvOffset = 14695981039346656037
	fnvPrime  = 1099511628211
)

func fnvString(h uint64, s string) uint64 {
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime
	}
	return h
}

func fnvByte(h uint64, b byte) uint64 { return (h ^ uint64(b)) * fnvPrime }

func fnvAttr(h uint64, k, v string) uint64 {
	h = fnvByte(h, 0)
	h = fnvString(h, k)
	h = fnvByte(h, 1)
	return fnvString(h, v)
}

func fnvBytes(h uint64, b []byte) uint64 {
	for _, c := range b {
		h = fnvByte(h, c)
	}
	return h
}

// HashAttrs returns a stable 63-bit hash of a name plus sorted attributes.
func HashAttrs(name string, attrs map[string]string) int64 {
	return hashWith(name, attrs, "", nil)
}

// hashWith is HashAttrs(name, attrs plus extraKey=extraVal) without copying
// attrs. extraKey "" means no extra attribute; if attrs already has
// extraKey, the extra value wins (as a map copy would).
func hashWith(name string, attrs map[string]string, extraKey string, extraVal []byte) int64 {
	var buf [24]string
	keys := buf[:0]
	for k := range attrs {
		if extraKey == "" || k != extraKey {
			keys = append(keys, k)
		}
	}
	if extraKey != "" {
		keys = append(keys, extraKey)
	}
	slices.Sort(keys)
	h := fnvString(fnvOffset, name)
	for _, k := range keys {
		if extraKey != "" && k == extraKey {
			h = fnvBytes(fnvByte(fnvString(fnvByte(h, 0), k), 1), extraVal)
			continue
		}
		h = fnvAttr(h, k, attrs[k])
	}
	return int64(h >> 1)
}

// ResourceID returns the id for r, creating the row on first sight. It
// returns ErrCardinality when r is new and the resource cap is reached.
func (s *Store) ResourceID(ctx context.Context, r Resource) (int64, error) {
	return s.resourceID(ctx, r, false)
}

// OverflowAttr marks the resource and metric series that absorb data past a
// cardinality cap (the OpenTelemetry convention, Prometheus-style name).
const OverflowAttr = "otel_metric_overflow"

// OverflowResourceID returns the overflow resource for a service, used when
// ResourceID hits the cap. Overflow resources have their own small budget;
// past it everything shares one global overflow resource.
func (s *Store) OverflowResourceID(ctx context.Context, service string) (int64, error) {
	id, err := s.resourceID(ctx, Resource{Service: service, Attrs: map[string]string{"service.name": service, OverflowAttr: "true"}}, true)
	if errors.Is(err, ErrCardinality) {
		id, err = s.resourceID(ctx, Resource{Service: service, Attrs: map[string]string{OverflowAttr: "true"}}, true)
	}
	return id, err
}

func (s *Store) resourceID(ctx context.Context, r Resource, overflow bool) (int64, error) {
	fp := HashAttrs("", r.Attrs)
	now := nowNanos()
	mode := modeNormal
	if overflow {
		mode = modeOverflow
		if _, ok := r.Attrs["service.name"]; !ok {
			mode = modeForce // the single global overflow resource
		}
	}
	return s.resources.get(ctx, fp, "", mode, now, func(tx *sql.Tx) error {
		attrs, _ := json.Marshal(r.Attrs)
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO resources
			(fp, service, namespace, host, container_id, container_name, attrs, first_seen, last_seen)
			VALUES (?,?,?,?,?,?,?,?,?)`,
			fp, r.Service, r.Namespace, r.Host, r.ContainerID, r.ContainerName, string(attrs), now, now)
		return err
	})
}

// Metric types stored in metric_series.type.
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

// SeriesID returns the id for sr, creating the row on first sight. It
// returns ErrCardinality when sr is new and a series cap is reached.
func (s *Store) SeriesID(ctx context.Context, sr Series) (int64, error) {
	return s.seriesID(ctx, sr, modeNormal)
}

// OverflowSeriesID returns the overflow series for sr's metric and resource
// (labels replaced by otel_metric_overflow="true"), used when SeriesID hits
// a cap. Overflow series have their own budget; past it this returns
// ErrCardinality and the point should be dropped.
func (s *Store) OverflowSeriesID(ctx context.Context, sr Series) (int64, error) {
	sr.Labels = map[string]string{OverflowAttr: "true"}
	return s.seriesID(ctx, sr, modeOverflow)
}

func (s *Store) seriesID(ctx context.Context, sr Series, mode cacheMode) (int64, error) {
	var nb [20]byte
	h := hashWith(sr.Name, sr.Labels, "\x00resource", strconv.AppendInt(nb[:0], sr.ResourceID, 10))
	now := nowNanos()
	return s.series.get(ctx, h, sr.Name, mode, now, func(tx *sql.Tx) error {
		labels, _ := json.Marshal(sr.Labels)
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO metric_series
			(hash, name, type, temporality, monotonic, unit, resource_id, service, labels, first_seen, last_seen)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			h, sr.Name, sr.Type, sr.Temporality, sr.Monotonic, sr.Unit, sr.ResourceID, sr.Service, string(labels), now, now)
		return err
	})
}
