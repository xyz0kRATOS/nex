package sketch

import (
	"math"
	"math/rand/v2"
	"sort"
	"testing"
)

func TestQuantileAccuracy(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	vals := make([]float64, 100000)
	s := New()
	for i := range vals {
		v := math.Exp(r.NormFloat64()*1.2 + 3) // log-normal latencies around 20ms
		vals[i] = v
		s.Add(v)
	}
	sort.Float64s(vals)
	for _, q := range []float64{0.5, 0.9, 0.95, 0.99} {
		exact := vals[int(q*float64(len(vals)-1))]
		got := s.Quantile(q)
		if rel := math.Abs(got-exact) / exact; rel > RelativeAccuracy*1.01 {
			t.Errorf("q%.2f: got %.3f exact %.3f (rel err %.4f)", q, got, exact, rel)
		}
	}
}

func TestMergeAndEncode(t *testing.T) {
	a, b, all := New(), New(), New()
	for i := 1; i <= 1000; i++ {
		v := float64(i)
		if i%2 == 0 {
			a.Add(v)
		} else {
			b.Add(v)
		}
		all.Add(v)
	}
	a.Add(0)
	all.Add(0)
	a.Merge(b)
	enc, _ := a.MarshalBinary()
	dec := Decode(enc)
	if dec.Count() != all.Count() || dec.Sum() != all.Sum() {
		t.Fatalf("count/sum mismatch: %d/%v vs %d/%v", dec.Count(), dec.Sum(), all.Count(), all.Sum())
	}
	for _, q := range []float64{0, 0.5, 0.99, 1} {
		if dec.Quantile(q) != all.Quantile(q) {
			t.Errorf("q%v: %v vs %v", q, dec.Quantile(q), all.Quantile(q))
		}
	}
	if len(enc) > 2000 {
		t.Errorf("encoding too large: %d bytes", len(enc))
	}
	if Decode([]byte{9, 9}).Count() != 0 {
		t.Error("corrupt input should decode to empty")
	}
	if New().Quantile(0.5) != 0 {
		t.Error("empty sketch quantile should be 0")
	}
}
