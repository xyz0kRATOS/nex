package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/xyz0kRATOS/nex/internal/agent/spool"
)

type fakeExporter struct {
	mu      sync.Mutex
	failing error
	batches int
	records int
	bodies  map[string]int
}

func (f *fakeExporter) Export(_ context.Context, sig Signal, payload []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failing != nil {
		return f.failing
	}
	var req collogspb.ExportLogsServiceRequest
	if err := proto.Unmarshal(payload, &req); err != nil {
		return err
	}
	f.batches++
	if f.bodies == nil {
		f.bodies = map[string]int{}
	}
	for _, rl := range req.ResourceLogs {
		for _, sl := range rl.ScopeLogs {
			for _, r := range sl.LogRecords {
				f.records++
				f.bodies[r.Body.GetStringValue()]++
			}
		}
	}
	return nil
}

func (f *fakeExporter) set(err error) { f.mu.Lock(); f.failing = err; f.mu.Unlock() }

func (f *fakeExporter) count() (batches, records int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.batches, f.records
}

var res = &resourcepb.Resource{Attributes: []*commonpb.KeyValue{{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "svc"}}}}}

func logs(body string) []*logspb.ResourceLogs {
	return []*logspb.ResourceLogs{{
		Resource: res,
		ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{{
			Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: body}},
		}}}},
	}}
}

