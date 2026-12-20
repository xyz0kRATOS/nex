// Package logmetric turns log searches into metrics. A definition such as
// name "payment_declined", query `"payment declined"` counts matching
// records per minute, optionally one series per service, as the metric
// "log.payment_declined". Counting happens at ingest: each record is
// evaluated in memory against every definition (O(#definitions) per record,
// skipped entirely when none exist) and matches are added to the normal
// 1-minute metric rollups, so log metrics work anywhere metrics do.
//
// Only records ingested after a definition exists are counted.
package logmetric

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/query"
	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// MaxDefinitions bounds the per-record cost at ingest.
const MaxDefinitions = 100

// ErrNotFound is returned for unknown definitions.
var ErrNotFound = errors.New("not found")

// Definition is a stored log-based metric.
type Definition struct {
	ID             int64     `json:"id"`
	Name           string    `json:"name"`   // without the "log." prefix
	Metric         string    `json:"metric"` // full metric name, "log." + Name
	Query          string    `json:"query"`
	GroupByService bool      `json:"group_by_service"`
	Description    string    `json:"description,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

func (d *Definition) validate() (query.Filter, error) {
	d.Name = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(d.Name), query.LogMetricPrefix))
	if !nameRE.MatchString(d.Name) {
		return query.Filter{}, errors.New("name must be 1-63 lowercase letters, digits, '_', '.' or '-'")
	}
	if len(d.Query) > 4000 || len(d.Description) > 1000 {
		return query.Filter{}, errors.New("query or description too long")
	}
	f, err := query.Parse(d.Query)
	if err != nil {
		return f, fmt.Errorf("query: %w", err)
	}
	if f.Empty() {
		return f, errors.New("query must filter something (an empty search would count every record)")
	}
	d.Metric = query.LogMetricPrefix + d.Name
	return f, nil
}

// badInput marks errors caused by the request (HTTP 400): the API checks
// for a BadRequest() method.
type badInput struct{ error }

func (badInput) BadRequest() bool { return true }

func bad(err error) error {
	if err == nil {
		return nil
	}
	return badInput{err}
}

// Counter receives one count per matching record (the ingest aggregator).
type Counter interface {
	Point(series, tsMs int64, v float64)
}

// SeriesResolver maps a series to its id (the store's cached lookup).
type SeriesResolver interface {
	SeriesID(ctx context.Context, sr store.Series) (int64, error)
}

// Registry holds the definitions and the compiled matcher used at ingest.
type Registry struct {
	db      *sql.DB
	series  SeriesResolver
	counter Counter
	cur     atomic.Pointer[Set]
	mu      sync.Mutex // serialises writes and reloads
}

// NewRegistry returns a registry; call Load before ingest starts.
func NewRegistry(db *sql.DB, series SeriesResolver, counter Counter) *Registry {
	return &Registry{db: db, series: series, counter: counter}
}

// Set is an immutable compiled snapshot of the definitions.
type Set struct {
	r    *Registry
	defs []*compiled
}

type compiled struct {
	metric  string
	filter  query.Filter
	byGroup bool
	mu      sync.Mutex
	ids     map[string]int64 // service ("" when not grouped) -> series id
}

// Current returns the active set, or nil when no metric is defined (so the
// ingest path can skip all work with one atomic load).
func (r *Registry) Current() *Set {
	if r == nil {
		return nil
	}
	return r.cur.Load()
}

// Record is the part of a log record the matcher needs.
type Record struct {
	TS        int64 // unix nanos
	Service   string
	Host      string
	Container string
	Sev       int32
	Body      string
	TraceID   []byte
	SpanID    []byte
	FP        int64
	Attrs     string // JSON object, parsed only when a definition needs it
}

// Observe counts rec for every definition it matches.
func (s *Set) Observe(ctx context.Context, rec *Record) {
	var attrs map[string]string
	parsed := false
	for i := range s.defs {
		d := s.defs[i]
		if !d.filter.MatchesResource(rec.Host, rec.Container) {
			continue
		}
		if len(d.filter.Attrs) > 0 && !parsed {
			parsed = true
			if rec.Attrs != "" {
				_ = json.Unmarshal([]byte(rec.Attrs), &attrs)
			}
		}
		if !d.filter.Matches(rec.Service, rec.Sev, rec.Body, rec.TraceID, rec.SpanID, rec.FP, attrs) {
			continue
		}
		id, ok := s.seriesID(ctx, d, rec.Service)
		if ok {
			s.r.counter.Point(id, rec.TS/1e6, 1)
		}
	}
}

func (s *Set) seriesID(ctx context.Context, d *compiled, service string) (int64, bool) {
	key := ""
	if d.byGroup {
		key = service
	}
	d.mu.Lock()
	id, ok := d.ids[key]
	d.mu.Unlock()
	if ok {
		return id, true
	}
	// Delta-temporality monotonic sum: rate = count/second, sum = count per
	// bucket. There is no resource, so the service goes into the labels too:
	// series identity is name + resource + labels.
	labels := map[string]string{}
	if d.byGroup {
		labels["service"] = key
	}
	id, err := s.r.series.SeriesID(ctx, store.Series{
		Name: d.metric, Type: store.MetricSum, Temporality: 1, Monotonic: true, Service: key, Labels: labels,
	})
	if err != nil {
		return 0, false
	}
	d.mu.Lock()
	if len(d.ids) < 10_000 {
		d.ids[key] = id
	}
	d.mu.Unlock()
	return id, true
}

// Load reads all definitions and activates them.
func (r *Registry) Load(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.loadLocked(ctx)
}

func (r *Registry) loadLocked(ctx context.Context) error {
	defs, err := r.list(ctx)
	if err != nil {
		return err
	}
	if len(defs) == 0 {
		r.cur.Store(nil)
		return nil
	}
	set := &Set{r: r}
	for _, d := range defs {
		f, err := d.validate()
		if err != nil {
			continue // stored before a syntax change; skip rather than fail ingest
		}
		set.defs = append(set.defs, &compiled{metric: d.Metric, filter: f, byGroup: d.GroupByService, ids: map[string]int64{}})
	}
	if len(set.defs) == 0 {
		set = nil
	}
	r.cur.Store(set)
	return nil
}

// List returns every definition by name.
func (r *Registry) List(ctx context.Context) ([]Definition, error) { return r.list(ctx) }

func (r *Registry) list(ctx context.Context) ([]Definition, error) {
	rs, err := r.db.QueryContext(ctx, `SELECT id, name, query, group_by_service, description, created_at, updated_at FROM log_metrics ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []Definition{}
	for rs.Next() {
		var d Definition
		var c, u int64
		if err := rs.Scan(&d.ID, &d.Name, &d.Query, &d.GroupByService, &d.Description, &c, &u); err != nil {
			return nil, err
		}
		d.Metric = query.LogMetricPrefix + d.Name
		d.CreatedAt, d.UpdatedAt = time.Unix(0, c).UTC(), time.Unix(0, u).UTC()
		out = append(out, d)
	}
	return out, rs.Err()
}

