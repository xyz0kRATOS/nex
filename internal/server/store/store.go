package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Store owns every database file under the data directory.
type Store struct {
	dir  string
	Meta *sql.DB

	Logs    *Partitions
	Spans   *Partitions
	Metrics *Partitions
	Roll1m  *Partitions
	Roll1h  *Partitions

	resources *idCache
	series    *idCache
	svcMu     sync.Mutex
	services  map[string]serviceSeen
}

type serviceSeen struct {
	namespace string
	first     int64
	last      int64
	dirty     bool
}

// Open opens (creating and migrating as needed) the store in dir.
func Open(ctx context.Context, dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	meta, err := openDB(filepath.Join(dir, "meta.db"), 4)
	if err != nil {
		return nil, err
	}
	if err := migrate(ctx, meta, metaSchema); err != nil {
		_ = meta.Close()
		return nil, fmt.Errorf("meta.db: %w", err)
	}
	s := &Store{dir: dir, Meta: meta, services: map[string]serviceSeen{}}
	mk := func(sub string, g Granularity, schema []string, maxOpen int) *Partitions {
		if err != nil {
			return nil
		}
		var p *Partitions
		p, err = newPartitions(filepath.Join(dir, sub), sub, g, schema, maxOpen)
		return p
	}
	s.Logs = mk("logs", Daily, logsSchema, 4)
	s.Spans = mk("spans", Daily, spansSchema, 4)
	s.Metrics = mk("metrics", Daily, metricsSchema, 3)
	s.Roll1m = mk("rollup1m", Daily, rollupSchema, 4)
	s.Roll1h = mk("rollup1h", Monthly, rollupSchema, 2)
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	s.resources = newIDCache(meta, "resources")
	s.series = newIDCache(meta, "metric_series")
	if err := s.loadServices(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// Dir is the data directory.
func (s *Store) Dir() string { return s.dir }

// Close closes all files.
func (s *Store) Close() error {
	var errs []error
	for _, p := range []*Partitions{s.Logs, s.Spans, s.Metrics, s.Roll1m, s.Roll1h} {
		if p != nil {
			errs = append(errs, p.Close())
		}
	}
	errs = append(errs, s.Meta.Close())
	return errors.Join(errs...)
}

// Ping checks the meta database answers (readiness).
func (s *Store) Ping(ctx context.Context) error {
	var one int
	return s.Meta.QueryRowContext(ctx, "SELECT 1").Scan(&one)
}

// KV reads a value from the meta key/value table ("" if absent).
func (s *Store) KV(ctx context.Context, key string) (string, error) {
	var v string
	err := s.Meta.QueryRowContext(ctx, "SELECT value FROM kv WHERE key = ?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetKV writes a value to the meta key/value table.
func (s *Store) SetKV(ctx context.Context, key, value string) error {
	_, err := s.Meta.ExecContext(ctx, "INSERT INTO kv(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, value)
	return err
}

// ------------------------------------------------------------ id caches ---

// ErrCardinality is returned for a new resource or metric series when a
// cardinality cap (Limits) is reached.
var ErrCardinality = errors.New("cardinality limit reached")

// Limits caps the distinct active resources and metric series. A zero cap
// is unlimited. Entries unseen for ActiveWindow leave the cache (and stop
// counting) at the next FlushMeta.
type Limits struct {
	MaxResources       int
	MaxSeries          int
	MaxSeriesPerMetric int
	ActiveWindow       time.Duration
}

// SetLimits applies cardinality caps. Call before ingesting.
func (s *Store) SetLimits(l Limits) {
	s.resources.setLimits(l.MaxResources, 0, l.ActiveWindow)
	s.series.setLimits(l.MaxSeries, l.MaxSeriesPerMetric, l.ActiveWindow)
}

type cacheMode uint8

const (
	modeNormal   cacheMode = iota // subject to the caps
	modeOverflow                  // an overflow entry: own budget
	modeForce                     // always admitted (a single fixed entry)
)

// idCache maps a content hash to a row id, inserting on first sight. Rows are
// immutable apart from last_seen, which is flushed periodically.
//
// The cache is bounded: with caps set it holds at most limit + overflow
// budget entries, and entries idle for longer than idle are swept. A miss
// past a cap returns ErrCardinality before touching the database, so a
// cardinality flood costs a map lookup per item.
type idCache struct {
	db    *sql.DB
	table string
	mu    sync.Mutex
	ids   map[int64]*idEntry // hash -> entry
	seen  map[int64]int64    // id -> last seen (unix nanos), pending flush

	limit, perName, overflowLimit int
	idle                          time.Duration
	normal, overflow              int            // entry counts by kind
	names                         map[string]int // active normal entries per name
	rejected                      map[string]int64
	rejectedTotal                 int64
}

type idEntry struct {
	id, last int64
	name     string
	mode     cacheMode
}

func newIDCache(db *sql.DB, table string) *idCache {
	return &idCache{
		db: db, table: table, ids: map[int64]*idEntry{}, seen: map[int64]int64{},
		names: map[string]int{}, rejected: map[string]int64{},
	}
}

func (c *idCache) setLimits(limit, perName int, idle time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.limit, c.perName, c.idle = limit, perName, idle
	// Overflow entries (one per metric and resource, or per service) get a
	// tenth of the cap, at least 100.
	c.overflowLimit = 0
	if limit > 0 {
		c.overflowLimit = max(100, limit/10)
	}
}

// admitLocked reports whether a new entry may be added.
func (c *idCache) admitLocked(name string, mode cacheMode) bool {
	switch mode {
	case modeForce:
		return true
	case modeOverflow:
		return c.overflowLimit == 0 || c.overflow < c.overflowLimit
	}
	if c.limit > 0 && c.normal >= c.limit {
		return false
	}
	return c.perName <= 0 || c.names[name] < c.perName
}

// get returns the id for hash, calling insert (which must INSERT OR IGNORE the
// row) on a cache miss.
func (c *idCache) get(ctx context.Context, hash int64, name string, mode cacheMode, now int64, insert func(*sql.Tx) error) (int64, error) {
	c.mu.Lock()
	if e, ok := c.ids[hash]; ok {
		e.last = now
		c.seen[e.id] = now
		c.mu.Unlock()
		return e.id, nil
	}
	if !c.admitLocked(name, mode) {
		c.rejectedTotal++
		if _, ok := c.names[name]; ok || len(c.rejected) < 1000 {
			c.rejected[name]++
		}
		c.mu.Unlock()
		return 0, ErrCardinality
	}
	c.mu.Unlock()

	col := "fp"
	if c.table == "metric_series" {
		col = "hash"
	}
	var id int64
	err := c.db.QueryRowContext(ctx, "SELECT id FROM "+c.table+" WHERE "+col+" = ?", hash).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		tx, terr := c.db.BeginTx(ctx, nil)
		if terr != nil {
			return 0, terr
		}
		if terr = insert(tx); terr != nil {
			_ = tx.Rollback()
			return 0, terr
		}
		if terr = tx.QueryRowContext(ctx, "SELECT id FROM "+c.table+" WHERE "+col+" = ?", hash).Scan(&id); terr != nil {
			_ = tx.Rollback()
			return 0, terr
		}
		err = tx.Commit()
	}
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	if _, ok := c.ids[hash]; !ok { // a concurrent miss may have added it
		c.ids[hash] = &idEntry{id: id, last: now, name: name, mode: mode}
		if mode == modeNormal {
			c.normal++
			c.names[name]++
		} else {
			c.overflow++
		}
	}
	c.seen[id] = now
	c.mu.Unlock()
	return id, nil
}

// sweep forgets entries idle for longer than the active window.
func (c *idCache) sweep(now int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.idle <= 0 {
		return
	}
	cutoff := now - c.idle.Nanoseconds()
	for h, e := range c.ids {
		if e.last >= cutoff {
			continue
		}
		delete(c.ids, h)
		if e.mode != modeNormal {
			c.overflow--
			continue
		}
		c.normal--
		if c.names[e.name]--; c.names[e.name] <= 0 {
			delete(c.names, e.name)
			delete(c.rejected, e.name)
		}
	}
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

func (c *idCache) stats() CacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CacheStats{
		Active: c.normal, Limit: c.limit, PerNameLimit: c.perName, Overflow: c.overflow,
		OverflowLimit: c.overflowLimit, Rejected: c.rejectedTotal,
	}
}

// Cardinality reports active resources and series, and the top metric names
// by active series.
type Cardinality struct {
	Resources CacheStats  `json:"resources"`
	Series    CacheStats  `json:"series"`
	Top       []NameCount `json:"top"`
}

// Cardinality returns cache sizes and the top n metrics by active series.
func (s *Store) Cardinality(n int) Cardinality {
	out := Cardinality{Resources: s.resources.stats(), Series: s.series.stats()}
	c := s.series
	c.mu.Lock()
	top := make([]NameCount, 0, len(c.names))
	for name, cnt := range c.names {
		top = append(top, NameCount{Name: name, Series: cnt, Rejected: c.rejected[name]})
	}
	for name, r := range c.rejected {
		if _, ok := c.names[name]; !ok {
			top = append(top, NameCount{Name: name, Rejected: r})
		}
	}
	c.mu.Unlock()
	sort.Slice(top, func(i, j int) bool {
		if top[i].Series != top[j].Series {
			return top[i].Series > top[j].Series
		}
		if top[i].Rejected != top[j].Rejected {
			return top[i].Rejected > top[j].Rejected
		}
		return top[i].Name < top[j].Name
	})
	if n > 0 && len(top) > n {
		top = top[:n]
	}
	out.Top = top
	return out
}

// flushSeen writes pending last_seen updates.
func (c *idCache) flushSeen(ctx context.Context) error {
	c.mu.Lock()
	pending := c.seen
	c.seen = map[int64]int64{}
	c.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, "UPDATE "+c.table+" SET last_seen = max(last_seen, ?) WHERE id = ?")
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer stmt.Close()
	for id, ts := range pending {
		if _, err := stmt.ExecContext(ctx, ts, id); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// ------------------------------------------------------------- services ---

func (s *Store) loadServices(ctx context.Context) error {
	rows, err := s.Meta.QueryContext(ctx, "SELECT name, namespace, first_seen, last_seen FROM services")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var v serviceSeen
		if err := rows.Scan(&name, &v.namespace, &v.first, &v.last); err != nil {
			return err
		}
		s.services[name] = v
	}
	return rows.Err()
}

// TouchService records activity for a service (flushed by FlushMeta).
func (s *Store) TouchService(name, namespace string, ts int64) {
	if name == "" {
		return
	}
	s.svcMu.Lock()
	defer s.svcMu.Unlock()
	v, ok := s.services[name]
	if !ok {
		v = serviceSeen{namespace: namespace, first: ts}
	}
	if ts > v.last {
		v.last = ts
	}
	if ts < v.first {
		v.first = ts
	}
	if namespace != "" {
		v.namespace = namespace
	}
	v.dirty = true
	s.services[name] = v
}

// ServiceInfo is a known service and when it was seen.
type ServiceInfo struct {
	Name, Namespace string
	First, Last     int64 // unix nanos
}

// ServiceList returns all known services from memory (including ones not
// yet flushed to meta.db), sorted by name.
func (s *Store) ServiceList() []ServiceInfo {
	s.svcMu.Lock()
	defer s.svcMu.Unlock()
	out := make([]ServiceInfo, 0, len(s.services))
	for name, v := range s.services {
		out = append(out, ServiceInfo{Name: name, Namespace: v.namespace, First: v.first, Last: v.last})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// FlushMeta persists batched last-seen updates for services, resources and series.
func (s *Store) FlushMeta(ctx context.Context) error {
	s.svcMu.Lock()
	dirty := map[string]serviceSeen{}
	for k, v := range s.services {
		if v.dirty {
			dirty[k] = v
			v.dirty = false
			s.services[k] = v
		}
	}
	s.svcMu.Unlock()
	if len(dirty) > 0 {
		tx, err := s.Meta.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		for name, v := range dirty {
			if _, err := tx.ExecContext(ctx, `INSERT INTO services(name, namespace, first_seen, last_seen) VALUES(?,?,?,?)
				ON CONFLICT(name) DO UPDATE SET namespace = CASE WHEN excluded.namespace <> '' THEN excluded.namespace ELSE namespace END,
				first_seen = min(first_seen, excluded.first_seen), last_seen = max(last_seen, excluded.last_seen)`,
				name, v.namespace, v.first, v.last); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	err := errors.Join(s.resources.flushSeen(ctx), s.series.flushSeen(ctx))
	// Sweep after flushing so swept entries' last_seen is already persisted.
	now := nowNanos()
	s.resources.sweep(now)
	s.series.sweep(now)
	return err
}

// Usage reports bytes on disk per area.
func (s *Store) Usage() map[string]int64 {
	meta := int64(0)
	for _, suffix := range []string{"", "-wal"} {
		if info, err := os.Stat(filepath.Join(s.dir, "meta.db"+suffix)); err == nil {
			meta += info.Size()
		}
	}
	return map[string]int64{
		"meta": meta, "logs": s.Logs.Size(), "spans": s.Spans.Size(), "metrics": s.Metrics.Size(),
		"rollup_1m": s.Roll1m.Size(), "rollup_1h": s.Roll1h.Size(),
	}
}

func nowNanos() int64 { return time.Now().UnixNano() }
