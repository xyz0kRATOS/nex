package incidents

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/detect"
	"github.com/xyz0kRATOS/nex/internal/server/ingest"
	"github.com/xyz0kRATOS/nex/internal/server/query"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

const m0 = int64(1_764_000_000 / 60 * 60)

func TestAttachGroupsConnectedServices(t *testing.T) {
	adj := map[string]map[string]bool{
		"checkout": {"payments": true}, "payments": {"checkout": true},
	}
	now := time.Unix(m0+200, 0)
	var open []*Incident
	touched := attach(&open, []detect.Anomaly{
		{Service: "payments", Kind: detect.NewError, Start: m0, Value: 9, Fingerprint: 4},
		{Service: "checkout", Kind: detect.ErrorRate, Start: m0 + 60, Value: 0.2, Detail: "error rate 20%"},
		{Service: "payments", Kind: detect.ErrorRate, Start: m0, Value: 0.3},
		{Service: "search", Kind: detect.Latency, Start: m0 + 60, Value: 900},
	}, adj, m0+120, now)
	if len(open) != 2 || len(touched) != 2 {
		t.Fatalf("want 2 incidents, got %d", len(open))
	}
	pay := open[0]
	if strings.Join(pay.Services, ",") != "checkout,payments" || pay.Severity != SeverityCritical ||
		pay.Title != "Errors rose in payments and 1 more service" || pay.StartedAt.Unix() != m0 {
		t.Fatalf("got %+v", pay)
	}
	if open[1].Severity != SeverityWarning || open[1].Title != "search slowed down" {
		t.Fatalf("got %+v", open[1])
	}

	// The next minute: the same signal again updates it instead of duplicating.
	attach(&open, []detect.Anomaly{{Service: "payments", Kind: detect.ErrorRate, Start: m0, Value: 0.5}}, adj, m0+180, now)
	if len(pay.Signals) != 3 || pay.Signals[0].Kind != "new_error" || pay.Signals[1].Peak != 0.5 || pay.Signals[1].LastSeen != m0+180 || pay.Signals[1].Service != "payments" {
		t.Fatalf("signals = %+v", pay.Signals)
	}

	// A crash still being reported does not count as new activity.
	attach(&open, []detect.Anomaly{{Service: "payments", Kind: detect.OOM, Start: m0 + 60, Last: m0 + 60, Value: 1}}, adj, m0+240, now)
	if pay.LastActivity.Unix() != m0+180 {
		t.Fatalf("activity moved to %d", pay.LastActivity.Unix())
	}

	// Five quiet minutes resolve search but not payments.
	res := resolve(open, m0+120+300)
	if !res[open[1]] || res[pay] || open[1].ResolvedAt.Unix() != m0+180 {
		t.Fatalf("resolve: %v %+v", res, open[1])
	}
}

type fakeSummarizer struct{ calls int }

func (f *fakeSummarizer) Summarize(_ context.Context, inc Incident) (string, error) {
	f.calls++
	if inc.ID == 0 {
		return "", errors.New("no id")
	}
	return "LLM: " + inc.Title, nil
}