func newPipeline(t *testing.T, exp Exporter, cfg Config) (*Pipeline, *spool.Spool, func()) {
	t.Helper()
	sp, err := spool.Open(t.TempDir(), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	p := New(cfg, exp, sp, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	return p, sp, func() { cancel(); <-done }
}

// eventually polls cond. state, if given, describes the situation in the
// failure message so a timeout can be told apart from a real bug.
func eventually(t *testing.T, cond func() bool, msg string, state ...func() string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second) // spool file I/O is slow on CI Windows runners
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, s := range state {
		msg += " (" + s() + ")"
	}
	t.Fatal(msg)
}

func TestBatchesBySizeAndMergesResources(t *testing.T) {
	exp := &fakeExporter{}
	p, _, stop := newPipeline(t, exp, Config{MaxItems: 10, MaxWait: time.Hour})
	defer stop()
	for range 30 {
		if err := p.AddLogs(context.Background(), logs("x")); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, func() bool { _, r := exp.count(); return r == 30 }, "records not delivered")
	if b, _ := exp.count(); b != 3 {
		t.Fatalf("batches = %d, want 3 (size-triggered)", b)
	}
}

func TestFlushesOnMaxWait(t *testing.T) {
	exp := &fakeExporter{}
	p, _, stop := newPipeline(t, exp, Config{MaxItems: 1000, MaxWait: 50 * time.Millisecond})
	defer stop()
	_ = p.AddLogs(context.Background(), logs("lonely"))
	eventually(t, func() bool { _, r := exp.count(); return r == 1 }, "partial batch never flushed")
}

func TestOutageSpoolsThenRecoversWithoutLoss(t *testing.T) {
	exp := &fakeExporter{}
	exp.set(errors.New("connection refused"))
	p, sp, stop := newPipeline(t, exp, Config{
		MaxItems: 5, MaxWait: 20 * time.Millisecond, QueueSize: 2,
		MinBackoff: 10 * time.Millisecond, MaxBackoff: 40 * time.Millisecond,
	})
	defer stop()

	const n = 200
	for i := range n {
		_ = p.AddLogs(context.Background(), logs(string(rune('a'+i%26))+string(rune('0'+i/26))))
	}
	// Recover only once the sender has actually hit the outage: otherwise
	// everything can spill to the spool before the first attempt, and the
	// failing path would never run.
	eventually(t, func() bool {
		st := p.Stats()
		return sp.Len() > 0 && st.Received["logs"] == n && st.ExportErrors > 0
	}, "outage never observed")

	exp.set(nil)
	eventually(t, func() bool { _, r := exp.count(); return r >= n && sp.Len() == 0 }, "spool not drained after recovery",
		func() string {
			_, r := exp.count()
			return fmt.Sprintf("delivered %d of %d, %d batches still spooled, stats %+v", r, n, sp.Len(), p.Stats())
		})
	_, r := exp.count()
	if r != n {
		t.Fatalf("delivered %d records, want exactly %d", r, n)
	}
	st := p.Stats()
	if st.Sent["logs"] != n || st.DroppedItems != 0 || st.ExportErrors == 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestPermanentErrorDrops(t *testing.T) {
	exp := &fakeExporter{}
	exp.set(PermanentError{errors.New("bad payload")})
	p, sp, stop := newPipeline(t, exp, Config{MaxItems: 1, MaxWait: time.Hour})
	defer stop()
	_ = p.AddLogs(context.Background(), logs("doomed"))
	eventually(t, func() bool { return p.Stats().DroppedItems == 1 }, "permanent failure not dropped")
	if sp.Len() != 0 {
		t.Fatal("permanently rejected batch must not be spooled")
	}
}

func TestShutdownPersistsPending(t *testing.T) {
	exp := &fakeExporter{}
	exp.set(errors.New("down"))
	p, sp, stop := newPipeline(t, exp, Config{MaxItems: 1000, MaxWait: time.Hour, MinBackoff: time.Hour})
	for range 7 {
		_ = p.AddLogs(context.Background(), logs("pending"))
	}
	eventually(t, func() bool { return p.Stats().Received["logs"] == 7 }, "not received")
	stop()
	e, _, err := sp.Oldest()
	if err != nil || e.Items != 7 {
		t.Fatalf("pending batch not persisted on shutdown: %+v %v", e, err)
	}
}

func TestAddRespectsContext(t *testing.T) {
	sp, _ := spool.Open(t.TempDir(), 1<<20)
	p := New(Config{MaxItems: 1, MaxWait: time.Hour}, &fakeExporter{}, sp, slog.New(slog.NewTextHandler(io.Discard, nil)))
	// Not running: the input channel fills and Add must give up when ctx expires.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	var err error
	for err == nil {
		err = p.AddLogs(ctx, logs("x"))
	}
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("want ErrBusy, got %v", err)
	}
}

// A batch that reaches the spool while the sender is idle must still be
// sent without waiting for new traffic. This is what CI caught: the batcher
// spilled a batch (queue full) whose spool write finished just after the
// sender had found the spool empty and gone idle, so it sat there.
func TestSpooledWhileIdleIsSent(t *testing.T) {
	exp := &fakeExporter{}
	p, sp, stop := newPipeline(t, exp, Config{MaxItems: 1000, MaxWait: time.Hour})
	defer stop()
	time.Sleep(50 * time.Millisecond) // sender is now idle, waiting for batches

	payload := mustEncodeLogs(t, "late spill")
	p.toSpool(batch{sig: Logs, items: 1, payload: payload})
	eventually(t, func() bool { _, r := exp.count(); return r == 1 && sp.Len() == 0 }, "spooled batch not sent while idle",
		func() string { _, r := exp.count(); return fmt.Sprintf("delivered %d, spooled %d", r, sp.Len()) })
}

func mustEncodeLogs(t *testing.T, body string) []byte {
	t.Helper()
	b, err := proto.Marshal(&collogspb.ExportLogsServiceRequest{ResourceLogs: logs(body)})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type upperProcessor struct{ traces int }

func (upperProcessor) Logs(rl []*logspb.ResourceLogs) {
	for _, r := range rl {
		for _, s := range r.ScopeLogs {
			for _, lr := range s.LogRecords {
				lr.Body = &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "processed"}}
			}
		}
	}
}

func (u *upperProcessor) Traces([]*tracepb.ResourceSpans) { u.traces++ }

func TestProcessorRunsBeforeExport(t *testing.T) {
	exp := &fakeExporter{}
	proc := &upperProcessor{}
	p, _, stop := newPipeline(t, exp, Config{MaxItems: 1, MaxWait: time.Hour, Processor: proc})
	defer stop()
	_ = p.AddLogs(context.Background(), logs("secret"))
	eventually(t, func() bool { _, r := exp.count(); return r == 1 }, "not delivered")
	exp.mu.Lock()
	defer exp.mu.Unlock()
	if exp.bodies["processed"] != 1 || exp.bodies["secret"] != 0 {
		t.Fatalf("bodies = %v", exp.bodies)
	}
	_ = p.AddTraces(context.Background(), []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{}}}}}})
	if proc.traces != 1 {
		t.Fatal("trace processor not called")
	}
}
