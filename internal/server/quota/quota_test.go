package quota

import (
	"context"
	"errors"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"

	"github.com/xyz0kRATOS/nex/internal/otlprecv"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }
func newTest(def Rates, burst time.Duration) (*Limiter, *clock) {
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	l := New(def, burst)
	l.now = c.now
	return l, c
}

func tokCtx(id int64, over ...int64) context.Context {
	t := Token{ID: id, Name: "t"}
	copy(t.Overrides[:], over)
	return WithToken(context.Background(), t)
}

func TestTokenBucket(t *testing.T) {
	var r Rates
	r[Logs] = 100
	l, c := newTest(r, 2*time.Second) // bucket holds 200
	ctx := tokCtx(1)
	for i := range 4 {
		if err := l.Allow(ctx, Logs, 50, nil); err != nil {
			t.Fatalf("request %d within burst rejected: %v", i, err)
		}
	}
	err := l.Allow(ctx, Logs, 1, nil)
	var te *ThrottledError
	if !errors.As(err, &te) || !errors.Is(err, otlprecv.ErrBusy) || te.Signal != Logs || te.RetryAfter() < time.Second {
		t.Fatalf("over burst: %v", err)
	}
	// Refill: 0.5s at 100/s = 50 records.
	c.advance(500 * time.Millisecond)
	if err := l.Allow(ctx, Logs, 50, nil); err != nil {
		t.Fatalf("after refill: %v", err)
	}
	// A request larger than the bucket is admitted when tokens remain, and
	// the debt delays the next one.
	c.advance(10 * time.Second) // full again (capped at 200)
	if err := l.Allow(ctx, Logs, 1000, nil); err != nil {
		t.Fatal(err)
	}
	err = l.Allow(ctx, Logs, 1, nil)
	if !errors.As(err, &te) || te.Wait < 8*time.Second {
		t.Fatalf("debt of 800 at 100/s should ask for ~8s, got %v", err)
	}
	// Other signals are unlimited.
	if err := l.Allow(ctx, Spans, 1_000_000, nil); err != nil {
		t.Fatal(err)
	}
	st := l.Stats()
	if len(st) != 1 || st[0].Throttled["logs"] != 2 || st[0].Accepted["logs"] != 1250 || st[0].Limits["logs"] != 100 || st[0].Accepted["spans"] != 1_000_000 {
		t.Errorf("stats = %+v", st)
	}
}

func TestOverridesAndNoToken(t *testing.T) {
	var r Rates
	r[Logs], r[Spans] = 10, 10
	l, _ := newTest(r, time.Second)
	if err := l.Allow(context.Background(), Logs, 1e6, nil); err != nil {
		t.Fatal("requests without a token are not limited")
	}
	var nilL *Limiter
	if nilL.Allow(tokCtx(1), Logs, 1e6, nil) != nil || nilL.Stats() != nil {
		t.Fatal("nil limiter allows everything")
	}
	// logs unlimited (-1), spans overridden to 1000, points inherit (unlimited).
	ctx := tokCtx(2, -1, 1000)
	if err := l.Allow(ctx, Logs, 1e6, nil); err != nil {
		t.Fatal(err)
	}
	if err := l.Allow(ctx, Spans, 999, nil); err != nil {
		t.Fatal(err)
	}
	if err := l.Allow(ctx, Spans, 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := l.Allow(ctx, Spans, 1, nil); err == nil {
		t.Fatal("span override not enforced")
	}
	// Editing the token's overrides takes effect on the next request.
	if err := l.Allow(tokCtx(2, -1, -1), Spans, 1, nil); err != nil {
		t.Fatalf("override changed to unlimited: %v", err)
	}
	// Tokens have separate buckets.
	if err := l.Allow(tokCtx(3), Logs, 10, nil); err != nil {
		t.Fatal(err)
	}
}

func TestBytesLimit(t *testing.T) {
	var r Rates
	r[Bytes] = 1000
	l, c := newTest(r, time.Second)
	req := &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{
		LogRecords: []*logspb.LogRecord{{SeverityText: string(make([]byte, 600))}},
	}}}}}
	ctx := tokCtx(1)
	if err := l.Allow(ctx, Logs, 1, req); err != nil {
		t.Fatal(err)
	}
	if err := l.Allow(ctx, Logs, 1, req); err != nil {
		t.Fatal(err) // 400 bytes left: admitted, goes into debt
	}
	var te *ThrottledError
	if err := l.Allow(ctx, Logs, 1, req); !errors.As(err, &te) || te.Signal != Bytes {
		t.Fatalf("bytes over quota: %v", err)
	}
	c.advance(2 * time.Second)
	if err := l.Allow(ctx, Logs, 1, req); err != nil {
		t.Fatal(err)
	}
	if got := l.Stats()[0].Accepted["bytes"]; got < 1800 {
		t.Errorf("accepted bytes = %d", got)
	}
	if Signal(9).String() != "unknown" || (&ThrottledError{Signal: Logs, Wait: time.Second}).Error() == "" {
		t.Error("strings")
	}
}

func BenchmarkAllow(b *testing.B) {
	var r Rates
	r[Logs] = 1e12
	l := New(r, time.Second)
	ctx := tokCtx(1)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := l.Allow(ctx, Logs, 100, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAllowParallel(b *testing.B) {
	l := New(Rates{}, time.Second)
	ctx := tokCtx(1)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = l.Allow(ctx, Logs, 100, nil)
		}
	})
}
