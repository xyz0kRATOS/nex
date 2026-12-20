package incidents

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/analysis"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/detect"
	"github.com/xyz0kRATOS/nex/internal/server/query"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

func testManager(t *testing.T, sum Summarizer) (*Manager, *Incident) {
	t.Helper()
	ctx := context.Background()
	s, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	m := NewManager(s.Meta, s, query.NewEngine(s), config.Default().Server.Incidents, sum, slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.now = func() time.Time { return time.Unix(m0+600, 0) }
	inc := &Incident{
		Status: StatusOpen, Severity: SeverityWarning, Title: "Errors rose in pay",
		StartedAt: unix(m0), DetectedAt: unix(m0 + 60), LastActivity: unix(m0 + 120), UpdatedAt: unix(m0 + 120),
		Services: []string{"pay"},
		Signals:  []Signal{{Signal: analysis.Signal{Service: "pay", Kind: string(detect.ErrorRate), Start: m0}, LastSeen: m0 + 120}},
	}
	if err := m.repo.Save(ctx, inc); err != nil {
		t.Fatal(err)
	}
	return m, inc
}

func isConflict(err error) bool {
	var c *ConflictError
	return errors.As(err, &c)
}

func isInput(err error) bool {
	var c *InputError
	return errors.As(err, &c)
}

func TestIncidentActions(t *testing.T) {
	ctx := context.Background()
	m, inc := testManager(t, nil)
	r := m.repo
	now := time.Unix(m0+300, 0)

	got, err := r.Acknowledge(ctx, inc.ID, "ann@x", now)
	if err != nil || got.AckAt == nil || got.AckBy != "ann@x" || got.AckAt.Unix() != now.Unix() {
		t.Fatalf("ack: %v %+v", err, got)
	}
	if _, err := r.Acknowledge(ctx, inc.ID, "bob@x", now); !isConflict(err) {
		t.Fatalf("second ack: %v", err)
	}

	if got, err = r.Assign(ctx, inc.ID, &Assignee{ID: 7, Email: "bob@x"}, "ann@x", now); err != nil || got.Assignee == nil || got.Assignee.ID != 7 {
		t.Fatalf("assign: %v %+v", err, got.Assignee)
	}
	if _, err = r.Assign(ctx, inc.ID, &Assignee{ID: 7, Email: "bob@x"}, "ann@x", now); err != nil {
		t.Fatal(err) // same assignee: no-op, not logged
	}
	if got, err = r.Assign(ctx, inc.ID, nil, "ann@x", now); err != nil || got.Assignee != nil {
		t.Fatalf("unassign: %v %+v", err, got.Assignee)
	}

	if _, err := r.AddNote(ctx, inc.ID, "ann@x", "   ", now); !isInput(err) {
		t.Fatalf("empty note: %v", err)
	}
	if _, err := r.AddNote(ctx, inc.ID, "ann@x", strings.Repeat("x", MaxNoteLen+1), now); !isInput(err) {
		t.Fatalf("long note: %v", err)
	}
	if _, err := r.AddNote(ctx, inc.ID, "ann@x", "bad\x00byte", now); !isInput(err) {
		t.Fatalf("control chars: %v", err)
	}
	if _, err := r.AddNote(ctx, inc.ID, "ann@x", "  Rolled back **v42**\r\n- watching  ", now); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"javascript:alert(1)", "data:text/html,x", "//evil.example", "ftp://x/y", "https://user:pw@x/", "http://"} {
		if _, err := r.SetPostmortem(ctx, inc.ID, "ann@x", bad, now); !isInput(err) {
			t.Errorf("postmortem %q accepted: %v", bad, err)
		}
	}
	if got, err = r.SetPostmortem(ctx, inc.ID, "ann@x", " https://docs.example.com/pm/1 ", now); err != nil || got.PostmortemURL != "https://docs.example.com/pm/1" {
		t.Fatalf("postmortem: %v %q", err, got.PostmortemURL)
	}

	if _, err := r.Acknowledge(ctx, 999, "ann@x", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown incident: %v", err)
	}

	// Resolve and reopen go through the manager (detection lock).
	if got, err = m.Resolve(ctx, inc.ID, "root@x", "fixed by rollback"); err != nil || got.Status != StatusResolved ||
		got.ResolvedBy != "root@x" || got.ResolvedAt == nil {
		t.Fatalf("resolve: %v %+v", err, got)
	}
	if _, err := m.Resolve(ctx, inc.ID, "root@x", ""); !isConflict(err) {
		t.Fatalf("double resolve: %v", err)
	}
	if _, err := r.Acknowledge(ctx, inc.ID, "bob@x", now); !isConflict(err) {
		t.Fatalf("ack resolved: %v", err)
	}
	if got, err = m.Reopen(ctx, inc.ID, "root@x"); err != nil || got.Status != StatusOpen || !got.HeldOpen ||
		got.ResolvedAt != nil || got.ResolvedBy != "" {
		t.Fatalf("reopen: %v %+v", err, got)
	}
	if _, err := m.Reopen(ctx, inc.ID, "root@x"); !isConflict(err) {
		t.Fatalf("double reopen: %v", err)
	}

	acts, err := r.Actions(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, a := range acts {
		kinds = append(kinds, a.Kind)
	}
	want := "ack,assign,unassign,note,postmortem,resolve,reopen"
	if strings.Join(kinds, ",") != want {
		t.Fatalf("actions = %v, want %s", kinds, want)
	}
	if acts[3].Body != "Rolled back **v42**\n- watching" || acts[3].Actor != "ann@x" || acts[5].Body != "fixed by rollback" {
		t.Fatalf("action bodies: %+v", acts)
	}
}

func TestHeldOpenIsNotAutoResolved(t *testing.T) {
	a := &Incident{Status: StatusOpen, LastActivity: unix(m0)}
	b := &Incident{Status: StatusOpen, LastActivity: unix(m0), HeldOpen: true}
	res := resolve([]*Incident{a, b}, m0+3600)
	if !res[a] || res[b] || b.Status != StatusOpen {
		t.Fatalf("resolve: %v", res)
	}
}

func TestManualResolveMutesSignalUntilNewDetection(t *testing.T) {
	ctx := context.Background()
	m, inc := testManager(t, nil)
	if _, err := m.Resolve(ctx, inc.ID, "root@x", ""); err != nil {
		t.Fatal(err)
	}
	resolvedAt := m.now().Unix()
	muted, err := m.repo.mutedSignals(ctx, resolvedAt-3600)
	if err != nil || muted["pay/error_rate/0"] != resolvedAt {
		t.Fatalf("muted = %v %v", muted, err)
	}
	in := []detect.Anomaly{
		{Service: "pay", Kind: detect.ErrorRate, Start: m0},               // same run: muted
		{Service: "pay", Kind: detect.ErrorRate, Start: resolvedAt + 120}, // new run: kept
		{Service: "pay", Kind: detect.Latency, Start: m0},                 // other signal: kept
	}
	out := unmuted(in, muted)
	if len(out) != 2 || out[0].Start != resolvedAt+120 || out[1].Kind != detect.Latency {
		t.Fatalf("unmuted = %+v", out)
	}
	if len(in) != 3 || in[0].Start != m0 {
		t.Fatal("input modified")
	}
	// Auto-resolved incidents mute nothing.
	if got := unmuted(in, nil); len(got) != 3 {
		t.Fatal("nil mute map")
	}
}

type modelSummarizer struct{ err error }

func (s modelSummarizer) Summarize(context.Context, Incident) (string, error) {
	return "**What happened** pay failed", s.err
}
func (modelSummarizer) Model() string { return "test-model" }

func TestSummarizeNowStoresAndKeepsOnFailure(t *testing.T) {
	ctx := context.Background()
	m, inc := testManager(t, modelSummarizer{})
	if err := m.SummarizeNow(ctx, inc.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := m.repo.Get(ctx, inc.ID)
	if got.AI == nil || got.AI.Model != "test-model" || !strings.Contains(got.AI.Text, "pay failed") {
		t.Fatalf("ai = %+v", got.AI)
	}
	m.summarizer = modelSummarizer{err: errors.New("boom")}
	if err := m.SummarizeNow(ctx, inc.ID); err == nil {
		t.Fatal("want error")
	}
	got, _ = m.repo.Get(ctx, inc.ID)
	if got.AI == nil || got.AI.Error != "boom" || !strings.Contains(got.AI.Text, "pay failed") {
		t.Fatalf("failure should keep the old text: %+v", got.AI)
	}
	m.summarizer = nil
	if err := m.SummarizeNow(ctx, inc.ID); err == nil {
		t.Fatal("no summarizer")
	}

	// The queue never blocks detection.
	m.summarizer = modelSummarizer{}
	for range cap(m.sumQ) + 5 {
		m.summarize(&Incident{ID: 1, Status: StatusResolved}, m.now())
	}
}

func TestManualResolveAndReopenNotify(t *testing.T) {
	ctx := context.Background()
	m, inc := testManager(t, nil)
	var changes []string
	m.OnChange = func(change string, got Incident) {
		if got.ID != inc.ID {
			t.Errorf("%s: incident %d, want %d", change, got.ID, inc.ID)
		}
		if change == ChangeResolved && (got.Status != StatusResolved || got.ResolvedAt == nil) {
			t.Errorf("resolved notification for %+v", got)
		}
		changes = append(changes, change)
	}
	if _, err := m.Resolve(ctx, inc.ID, "root@x", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Resolve(ctx, inc.ID, "root@x", ""); !isConflict(err) {
		t.Fatalf("double resolve: %v", err)
	}
	if _, err := m.Reopen(ctx, inc.ID, "root@x"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(changes, ","); got != ChangeResolved+","+ChangeReopened {
		t.Fatalf("changes = %s", got)
	}
}
