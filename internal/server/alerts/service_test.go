package alerts

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/analysis"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/alerts/notify"
	"github.com/xyz0kRATOS/nex/internal/server/incidents"
	"github.com/xyz0kRATOS/nex/internal/server/query"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

// hook collects webhook deliveries.
type hook struct {
	mu     sync.Mutex
	events []notify.WebhookBody
	got    chan struct{}
}

func newHook(t *testing.T) (*hook, *httptest.Server) {
	h := &hook{got: make(chan struct{}, 100)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var ev notify.WebhookBody
		_ = json.Unmarshal(b, &ev)
		h.mu.Lock()
		h.events = append(h.events, ev)
		h.mu.Unlock()
		h.got <- struct{}{}
	}))
	t.Cleanup(srv.Close)
	return h, srv
}

func (h *hook) wait(t *testing.T, n int) []notify.WebhookBody {
	t.Helper()
	for {
		h.mu.Lock()
		if len(h.events) >= n {
			out := append([]notify.WebhookBody(nil), h.events...)
			h.mu.Unlock()
			return out
		}
		h.mu.Unlock()
		select {
		case <-h.got:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %d deliveries", n)
		}
	}
}

func (h *hook) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.events)
}

type fixture struct {
	svc  *Service
	q    *fakeQuerier
	st   *sqlite.Store
	hook *hook

	mu  sync.Mutex // guards now: the service's Run loop reads it via clock
	now time.Time
}

