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

// idCache maps a content hash to a row id, inserting on first sight. Rows are
// immutable apart from last_seen, which is flushed periodically.
type idCache struct {
	db    *sql.DB
	table string
	mu    sync.Mutex
	ids   map[int64]int64 // hash -> id
	seen  map[int64]int64 // id -> last seen (unix nanos), pending flush
}

func newIDCache(db *sql.DB, table string) *idCache {
	return &idCache{db: db, table: table, ids: map[int64]int64{}, seen: map[int64]int64{}}
}

// get returns the id for hash, calling insert (which must INSERT OR IGNORE the
// row) on a cache miss.
func (c *idCache) get(ctx context.Context, hash int64, now int64, insert func(*sql.Tx) error) (int64, error) {
	c.mu.Lock()
	if id, ok := c.ids[hash]; ok {
		c.seen[id] = now
		c.mu.Unlock()
		return id, nil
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
	c.ids[hash] = id
	c.seen[id] = now
	c.mu.Unlock()
	return id, nil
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
	return errors.Join(s.resources.flushSeen(ctx), s.series.flushSeen(ctx))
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
