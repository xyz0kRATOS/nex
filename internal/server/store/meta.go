package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"hash/fnv"
	"sort"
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

// HashAttrs returns a stable 63-bit hash of a name plus sorted attributes.
func HashAttrs(name string, attrs map[string]string) int64 {
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	for _, k := range keys {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{1})
		_, _ = h.Write([]byte(attrs[k]))
	}
	return int64(h.Sum64() >> 1)
}

// ResourceID returns the id for r, creating the row on first sight.
func (s *Store) ResourceID(ctx context.Context, r Resource) (int64, error) {
	fp := HashAttrs("", r.Attrs)
	now := nowNanos()
	return s.resources.get(ctx, fp, now, func(tx *sql.Tx) error {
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

// SeriesID returns the id for sr, creating the row on first sight.
func (s *Store) SeriesID(ctx context.Context, sr Series) (int64, error) {
	key := map[string]string{"\x00resource": itoa(sr.ResourceID)}
	for k, v := range sr.Labels {
		key[k] = v
	}
	h := HashAttrs(sr.Name, key)
	now := nowNanos()
	return s.series.get(ctx, h, now, func(tx *sql.Tx) error {
		labels, _ := json.Marshal(sr.Labels)
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO metric_series
			(hash, name, type, temporality, monotonic, unit, resource_id, service, labels, first_seen, last_seen)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			h, sr.Name, sr.Type, sr.Temporality, sr.Monotonic, sr.Unit, sr.ResourceID, sr.Service, string(labels), now, now)
		return err
	})
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
