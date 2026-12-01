// Package spool is the agent's on-disk buffer for batches that could not be
// delivered. Each batch is one zstd-compressed file named
// <sequence>-<kind>-<items>.spl, written atomically (temp file + rename), so a
// crash never leaves a half-written batch visible. When the total size exceeds
// the cap, the oldest batches are deleted and counted as dropped.
package spool

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/klauspost/compress/zstd"
)

const ext = ".spl"

// Entry describes one spooled batch.
type Entry struct {
	Seq   uint64
	Kind  uint8
	Items int
	Size  int64 // compressed bytes on disk
}

func (e Entry) name() string { return fmt.Sprintf("%020d-%d-%d%s", e.Seq, e.Kind, e.Items, ext) }

// Spool is safe for concurrent use.
type Spool struct {
	dir string
	max int64

	mu      sync.Mutex
	entries []Entry // ascending Seq
	total   int64
	nextSeq uint64

	droppedBatches atomic.Int64
	droppedItems   atomic.Int64

	enc *zstd.Encoder
	dec *zstd.Decoder
}

// Open loads (or creates) a spool in dir capped at maxBytes.
func Open(dir string, maxBytes int64) (*Spool, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(512<<20))
	if err != nil {
		return nil, err
	}
	s := &Spool{dir: dir, max: maxBytes, enc: enc, dec: dec, nextSeq: 1}

	des, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, de := range des {
		name := de.Name()
		if strings.HasSuffix(name, ".tmp") {
			_ = os.Remove(filepath.Join(dir, name)) // interrupted write
			continue
		}
		var e Entry
		if n, _ := fmt.Sscanf(name, "%020d-%d-%d"+ext, &e.Seq, &e.Kind, &e.Items); n != 3 {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		e.Size = info.Size()
		s.entries = append(s.entries, e)
		s.total += e.Size
	}
	sort.Slice(s.entries, func(i, j int) bool { return s.entries[i].Seq < s.entries[j].Seq })
	if n := len(s.entries); n > 0 {
		s.nextSeq = s.entries[n-1].Seq + 1
	}
	s.mu.Lock()
	s.enforceCapLocked()
	s.mu.Unlock()
	return s, nil
}

// Put stores a batch. kind and items are opaque to the spool.
func (s *Spool) Put(kind uint8, items int, payload []byte) error {
	data := s.compress(payload)

	s.mu.Lock()
	e := Entry{Seq: s.nextSeq, Kind: kind, Items: items, Size: int64(len(data))}
	s.nextSeq++
	s.mu.Unlock()

	final := filepath.Join(s.dir, e.name())
	tmp := final + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("spool write: %w", err)
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("spool rename: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// Keep entries sorted even if a concurrent Put with a lower Seq finishes later.
	i := sort.Search(len(s.entries), func(i int) bool { return s.entries[i].Seq > e.Seq })
	s.entries = append(s.entries, Entry{})
	copy(s.entries[i+1:], s.entries[i:])
	s.entries[i] = e
	s.total += e.Size
	s.enforceCapLocked()
	return nil
}

// enforceCapLocked drops the oldest batches until the spool fits. The newest
// batch is always kept, even if it alone exceeds the cap.
func (s *Spool) enforceCapLocked() {
	for s.total > s.max && len(s.entries) > 1 {
		old := s.entries[0]
		s.entries = s.entries[1:]
		s.total -= old.Size
		_ = os.Remove(filepath.Join(s.dir, old.name()))
		s.droppedBatches.Add(1)
		s.droppedItems.Add(int64(old.Items))
	}
}

// ErrEmpty is returned by Oldest when nothing is spooled.
var ErrEmpty = errors.New("spool empty")

// Oldest returns the oldest batch and its decompressed payload. Unreadable
// batches are discarded (and counted as dropped) and the next one is tried.
func (s *Spool) Oldest() (Entry, []byte, error) {
	for {
		s.mu.Lock()
		if len(s.entries) == 0 {
			s.mu.Unlock()
			return Entry{}, nil, ErrEmpty
		}
		e := s.entries[0]
		s.mu.Unlock()

		data, err := os.ReadFile(filepath.Join(s.dir, e.name()))
		if err == nil {
			var payload []byte
			payload, err = s.decompress(data)
			if err == nil {
				return e, payload, nil
			}
		}
		if errors.Is(err, os.ErrNotExist) {
			// Already removed by the cap; just forget it.
			s.forget(e.Seq)
			continue
		}
		s.Remove(e.Seq)
		s.droppedBatches.Add(1)
		s.droppedItems.Add(int64(e.Items))
	}
}

// Remove deletes a batch after successful delivery.
func (s *Spool) Remove(seq uint64) {
	if e, ok := s.forget(seq); ok {
		_ = os.Remove(filepath.Join(s.dir, e.name()))
	}
}

func (s *Spool) forget(seq uint64) (Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range s.entries {
		if e.Seq == seq {
			s.entries = append(s.entries[:i], s.entries[i+1:]...)
			s.total -= e.Size
			return e, true
		}
	}
	return Entry{}, false
}

// Stats is a snapshot of spool state.
type Stats struct {
	Batches        int   `json:"batches"`
	Bytes          int64 `json:"bytes"`
	MaxBytes       int64 `json:"max_bytes"`
	DroppedBatches int64 `json:"dropped_batches"`
	DroppedItems   int64 `json:"dropped_items"`
}

// Stats returns current counters.
func (s *Spool) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Stats{
		Batches: len(s.entries), Bytes: s.total, MaxBytes: s.max,
		DroppedBatches: s.droppedBatches.Load(), DroppedItems: s.droppedItems.Load(),
	}
}

// Len reports the number of spooled batches.
func (s *Spool) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

var codecMu sync.Mutex // zstd EncodeAll/DecodeAll are safe concurrently, but keep memory bounded

func (s *Spool) compress(b []byte) []byte {
	codecMu.Lock()
	defer codecMu.Unlock()
	return s.enc.EncodeAll(b, make([]byte, 0, len(b)/4))
}

func (s *Spool) decompress(b []byte) ([]byte, error) {
	codecMu.Lock()
	defer codecMu.Unlock()
	return s.dec.DecodeAll(b, nil)
}
