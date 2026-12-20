// Package sketch is a small mergeable quantile sketch for latencies, in the
// style of DDSketch: values fall into logarithmic buckets with a fixed
// relative accuracy (1%), so p50/p95/p99 computed from merged per-minute
// sketches are within 1% of the true value. Buckets are stored sparsely.
package sketch

import (
	"encoding/binary"
	"errors"
	"math"
	"sort"
)

// RelativeAccuracy of quantile estimates.
const RelativeAccuracy = 0.01

var (
	gamma    = (1 + RelativeAccuracy) / (1 - RelativeAccuracy)
	logGamma = math.Log(gamma)
)

// minValue: values below this (e.g. 0) are counted in the zero bucket.
const minValue = 1e-9

// Sketch accumulates non-negative values (e.g. milliseconds).
type Sketch struct {
	bins  map[int32]uint64
	zero  uint64
	count uint64
	sum   float64
	min   float64
	max   float64
}

// New returns an empty sketch.
func New() *Sketch { return &Sketch{bins: map[int32]uint64{}} }

func index(v float64) int32 { return int32(math.Ceil(math.Log(v) / logGamma)) }

func value(i int32) float64 { return 2 * math.Pow(gamma, float64(i)) / (gamma + 1) }

// Add records v (negative values are treated as zero).
func (s *Sketch) Add(v float64) { s.AddN(v, 1) }

// AddN records v n times.
func (s *Sketch) AddN(v float64, n uint64) {
	if n == 0 {
		return
	}
	if s.count == 0 || v < s.min {
		s.min = v
	}
	if s.count == 0 || v > s.max {
		s.max = v
	}
	s.count += n
	s.sum += v * float64(n)
	if v < minValue {
		s.zero += n
		return
	}
	s.bins[index(v)] += n
}

// Merge adds o into s.
func (s *Sketch) Merge(o *Sketch) {
	if o == nil || o.count == 0 {
		return
	}
	if s.count == 0 || o.min < s.min {
		s.min = o.min
	}
	if s.count == 0 || o.max > s.max {
		s.max = o.max
	}
	s.count += o.count
	s.sum += o.sum
	s.zero += o.zero
	for k, v := range o.bins {
		s.bins[k] += v
	}
}

// Count returns the number of values.
func (s *Sketch) Count() uint64 { return s.count }

// Sum returns the sum of values.
func (s *Sketch) Sum() float64 { return s.sum }

// Quantile returns the estimated q-quantile (0..1); 0 for an empty sketch.
func (s *Sketch) Quantile(q float64) float64 {
	if s.count == 0 {
		return 0
	}
	if q <= 0 {
		return s.min
	}
	if q >= 1 {
		return s.max
	}
	rank := uint64(q * float64(s.count-1))
	if rank < s.zero {
		return 0
	}
	keys := make([]int32, 0, len(s.bins))
	for k := range s.bins {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	seen := s.zero
	for _, k := range keys {
		seen += s.bins[k]
		if seen > rank {
			return math.Min(math.Max(value(k), s.min), s.max)
		}
	}
	return s.max
}

// MarshalBinary encodes the sketch compactly (varints, delta-encoded keys).
func (s *Sketch) MarshalBinary() ([]byte, error) {
	keys := make([]int32, 0, len(s.bins))
	for k := range s.bins {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	b := make([]byte, 0, 32+len(keys)*4)
	b = append(b, 1) // version
	b = binary.AppendUvarint(b, s.count)
	b = binary.AppendUvarint(b, s.zero)
	b = binary.LittleEndian.AppendUint64(b, math.Float64bits(s.sum))
	b = binary.LittleEndian.AppendUint64(b, math.Float64bits(s.min))
	b = binary.LittleEndian.AppendUint64(b, math.Float64bits(s.max))
	b = binary.AppendUvarint(b, uint64(len(keys)))
	prev := int32(0)
	for _, k := range keys {
		b = binary.AppendVarint(b, int64(k-prev))
		b = binary.AppendUvarint(b, s.bins[k])
		prev = k
	}
	return b, nil
}

var errCorrupt = errors.New("sketch: corrupt encoding")

// UnmarshalBinary decodes a sketch produced by MarshalBinary.
func (s *Sketch) UnmarshalBinary(b []byte) error {
	*s = Sketch{bins: map[int32]uint64{}}
	if len(b) == 0 {
		return nil
	}
	if b[0] != 1 {
		return errCorrupt
	}
	b = b[1:]
	uv := func() (uint64, bool) {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			return 0, false
		}
		b = b[n:]
		return v, true
	}
	f64 := func() (float64, bool) {
		if len(b) < 8 {
			return 0, false
		}
		v := math.Float64frombits(binary.LittleEndian.Uint64(b))
		b = b[8:]
		return v, true
	}
	var ok [7]bool
	s.count, ok[0] = uv()
	s.zero, ok[1] = uv()
	s.sum, ok[2] = f64()
	s.min, ok[3] = f64()
	s.max, ok[4] = f64()
	var n uint64
	n, ok[5] = uv()
	for _, o := range ok[:6] {
		if !o {
			return errCorrupt
		}
	}
	prev := int32(0)
	for range n {
		d, m := binary.Varint(b)
		if m <= 0 {
			return errCorrupt
		}
		b = b[m:]
		c, good := uv()
		if !good {
			return errCorrupt
		}
		prev += int32(d) //nolint:gosec // bucket indices are small
		s.bins[prev] = c
	}
	return nil
}

// Decode is a convenience for UnmarshalBinary that returns an empty sketch on error.
func Decode(b []byte) *Sketch {
	s := New()
	if err := s.UnmarshalBinary(b); err != nil {
		return New()
	}
	return s
}

// CountAtMost estimates how many values are <= v. Values are bucketed, so a
// value up to 2% above v may be counted (the same relative accuracy as
// Quantile). Used for latency SLOs: "requests faster than the threshold".
func (s *Sketch) CountAtMost(v float64) uint64 {
	if s.count == 0 || v < 0 {
		return 0
	}
	if v >= s.max {
		return s.count
	}
	n := s.zero
	if v < minValue {
		return n
	}
	limit := index(v)
	for k, c := range s.bins {
		if k <= limit {
			n += c
		}
	}
	return n
}
