package promapi

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// promName maps a stored (OpenTelemetry) metric name to a Prometheus one:
// every character outside [a-zA-Z0-9_:] becomes "_" and a leading digit
// gets a "_" prefix. http.server.duration -> http_server_duration.
func promName(s string) string { return sanitize(s, true) }

// promLabel maps an attribute key to a Prometheus label name the same way
// (":" is not allowed in label names). http.method -> http_method.
func promLabel(s string) string { return sanitize(s, false) }

func sanitize(s string, colon bool) string {
	if s == "" {
		return "_"
	}
	b := []byte(s)
	changed := false
	for i, c := range b {
		ok := c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || (colon && c == ':')
		if !ok {
			b[i] = '_'
			changed = true
		}
	}
	if b[0] >= '0' && b[0] <= '9' {
		return "_" + string(b)
	}
	if !changed {
		return s
	}
	return string(b)
}

// entryKind says where an exposed metric name's data comes from.
type entryKind int

const (
	kindPlain      entryKind = iota // gauge or sum: points + rollups
	kindHistBucket                  // <hist>_bucket{le}
	kindHistSum                     // <hist>_sum
	kindHistCount                   // <hist>_count
	kindRED                         // synthetic, from service_red / service_edges
)

// entry is one exposed Prometheus metric name.
type entry struct {
	prom string
	// otel lists the stored names mapping to prom (several when sanitizing
	// collides, e.g. "a.b" and "a_b").
	otel []string
	kind entryKind
	// metadata
	family string // metric family for /metadata (histograms: the base name)
	typ    string // counter, gauge, histogram, summary
	unit   string
	help   string
	// rollupOnly: log-based metrics have no raw points.
	rollupOnly bool
	// RED entries
	red      *redFamily
	redField string // calls, errors, quantile, sum, count, bucket
}

// matchesName reports whether every __name__ matcher accepts the entry's
// Prometheus name, or (for stored metrics) one of its original names, so
// {"http.server.duration"} works as well as http_server_duration.
func (e *entry) matchesName(ms []*matcher) bool {
	ok := func(name string) bool {
		for _, m := range ms {
			if m.name == nameLabel && !m.matches(name) {
				return false
			}
		}
		return true
	}
	if ok(e.prom) {
		return true
	}
	if e.kind != kindPlain {
		return false
	}
	for _, o := range e.otel {
		if ok(o) {
			return true
		}
	}
	return false
}

// redFamily is a synthetic metric family over a RED rollup table.
type redFamily struct {
	table, colA, colB string // service_red: service, operation
	prefix            string // nex_ or nex_edge_
	help              string
}

var (
	redService = &redFamily{table: "service_red", colA: "service", colB: "operation", prefix: "nex_", help: "requests handled by a service operation (from SERVER/CONSUMER spans)"}
	redEdge    = &redFamily{table: "service_edges", colA: "parent", colB: "child", prefix: "nex_edge_", help: "calls from one service to another (from CLIENT spans)"}
)

// redBuckets are the latency bucket bounds (seconds) of the synthetic
// *_request_duration_seconds_bucket series, computed from the stored sketches.
var redBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// redQuantiles are the quantile label values of *_request_duration_seconds.
var redQuantiles = []float64{0.5, 0.95, 0.99}

func redEntries() []*entry {
	var out []*entry
	for _, f := range []*redFamily{redService, redEdge} {
		d := f.prefix + "request_duration_seconds"
		out = append(out,
			&entry{prom: f.prefix + "requests_total", kind: kindRED, red: f, redField: "calls", family: f.prefix + "requests_total", typ: "counter", help: "Total " + f.help + "."},
			&entry{prom: f.prefix + "errors_total", kind: kindRED, red: f, redField: "errors", family: f.prefix + "errors_total", typ: "counter", help: "Failed " + f.help + "."},
			&entry{prom: d, kind: kindRED, red: f, redField: "quantile", family: d, typ: "histogram", unit: "seconds", help: "Latency of " + f.help + "; quantile series are per minute (or hour) of data."},
			&entry{prom: d + "_sum", kind: kindRED, red: f, redField: "sum", family: d, typ: "histogram", unit: "seconds"},
			&entry{prom: d + "_count", kind: kindRED, red: f, redField: "count", family: d, typ: "histogram", unit: "seconds"},
			&entry{prom: d + "_bucket", kind: kindRED, red: f, redField: "bucket", family: d, typ: "histogram", unit: "seconds"},
		)
	}
	return out
}

// catalog is the set of exposed names, rebuilt from metric_series at most
// every catalogTTL.
type catalog struct {
	mu      sync.Mutex
	built   time.Time
	entries []*entry
	byProm  map[string]*entry
}

const catalogTTL = 30 * time.Second

func (c *catalog) get(ctx context.Context, s *store.Store, now time.Time) ([]*entry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries != nil && now.Sub(c.built) < catalogTTL {
		return c.entries, nil
	}
	rs, err := s.Meta.QueryContext(ctx, "SELECT name, type, max(monotonic), max(unit) FROM metric_series GROUP BY name, type ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	byProm := map[string]*entry{}
	add := func(e *entry, otel string) {
		if cur, ok := byProm[e.prom]; ok {
			if cur.kind == e.kind {
				cur.otel = append(cur.otel, otel)
			}
			return // first kind wins on a cross-kind collision
		}
		e.otel = []string{otel}
		byProm[e.prom] = e
	}
	for rs.Next() {
		var name, unit string
		var typ int
		var mono bool
		if err := rs.Scan(&name, &typ, &mono, &unit); err != nil {
			return nil, err
		}
		p := promName(name)
		rollupOnly := strings.HasPrefix(name, "log.")
		switch typ {
		case store.MetricHistogram:
			add(&entry{prom: p + "_bucket", kind: kindHistBucket, family: p, typ: "histogram", unit: unit}, name)
			add(&entry{prom: p + "_sum", kind: kindHistSum, family: p, typ: "histogram", unit: unit}, name)
			add(&entry{prom: p + "_count", kind: kindHistCount, family: p, typ: "histogram", unit: unit}, name)
		case store.MetricSum:
			t := "gauge"
			if mono {
				t = "counter"
			}
			add(&entry{prom: p, kind: kindPlain, family: p, typ: t, unit: unit, rollupOnly: rollupOnly}, name)
		default:
			add(&entry{prom: p, kind: kindPlain, family: p, typ: "gauge", unit: unit, rollupOnly: rollupOnly}, name)
		}
	}
	if err := rs.Err(); err != nil {
		return nil, err
	}
	// Synthetic RED names take precedence over a stored metric that happens
	// to sanitize to the same name.
	for _, e := range redEntries() {
		byProm[e.prom] = e
	}
	entries := make([]*entry, 0, len(byProm))
	for _, e := range byProm {
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].prom < entries[j].prom })
	c.entries, c.byProm, c.built = entries, byProm, now
	return entries, nil
}