// TestManagerEndToEnd feeds three hours of real rollups through the
// aggregator and checks an incident opens on an error spike, is explained,
// and resolves after it ends.
func TestManagerEndToEnd(t *testing.T) {
	ctx := context.Background()
	s, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	agg := ingest.NewAggregator(s)
	start := time.Now().Add(-4 * time.Hour).Truncate(time.Minute)
	const spikeFrom, spikeTo, total = 175, 180, 192 // minutes
	for m := range total {
		ts := start.Add(time.Duration(m) * time.Minute)
		for i := range 20 {
			isErr := m >= spikeFrom && m < spikeTo && i < 8 // 40% errors during the spike
			agg.Span(&store.SpanRow{
				Service: "api", Name: "GET /", Kind: 2, Start: ts.Add(time.Duration(i) * time.Second).UnixNano(),
				Dur: 15e6, SpanID: []byte{byte(m), byte(m >> 8), byte(i), 0, 0, 0, 0, 1},
			}, isErr)
		}
		if m >= spikeFrom && m < spikeTo {
			for range 12 {
				agg.Error("api", 99, 17, ts.UnixNano())
			}
		}
	}
	if err := agg.Flush(ctx, true); err != nil {
		t.Fatal(err)
	}
	s.TouchService("api", "", start.UnixNano())

	cfg := config.Default().Server.Incidents
	sum := &fakeSummarizer{}
	m := NewManager(s.Meta, s, query.NewEngine(s), cfg, sum, slog.New(slog.NewTextHandler(io.Discard, nil)))
	at := func(minute int) time.Time { return start.Add(time.Duration(minute)*time.Minute + Lag + time.Second) }

	if err := m.Tick(ctx, at(170)); err != nil {
		t.Fatal(err)
	}
	if list, _ := m.Repo().List(ctx, Filter{}); len(list) != 0 {
		t.Fatalf("steady traffic opened incidents: %+v", list)
	}
	if err := m.Tick(ctx, at(spikeFrom+2)); err != nil {
		t.Fatal(err)
	}
	if m.OpenCount() != 1 {
		t.Fatalf("open = %d", m.OpenCount())
	}
	list, err := m.Repo().List(ctx, Filter{Status: StatusOpen})
	if err != nil || len(list) != 1 {
		t.Fatalf("list %v %+v", err, list)
	}
	inc := list[0]
	if inc.Severity != SeverityCritical || inc.StartedAt.Unix() != start.Add(spikeFrom*time.Minute).Unix() ||
		!strings.HasPrefix(inc.Title, "Errors rose in api") {
		t.Fatalf("incident = %+v", inc)
	}
	if inc.Analysis.RootCause == nil || inc.Analysis.RootCause.Name != "api" || len(inc.Analysis.Timeline) == 0 {
		t.Fatalf("analysis = %+v", inc.Analysis)
	}
	// Summaries run in the background: drain the queue by hand.
	select {
	case id := <-m.sumQ:
		if err := m.SummarizeNow(ctx, id); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("no summary queued")
	}
	if got, _ := m.Repo().Get(ctx, inc.ID); got.AI == nil || got.AI.Text != "LLM: "+inc.Title || got.AI.Error != "" {
		t.Fatalf("summarizer output not stored: %+v", got.AI)
	}
	// Same minute again: no work.
	if err := m.Tick(ctx, at(spikeFrom+2).Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}

	if err := m.Tick(ctx, at(spikeTo+6)); err != nil {
		t.Fatal(err)
	}
	got, err := m.Repo().Get(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusResolved || got.ResolvedAt == nil || m.OpenCount() != 0 {
		t.Fatalf("not resolved: %+v", got)
	}
	if last := got.Analysis.Timeline[len(got.Analysis.Timeline)-1]; last.Kind != "recovery" {
		t.Fatalf("timeline should end in recovery: %+v", got.Analysis.Timeline)
	}
	if _, err := m.Repo().Get(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get unknown: %v", err)
	}
	if l, _ := m.Repo().List(ctx, Filter{From: time.Now().Add(-time.Minute), To: time.Now()}); len(l) != 0 {
		t.Fatalf("resolved hours ago should not overlap the last minute: %+v", l)
	}
}

func TestSettingsOverrides(t *testing.T) {
	cfg := config.IncidentsConfig{Sensitivity: "low", Services: map[string]config.ServiceDetection{
		"pay":   {Sensitivity: "high", ErrorRate: 0.02, P95: config.Duration(800 * time.Millisecond)},
		"batch": {Disabled: true},
	}}
	m := &Manager{cfg: cfg}
	if s, _, _, ok := m.settings("other"); !ok || s.Name != "low" {
		t.Fatal("global preset")
	}
	if s, rate, p95, ok := m.settings("pay"); !ok || s.Name != "high" || rate != 0.02 || p95 != 800 {
		t.Fatalf("override: %v %v %v", s.Name, rate, p95)
	}
	if _, _, _, ok := m.settings("batch"); ok {
		t.Fatal("disabled")
	}
	if crash("0") || crash("143") || crash("137") || !crash("1") {
		t.Fatal("crash codes")
	}
}