func (r *Registry) get(ctx context.Context, id int64) (Definition, error) {
	all, err := r.list(ctx)
	if err != nil {
		return Definition{}, err
	}
	for _, d := range all {
		if d.ID == id {
			return d, nil
		}
	}
	return Definition{}, ErrNotFound
}

// Create stores and activates a definition.
func (r *Registry) Create(ctx context.Context, d Definition, by int64) (Definition, error) {
	if _, err := d.validate(); err != nil {
		return Definition{}, bad(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int
	if err := r.db.QueryRowContext(ctx, "SELECT count(*) FROM log_metrics").Scan(&n); err != nil {
		return Definition{}, err
	}
	if n >= MaxDefinitions {
		return Definition{}, bad(fmt.Errorf("at most %d log metrics", MaxDefinitions))
	}
	now := time.Now().UnixNano()
	res, err := r.db.ExecContext(ctx, `INSERT INTO log_metrics (name, query, group_by_service, description, created_by, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?)`, d.Name, d.Query, d.GroupByService, d.Description, by, now, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Definition{}, bad(fmt.Errorf("a log metric named %q exists", d.Name))
		}
		return Definition{}, err
	}
	id, _ := res.LastInsertId()
	if err := r.loadLocked(ctx); err != nil {
		return Definition{}, err
	}
	return r.get(ctx, id)
}

// Update changes a definition's query, grouping and description (the name
// is fixed: it identifies the stored series).
func (r *Registry) Update(ctx context.Context, d Definition) (Definition, error) {
	old, err := r.get(ctx, d.ID)
	if err != nil {
		return Definition{}, err
	}
	d.Name = old.Name
	if _, err := d.validate(); err != nil {
		return Definition{}, bad(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.db.ExecContext(ctx, `UPDATE log_metrics SET query = ?, group_by_service = ?, description = ?, updated_at = ? WHERE id = ?`,
		d.Query, d.GroupByService, d.Description, time.Now().UnixNano(), d.ID); err != nil {
		return Definition{}, err
	}
	if err := r.loadLocked(ctx); err != nil {
		return Definition{}, err
	}
	return r.get(ctx, d.ID)
}

// Delete removes a definition. Data already counted stays until retention.
func (r *Registry) Delete(ctx context.Context, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	res, err := r.db.ExecContext(ctx, "DELETE FROM log_metrics WHERE id = ?", id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return r.loadLocked(ctx)
}
