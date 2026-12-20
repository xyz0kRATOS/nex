package logmetric

import (
	"context"
	"errors"
	"testing"

	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

type point struct {
	series, ts int64
	v          float64
}

type fakeCounter struct{ pts []point }

func (f *fakeCounter) Point(series, tsMs int64, v float64) {
	f.pts = append(f.pts, point{series, tsMs, v})
}

type fakeSeries struct {
	ids  map[string]int64
	fail bool
}

func (f *fakeSeries) SeriesID(_ context.Context, sr store.Series) (int64, error) {
	if f.fail {
		return 0, errors.New("db down")
	}
	k := sr.Name + "|" + sr.Service
	if id, ok := f.ids[k]; ok {
		return id, nil
	}
	id := int64(len(f.ids) + 1)
	f.ids[k] = id
	return id, nil
}

func newReg(t *testing.T) (*Registry, *fakeCounter, *fakeSeries) {
	t.Helper()
	s, err := sqlite.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	c, fs := &fakeCounter{}, &fakeSeries{ids: map[string]int64{}}
	return NewRegistry(s.Meta, fs, c), c, fs
}

func TestMatching(t *testing.T) {
	r, c, fs := newReg(t)
	ctx := context.Background()
	var nilReg *Registry
	if nilReg.Current() != nil {
		t.Fatal("nil registry")
	}
	if _, err := r.Create(ctx, Definition{Name: "log.Timeouts", Query: "timeout"}, 1); err == nil {
		t.Fatal("uppercase name accepted")
	}
	d, err := r.Create(ctx, Definition{Name: "log.timeouts", Query: "timeout container:web-* -retry"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != "timeouts" || d.Metric != "log.timeouts" {
		t.Fatalf("created %+v", d)
	}
	if _, err := r.Create(ctx, Definition{Name: "timeouts", Query: "x"}, 1); err == nil {
		t.Fatal("duplicate name accepted")
	}
	if _, err := r.Create(ctx, Definition{Name: "attrs", Query: "attr.code:503", GroupByService: true}, 1); err != nil {
		t.Fatal(err)
	}
	set := r.Current()
	if set == nil {
		t.Fatal("no matcher")
	}
	recs := []Record{
		{TS: 60e9, Service: "a", Container: "web-1", Body: "upstream TIMEOUT"},                 // timeouts
		{TS: 61e9, Service: "a", Container: "db-1", Body: "upstream timeout"},                  // wrong container
		{TS: 62e9, Service: "a", Container: "web-2", Body: "timeout, retry"},                   // excluded word
		{TS: 63e9, Service: "b", Attrs: `{"code":"503"}`, Body: "x"},                           // attrs
		{TS: 64e9, Service: "c", Container: "web-3", Attrs: `{"code":"503"}`, Body: "timeout"}, // both
	}
	for i := range recs {
		set.Observe(ctx, &recs[i])
	}
	if len(c.pts) != 4 {
		t.Fatalf("points = %+v", c.pts)
	}
	if c.pts[0].ts != 60_000 || c.pts[0].v != 1 {
		t.Errorf("point = %+v", c.pts[0])
	}
	if len(fs.ids) != 3 { // timeouts, attrs|b, attrs|c
		t.Errorf("series = %v", fs.ids)
	}

	// Series lookups that fail drop the count rather than block ingest.
	fs.fail = true
	if err := r.Load(ctx); err != nil {
		t.Fatal(err)
	}
	r.Current().Observe(ctx, &recs[0])
	if len(c.pts) != 4 {
		t.Error("counted without a series id")
	}

	d.Query = "deadline exceeded"
	d.Name = "renamed"
	up, err := r.Update(ctx, d)
	if err != nil || up.Name != "timeouts" || up.Query != "deadline exceeded" {
		t.Fatalf("update %+v %v", up, err)
	}
	if _, err := r.Update(ctx, Definition{ID: 999, Query: "x"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("update missing: %v", err)
	}
	if err := r.Delete(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete missing: %v", err)
	}
}

func TestValidation(t *testing.T) {
	for _, d := range []Definition{
		{Name: "", Query: "x"},
		{Name: "a b", Query: "x"},
		{Name: "ok", Query: ""},
		{Name: "ok", Query: `"unterminated`},
		{Name: "ok", Query: "level:loud"},
	} {
		if _, err := d.validate(); err == nil {
			t.Errorf("accepted %+v", d)
		}
	}
}
