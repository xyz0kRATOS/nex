package sqlite

import (
	"container/list"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Granularity is how much time one partition file covers.
type Granularity int

// Granularities.
const (
	Daily Granularity = iota
	Monthly
)

func (g Granularity) layout() string {
	if g == Monthly {
		return "200601"
	}
	return "20060102"
}

// Key identifies a partition: the UTC start of its period.
type Key time.Time

// Start returns the period start.
func (k Key) Start() time.Time { return time.Time(k) }

// Partitions manages the time-partitioned files of one kind. Open handles are
// cached with an LRU bound so a long query range can't exhaust file handles
// or memory.
type Partitions struct {
	dir     string
	prefix  string
	gran    Granularity
	schema  []string
	maxOpen int

	mu    sync.Mutex
	open  map[Key]*list.Element // value: *part
	lru   *list.List
	known map[Key]bool // files present on disk
}

type part struct {
	key  Key
	db   *sql.DB
	refs int
}

func newPartitions(dir, prefix string, gran Granularity, schema []string, maxOpen int) (*Partitions, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	p := &Partitions{
		dir: dir, prefix: prefix, gran: gran, schema: schema, maxOpen: maxOpen,
		open: map[Key]*list.Element{}, lru: list.New(), known: map[Key]bool{},
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix+"-") || !strings.HasSuffix(name, ".db") {
			continue
		}
		stamp := strings.TrimSuffix(strings.TrimPrefix(name, prefix+"-"), ".db")
		t, err := time.ParseInLocation(gran.layout(), stamp, time.UTC)
		if err != nil {
			continue
		}
		p.known[Key(t)] = true
	}
	return p, nil
}

// KeyFor returns the partition containing t.
func (p *Partitions) KeyFor(t time.Time) Key {
	t = t.UTC()
	if p.gran == Monthly {
		return Key(time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC))
	}
	return Key(time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC))
}

// End returns the exclusive end of the partition's period.
func (p *Partitions) End(k Key) time.Time {
	if p.gran == Monthly {
		return k.Start().AddDate(0, 1, 0)
	}
	return k.Start().AddDate(0, 0, 1)
}

func (p *Partitions) path(k Key) string {
	return filepath.Join(p.dir, fmt.Sprintf("%s-%s.db", p.prefix, k.Start().Format(p.gran.layout())))
}

// Handle is a reference-counted partition database. Release it when done.
type Handle struct {
	DB  *sql.DB
	Key Key
	p   *Partitions
	el  *list.Element
}

// Release returns the handle to the cache.
func (h *Handle) Release() {
	h.p.mu.Lock()
	defer h.p.mu.Unlock()
	h.el.Value.(*part).refs--
	h.p.evictLocked()
}

// Acquire opens (creating if create is true) the partition for k. It returns
// (nil, nil) if the partition does not exist and create is false.
func (p *Partitions) Acquire(ctx context.Context, k Key, create bool) (*Handle, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if el, ok := p.open[k]; ok {
		p.lru.MoveToFront(el)
		el.Value.(*part).refs++
		return &Handle{DB: el.Value.(*part).db, Key: k, p: p, el: el}, nil
	}
	if !p.known[k] && !create {
		return nil, nil
	}
	db, err := openDB(p.path(k), 4)
	if err != nil {
		return nil, err
	}
	if err := migrate(ctx, db, p.schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("%s: %w", p.path(k), err)
	}
	p.known[k] = true
	el := p.lru.PushFront(&part{key: k, db: db, refs: 1})
	p.open[k] = el
	p.evictLocked()
	return &Handle{DB: db, Key: k, p: p, el: el}, nil
}

// evictLocked closes least-recently-used idle partitions beyond maxOpen.
func (p *Partitions) evictLocked() {
	for el := p.lru.Back(); el != nil && p.lru.Len() > p.maxOpen; {
		prev := el.Prev()
		if pt := el.Value.(*part); pt.refs == 0 {
			_ = pt.db.Close()
			delete(p.open, pt.key)
			p.lru.Remove(el)
		}
		el = prev
	}
}

// Keys returns existing partitions overlapping [from, to), newest first.
func (p *Partitions) Keys(from, to time.Time) []Key {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []Key
	for k := range p.known {
		if k.Start().Before(to) && p.End(k).After(from) {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start().After(out[j].Start()) })
	return out
}

// All returns every known partition, oldest first.
func (p *Partitions) All() []Key {
	keys := p.Keys(time.Time{}, time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC))
	sort.Slice(keys, func(i, j int) bool { return keys[i].Start().Before(keys[j].Start()) })
	return keys
}

// Drop deletes partitions whose whole period ended before cutoff. Partitions
// in use are skipped and retried on the next call.
func (p *Partitions) Drop(cutoff time.Time) ([]Key, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var dropped []Key
	var errs []error
	for k := range p.known {
		if !p.End(k).Before(cutoff) && !p.End(k).Equal(cutoff) {
			continue
		}
		if el, ok := p.open[k]; ok {
			pt := el.Value.(*part)
			if pt.refs > 0 {
				continue
			}
			_ = pt.db.Close()
			delete(p.open, k)
			p.lru.Remove(el)
		}
		base := p.path(k)
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := os.Remove(base + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		delete(p.known, k)
		dropped = append(dropped, k)
	}
	return dropped, errors.Join(errs...)
}

// Size returns the bytes used on disk by all partitions.
func (p *Partitions) Size() int64 {
	var n int64
	entries, _ := os.ReadDir(p.dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil {
			n += info.Size()
		}
	}
	return n
}

// Close closes all open handles.
func (p *Partitions) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var errs []error
	for k, el := range p.open {
		errs = append(errs, el.Value.(*part).db.Close())
		delete(p.open, k)
	}
	p.lru.Init()
	return errors.Join(errs...)
}