// clock is the service's time source.
func (f *fixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

// advance moves the fake clock forward.
func (f *fixture) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func newFixture(t *testing.T, cfgChannels map[string]config.ChannelConfig) *fixture {
	t.Helper()
	ctx := context.Background()
	st, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, srv := newHook(t)
	if cfgChannels == nil {
		cfgChannels = map[string]config.ChannelConfig{}
	}
	cfgChannels["yaml-hook"] = config.ChannelConfig{Type: config.ChannelWebhook, URL: srv.URL + "/yaml", Secret: "topsecret"}
	f := &fixture{q: &fakeQuerier{}, st: st, hook: h, now: t0}
	f.svc = New(st.Meta, f.q, Options{
		Config: config.AlertsConfig{
			Enabled: true, EvalInterval: config.Duration(time.Hour), NotifyTimeout: config.Duration(30 * time.Second), Channels: cfgChannels,
		},
		PublicURL: "https://nex.example.com/",
	})
	f.svc.now = f.clock
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { f.svc.Run(runCtx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	if _, err := f.svc.CreateChannel(ctx, Channel{
		Name: "hook", Enabled: true,
		ChannelConfig: config.ChannelConfig{Type: config.ChannelWebhook, URL: srv.URL + "/api", Incidents: true},
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestRuleFiresAndResolves(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	if _, err := f.svc.CreateRule(ctx, RuleSpec{
		Name: "slow", Kind: KindRED, Signal: "p95", Service: "checkout",
		Op: ">", Threshold: 500, For: dur(time.Minute), Channels: []string{"hook"}, Severity: "critical",
	}, true); err != nil {
		t.Fatal(err)
	}
	f.q.set(func(q *fakeQuerier) { q.red = map[string]query.REDPoint{"checkout": {Calls: 50, P95: 900}} })
	f.svc.EvaluateRules(ctx, f.now)
	if fa, _ := f.svc.Firing(ctx); len(fa) != 1 || fa[0].State != StatePending {
		t.Fatalf("firing = %+v", fa)
	}
	f.advance(time.Minute)
	f.svc.EvaluateRules(ctx, f.now)
	evs := f.hook.wait(t, 1)
	if e := evs[0]; e.Kind != notify.KindRule || e.State != notify.StateFiring || e.Severity != "critical" ||
		e.Title != "slow (checkout)" || e.URL != "https://nex.example.com/alerts" || len(e.Services) != 1 {
		t.Fatalf("event = %+v", e)
	}

	// States survive a restart.
	st, err := f.svc.repo.States(ctx)
	if err != nil || st[1]["checkout"].State != StateFiring || st[1]["checkout"].Labels["service"] != "checkout" {
		t.Fatalf("stored states = %+v, %v", st, err)
	}

	f.q.set(func(q *fakeQuerier) { q.red = map[string]query.REDPoint{"checkout": {Calls: 50, P95: 100}} })
	f.advance(time.Minute)
	f.svc.EvaluateRules(ctx, f.now)
	evs = f.hook.wait(t, 2)
	if evs[1].State != notify.StateResolved || evs[1].Key != evs[0].Key {
		t.Fatalf("resolve = %+v", evs[1])
	}
	waitLog(t, f.svc, 2)
}

func waitLog(t *testing.T, s *Service, n int) []Notification {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		log, err := s.Notifications(context.Background(), 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(log) >= n {
			return log
		}
		if time.Now().After(deadline) {
			t.Fatalf("notification log has %d entries, want %d", len(log), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestEvalErrorKeepsState(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	r, err := f.svc.CreateRule(ctx, RuleSpec{Name: "logs", Kind: KindLog, Query: "level:error", Op: ">", Threshold: 0, Channels: []string{"hook"}}, true)
	if err != nil {
		t.Fatal(err)
	}
	f.q.set(func(q *fakeQuerier) { q.logs = 5 })
	f.svc.EvaluateRules(ctx, f.now)
	f.hook.wait(t, 1)
	f.q.set(func(q *fakeQuerier) { q.err = errors.New("disk on fire") })
	f.svc.EvaluateRules(ctx, f.now.Add(time.Minute))
	v, err := f.svc.Rule(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.States) != 1 || v.States[0].State != StateFiring || v.LastEval == nil || v.LastEval.Error == "" {
		t.Fatalf("view = %+v", v)
	}
	// Deleting a firing rule resolves it.
	if err := f.svc.DeleteRule(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	if evs := f.hook.wait(t, 2); evs[1].State != notify.StateResolved {
		t.Fatalf("delete did not resolve: %+v", evs[1])
	}
	if _, err := f.svc.Rule(ctx, r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestSilencedNotificationsAreLogged(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	if _, err := f.svc.CreateSilence(ctx, Silence{SilenceSpec: SilenceSpec{Comment: "deploy", Service: "check*"}, EndsAt: f.now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CreateRule(ctx, RuleSpec{Name: "errors", Kind: KindRED, Signal: "errors", Op: ">", Threshold: 1, Channels: []string{"hook", "yaml-hook"}}, true); err != nil {
		t.Fatal(err)
	}
	f.q.set(func(q *fakeQuerier) {
		q.red = map[string]query.REDPoint{"checkout": {Calls: 50, Errors: 9}, "search": {Calls: 9, Errors: 9}}
	})
	f.svc.EvaluateRules(ctx, f.now)
	evs := f.hook.wait(t, 2) // search, to both channels
	for _, e := range evs {
		if e.Services[0] != "search" {
			t.Errorf("silenced event delivered: %+v", e)
		}
	}
	log := waitLog(t, f.svc, 4)
	silenced := 0
	for _, n := range log {
		if n.Status == StatusSilenced {
			silenced++
		}
	}
	if silenced != 2 {
		t.Errorf("log = %+v", log)
	}
	if f.hook.count() != 2 {
		t.Errorf("deliveries = %d", f.hook.count())
	}
}

func TestChannelsAPI(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	list, err := f.svc.Channels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Name != "yaml-hook" || list[0].Source != SourceConfig || list[0].Secret != config.RedactedValue || list[1].URL != config.RedactedValue {
		t.Fatalf("channels = %+v", list)
	}
	// Updating with masked secrets keeps them.
	upd := list[1]
	upd.Incidents = false
	if _, err := f.svc.UpdateChannel(ctx, "hook", upd); err != nil {
		t.Fatal(err)
	}
	stored, _ := f.svc.repo.Channel(ctx, "hook")
	if stored.URL == config.RedactedValue || stored.Incidents {
		t.Fatalf("stored = %+v", stored)
	}
	var ve *ValidationError
	if _, err := f.svc.UpdateChannel(ctx, "yaml-hook", upd); !errors.As(err, &ve) {
		t.Errorf("config channel updated: %v", err)
	}
	if err := f.svc.DeleteChannel(ctx, "yaml-hook"); !errors.As(err, &ve) {
		t.Errorf("config channel deleted: %v", err)
	}
	if _, err := f.svc.CreateChannel(ctx, Channel{Name: "yaml-hook", ChannelConfig: config.ChannelConfig{Type: config.ChannelSlack, URL: "https://x"}}); !errors.Is(err, ErrConflict) {
		t.Errorf("duplicate name: %v", err)
	}
	if _, err := f.svc.CreateChannel(ctx, Channel{Name: "bad", ChannelConfig: config.ChannelConfig{Type: config.ChannelSlack}}); !errors.As(err, &ve) {
		t.Errorf("invalid channel: %v", err)
	}
	if _, err := f.svc.CreateRule(ctx, RuleSpec{Name: "r", Kind: KindLog, Op: ">", Channels: []string{"nope"}}, true); !errors.As(err, &ve) {
		t.Errorf("unknown channel accepted: %v", err)
	}

	// Test notification goes out synchronously and is logged.
	if err := f.svc.TestChannel(ctx, "yaml-hook"); err != nil {
		t.Fatal(err)
	}
	if evs := f.hook.wait(t, 1); evs[0].Kind != notify.KindTest {
		t.Fatalf("test event = %+v", evs[0])
	}
	if err := f.svc.TestChannel(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
	if err := f.svc.DeleteChannel(ctx, "hook"); err != nil {
		t.Fatal(err)
	}
}

func TestIncidentNotifications(t *testing.T) {
	f := newFixture(t, nil)
	started := t0.Add(-10 * time.Minute)
	inc := incidents.Incident{
		ID: 42, Status: incidents.StatusOpen, Severity: "critical", Title: "Error rate up on checkout",
		StartedAt: started, DetectedAt: t0, Services: []string{"checkout"},
		Analysis: analysis.IncidentAnalysis{RootCause: &analysis.RootCause{
			Candidate: analysis.Candidate{Name: "postgres"}, Confidence: "high", Summary: "postgres is timing out",
		}},
	}
	f.svc.IncidentChanged(incidents.ChangeOpened, inc)
	resolved := t0.Add(5 * time.Minute)
	inc.Status, inc.ResolvedAt = incidents.StatusResolved, &resolved
	f.svc.IncidentChanged(incidents.ChangeResolved, inc)
	evs := f.hook.wait(t, 2) // only "hook" opts into incidents
	open, res := evs[0], evs[1]
	if open.State != notify.StateFiring || open.URL != "https://nex.example.com/incidents/42" || open.Summary != "postgres is timing out" || open.IncidentID != 42 {
		t.Fatalf("opened = %+v", open)
	}
	if res.State != notify.StateResolved || res.Key != "incident:42" {
		t.Fatalf("resolved = %+v", res)
	}
	time.Sleep(50 * time.Millisecond)
	if f.hook.count() != 2 {
		t.Errorf("deliveries = %d (yaml-hook must not receive incidents)", f.hook.count())
	}
}

func TestSilenceCRUD(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	s, err := f.svc.CreateSilence(ctx, Silence{SilenceSpec: SilenceSpec{Comment: "maint", Weekly: &Weekly{Days: []int{6, 0}, Start: "01:00", End: "03:00"}}, CreatedBy: "a@b"})
	if err != nil {
		t.Fatal(err)
	}
	if !s.StartsAt.Equal(t0) {
		t.Errorf("starts_at defaulted to %v", s.StartsAt)
	}
	s.Comment = "changed"
	if _, err := f.svc.UpdateSilence(ctx, s.ID, s); err != nil {
		t.Fatal(err)
	}
	list, _ := f.svc.Silences(ctx, false)
	if len(list) != 1 || list[0].Comment != "changed" || list[0].CreatedBy != "a@b" || list[0].Weekly.Days[0] != 0 {
		t.Fatalf("list = %+v", list)
	}
	if _, err := f.svc.UpdateSilence(ctx, 999, s); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
	if err := f.svc.DeleteSilence(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.DeleteSilence(ctx, s.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
}

func TestPreviewAndDisable(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	f.q.set(func(q *fakeQuerier) { q.logs = 3 })
	got, err := f.svc.PreviewRule(ctx, RuleSpec{Name: "p", Kind: KindLog, Op: ">", Threshold: 2})
	if err != nil || len(got) != 1 || !got[0].Match {
		t.Fatalf("preview = %+v, %v", got, err)
	}
	r, err := f.svc.CreateRule(ctx, RuleSpec{Name: "p", Kind: KindLog, Op: ">", Threshold: 2, Channels: []string{"hook"}}, true)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.EvaluateRules(ctx, f.now)
	f.hook.wait(t, 1)
	if _, err := f.svc.UpdateRule(ctx, r.ID, r.RuleSpec, false); err != nil {
		t.Fatal(err)
	}
	if evs := f.hook.wait(t, 2); evs[1].State != notify.StateResolved {
		t.Fatalf("disable did not resolve: %+v", evs[1])
	}
	// Disabled rules are not evaluated.
	f.svc.EvaluateRules(ctx, f.now.Add(time.Minute))
	if fa, _ := f.svc.Firing(ctx); len(fa) != 0 {
		t.Errorf("firing = %+v", fa)
	}
	if _, err := f.svc.CreateRule(ctx, RuleSpec{Name: "p", Kind: KindLog, Op: ">"}, true); !errors.Is(err, ErrConflict) {
		t.Errorf("duplicate rule name: %v", err)
	}
}

func TestStatesSurviveRestart(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	if _, err := f.svc.CreateRule(ctx, RuleSpec{Name: "logs", Kind: KindLog, Op: ">", Threshold: 0, Channels: []string{"hook"}}, true); err != nil {
		t.Fatal(err)
	}
	f.q.set(func(q *fakeQuerier) { q.logs = 1 })
	f.svc.EvaluateRules(ctx, f.now)
	f.hook.wait(t, 1)

	// A new service on the same database picks up the firing series and
	// does not notify again.
	restarted := New(f.st.Meta, f.q, Options{Config: config.AlertsConfig{Enabled: true}})
	restarted.now = f.clock
	restarted.EvaluateRules(ctx, f.now.Add(time.Minute))
	fa, err := restarted.Firing(ctx)
	if err != nil || len(fa) != 1 || fa[0].State != StateFiring || !fa[0].FiredAt.Equal(f.now) {
		t.Fatalf("firing after restart = %+v, %v", fa, err)
	}
	time.Sleep(50 * time.Millisecond)
	if f.hook.count() != 1 {
		t.Errorf("re-notified after restart: %d deliveries", f.hook.count())
	}
}

func TestIncidentEventStates(t *testing.T) {
	link := func(p string) string { return "https://nex.example.com" + p }
	resolvedAt := time.Unix(1_700_000_600, 0)
	inc := incidents.Incident{ID: 3, Title: "Errors rose in pay", StartedAt: time.Unix(1_700_000_000, 0), ResolvedAt: &resolvedAt}
	if ev := IncidentEvent(incidents.ChangeResolved, inc, link); ev.State != notify.StateResolved || !ev.Time.Equal(resolvedAt) {
		t.Fatalf("resolved: %+v", ev)
	}
	inc.ResolvedAt = nil
	ev := IncidentEvent(incidents.ChangeReopened, inc, link)
	if ev.State != notify.StateFiring || ev.Key != "incident:3" || ev.Fields[len(ev.Fields)-1].Name != "Reopened" {
		t.Fatalf("reopened: %+v", ev)
	}
}
