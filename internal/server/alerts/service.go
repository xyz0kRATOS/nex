package alerts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/alerts/notify"
	"github.com/xyz0kRATOS/nex/internal/server/incidents"
	"github.com/xyz0kRATOS/nex/internal/server/query"
)

// Options configure a Service.
type Options struct {
	Config    config.AlertsConfig
	PublicURL string // server.http.public_url; links are omitted when empty
	Retention query.Retention
	Log       *slog.Logger
}

// logRetention is how long the notification log and ended silences are kept.
const logRetention = 30 * 24 * time.Hour

// Service evaluates rules, routes notifications and manages alerting objects.
type Service struct {
	repo   *Repo
	q      Querier
	opts   Options
	sender *notify.Sender
	disp   *notify.Dispatcher
	log    *slog.Logger
	now    func() time.Time

	running atomic.Bool // notifications are sent (server.alerts.enabled, until Run ends)
	evalMu  sync.Mutex  // one rule evaluation (or rule removal) at a time
	loaded  bool        // states were loaded from storage (guarded by evalMu)

	mu     sync.Mutex
	states map[int64]map[string]RuleState
	evals  map[int64]EvalInfo
}

// New builds the service. With alerts enabled, call Run to evaluate rules
// and deliver notifications; notifications are accepted (queued) from the
// start, so none are lost while Run starts. Disabled, the API still
// manages objects but nothing is sent.
func New(db *sql.DB, q Querier, o Options) *Service {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	s := &Service{
		repo: NewRepo(db), q: q, opts: o, sender: notify.NewSender(), log: o.Log, now: time.Now,
		states: map[int64]map[string]RuleState{}, evals: map[int64]EvalInfo{},
	}
	timeout := o.Config.NotifyTimeout.Std()
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	s.disp = notify.NewDispatcher(s.sender.Send, timeout, o.Log)
	s.disp.OnResult = s.recordResult
	s.running.Store(o.Config.Enabled)
	return s
}

// Repo exposes storage (for tests and the uptime package).
func (s *Service) Repo() *Repo { return s.repo }

// Run delivers notifications and evaluates rules until ctx ends.
func (s *Service) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() { s.disp.Run(ctx) })
	defer wg.Wait()
	defer s.running.Store(false)

	every := s.opts.Config.EvalInterval.Std()
	if every <= 0 {
		every = time.Minute
	}
	t := time.NewTicker(every)
	defer t.Stop()
	lastPrune := time.Time{}
	for {
		now := s.now()
		s.EvaluateRules(ctx, now)
		if now.Sub(lastPrune) >= time.Hour {
			if err := s.repo.Prune(ctx, now.Add(-logRetention)); err != nil && ctx.Err() == nil {
				s.log.Warn("prune alert log", "err", err)
			}
			lastPrune = now
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ensureLoaded loads the stored rule states once (pending and firing
// series survive restarts). Callers hold evalMu.
func (s *Service) ensureLoaded(ctx context.Context) error {
	if s.loaded {
		return nil
	}
	st, err := s.repo.States(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.states = st
	s.mu.Unlock()
	s.loaded = true
	return nil
}

// Stats reports notification counters for /api/v1/status.
func (s *Service) Stats() map[string]int64 { return s.disp.Stats() }

// Link returns an absolute dashboard URL for path, or "" without a public URL.
func (s *Service) Link(path string) string {
	if s.opts.PublicURL == "" {
		return ""
	}
	return strings.TrimRight(s.opts.PublicURL, "/") + path
}

// ----------------------------------------------------------- notification ---

// Notify sends ev to the named channels (unknown or disabled ones are
// skipped), unless a silence mutes it, in which case it is only logged. It
// never blocks on delivery.
func (s *Service) Notify(ctx context.Context, ev notify.Event, channels []string) {
	if !s.running.Load() || len(channels) == 0 {
		return
	}
	if ev.Time.IsZero() {
		ev.Time = s.now().UTC()
	}
	all, err := s.allChannels(ctx)
	if err != nil {
		s.log.Warn("notify: list channels", "err", err)
		return
	}
	var targets []Channel
	for _, c := range all {
		if c.Enabled && slices.Contains(channels, c.Name) {
			targets = append(targets, c)
		}
	}
	s.deliver(ctx, ev, targets)
}

func (s *Service) deliver(ctx context.Context, ev notify.Event, targets []Channel) {
	if len(targets) == 0 {
		return
	}
	silenced, err := s.silenced(ctx, ev)
	if err != nil {
		s.log.Warn("notify: load silences", "err", err)
	}
	for _, c := range targets {
		if silenced {
			s.record(Notification{Channel: c.Name, Status: StatusSilenced}, ev)
			continue
		}
		s.disp.Enqueue(c.Name, c.ChannelConfig, ev)
	}
}

func (s *Service) silenced(ctx context.Context, ev notify.Event) (bool, error) {
	now := s.now()
	list, err := s.repo.Silences(ctx, now, false)
	if err != nil {
		return false, err
	}
	for i := range list {
		if list[i].Matches(ev, now) {
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) recordResult(r notify.Result) {
	n := Notification{Channel: r.Channel, Status: StatusSent}
	switch {
	case r.Dropped:
		n.Status = StatusDropped
	case r.Err != nil:
		n.Status, n.Error = StatusFailed, truncate(r.Err.Error(), 300)
	}
	s.record(n, r.Event)
}

func (s *Service) record(n Notification, ev notify.Event) {
	n.Time, n.Kind, n.Key, n.State, n.Title = s.now(), ev.Kind, ev.Key, ev.State, truncate(ev.Title, 300)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.repo.AddNotification(ctx, n); err != nil {
		s.log.Warn("record notification", "err", err)
	}
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// IncidentChanged notifies channels that opted into incidents. change is
// "opened" or "resolved". It is called from the detection goroutine and
// does not block on delivery.
func (s *Service) IncidentChanged(change string, inc incidents.Incident) {
	if !s.running.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	all, err := s.allChannels(ctx)
	if err != nil {
		s.log.Warn("notify incident: list channels", "err", err)
		return
	}
	var targets []Channel
	for _, c := range all {
		if c.Enabled && c.Incidents {
			targets = append(targets, c)
		}
	}
	s.deliver(ctx, IncidentEvent(change, inc, s.Link), targets)
}

// IncidentEvent builds the notification for an incident change.
func IncidentEvent(change string, inc incidents.Incident, link func(string) string) notify.Event {
	ev := notify.Event{
		Kind: notify.KindIncident, State: notify.StateFiring, Key: "incident:" + strconv.FormatInt(inc.ID, 10),
		Title: inc.Title, Severity: inc.Severity, Services: inc.Services, IncidentID: inc.ID,
		URL: link("/incidents/" + strconv.FormatInt(inc.ID, 10)), Time: inc.DetectedAt,
		Fields: []notify.Field{{Name: "Started", Value: inc.StartedAt.UTC().Format(time.RFC3339)}},
	}
	if rc := inc.Analysis.RootCause; rc != nil {
		ev.Summary = rc.Summary
		ev.Fields = append(ev.Fields, notify.Field{Name: "Likely root cause", Value: rc.Name + " (" + rc.Confidence + " confidence)"})
	}
	if change == incidents.ChangeReopened {
		ev.Fields = append(ev.Fields, notify.Field{Name: "Reopened", Value: "by hand"})
	}
	if change == incidents.ChangeResolved {
		ev.State = notify.StateResolved
		if inc.ResolvedAt != nil {
			ev.Time = *inc.ResolvedAt
			ev.Fields = append(ev.Fields, notify.Field{Name: "Duration", Value: inc.ResolvedAt.Sub(inc.StartedAt).Round(time.Minute).String()})
		}
	}
	return ev
}

// -------------------------------------------------------------- channels ---

// allChannels returns channels from nex.yaml followed by stored ones.
func (s *Service) allChannels(ctx context.Context) ([]Channel, error) {
	names := slices.Sorted(maps.Keys(s.opts.Config.Channels))
	out := make([]Channel, 0, len(names))
	for _, n := range names {
		out = append(out, Channel{Name: n, ChannelConfig: s.opts.Config.Channels[n], Enabled: true, Source: SourceConfig})
	}
	stored, err := s.repo.Channels(ctx)
	if err != nil {
		return nil, err
	}
	return append(out, stored...), nil
}

// Channels lists every channel with secrets masked.
func (s *Service) Channels(ctx context.Context) ([]Channel, error) {
	all, err := s.allChannels(ctx)
	if err != nil {
		return nil, err
	}
	for i := range all {
		all[i] = all[i].Redacted()
	}
	return all, nil
}

func (s *Service) channel(ctx context.Context, name string) (Channel, error) {
	if c, ok := s.opts.Config.Channels[name]; ok {
		return Channel{Name: name, ChannelConfig: c, Enabled: true, Source: SourceConfig}, nil
	}
	return s.repo.Channel(ctx, name)
}

var errConfigChannel = &ValidationError{errors.New("this channel is defined in nex.yaml; change it there")}

// CreateChannel stores a new channel.
func (s *Service) CreateChannel(ctx context.Context, c Channel) (Channel, error) {
	c.ID, c.Source = 0, SourceAPI
	if err := c.validate(); err != nil {
		return c, err
	}
	if _, ok := s.opts.Config.Channels[c.Name]; ok {
		return c, ErrConflict
	}
	stored, err := s.repo.Channels(ctx)
	if err != nil {
		return c, err
	}
	if len(stored) >= MaxChannels {
		return c, invalid("at most %d channels", MaxChannels)
	}
	if err := s.repo.SaveChannel(ctx, &c, s.now()); err != nil {
		return c, err
	}
	return c.Redacted(), nil
}

// UpdateChannel replaces a stored channel's settings. Secrets sent back
// masked keep their stored value.
func (s *Service) UpdateChannel(ctx context.Context, name string, c Channel) (Channel, error) {
	if _, ok := s.opts.Config.Channels[name]; ok {
		return c, errConfigChannel
	}
	old, err := s.repo.Channel(ctx, name)
	if err != nil {
		return c, err
	}
	c.ID, c.Name, c.Source = old.ID, old.Name, SourceAPI
	c.keepSecrets(old)
	if err := c.validate(); err != nil {
		return c, err
	}
	if err := s.repo.SaveChannel(ctx, &c, s.now()); err != nil {
		return c, err
	}
	return c.Redacted(), nil
}

// DeleteChannel removes a stored channel. Rules naming it skip it.
func (s *Service) DeleteChannel(ctx context.Context, name string) error {
	if _, ok := s.opts.Config.Channels[name]; ok {
		return errConfigChannel
	}
	return s.repo.DeleteChannel(ctx, name)
}

// TestChannel sends a test notification now and returns the delivery error.
func (s *Service) TestChannel(ctx context.Context, name string) error {
	c, err := s.channel(ctx, name)
	if err != nil {
		return err
	}
	ev := notify.Event{
		Kind: notify.KindTest, State: notify.StateFiring, Key: "test:" + name, Severity: notify.SeverityInfo,
		Title: "Test notification from nex", Summary: "If you can read this, the channel \"" + name + "\" works.",
		Source: name, URL: s.Link("/alerts"), Time: s.now().UTC(),
	}
	tctx, cancel := context.WithTimeout(ctx, s.disp.Timeout)
	defer cancel()
	err = s.sender.Send(tctx, c.ChannelConfig, ev)
	n := Notification{Channel: name, Status: StatusSent}
	if err != nil {
		n.Status, n.Error = StatusFailed, truncate(err.Error(), 300)
	}
	s.record(n, ev)
	return err
}

// CheckChannels verifies that every name is a known channel.
func (s *Service) CheckChannels(ctx context.Context, names []string) error {
	all, err := s.allChannels(ctx)
	if err != nil {
		return err
	}
	for _, n := range names {
		if !slices.ContainsFunc(all, func(c Channel) bool { return c.Name == n }) {
			return invalid("channels: unknown channel %q", n)
		}
	}
	return nil
}

// ----------------------------------------------------------------- rules ---

// RuleView is a rule with its live state.
type RuleView struct {
	Rule
	Condition string      `json:"condition"`
	States    []RuleState `json:"states"`
	LastEval  *EvalInfo   `json:"last_eval,omitempty"`
}

func (s *Service) view(r Rule) RuleView {
	v := RuleView{Rule: r, Condition: r.Condition(), States: []RuleState{}}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range s.states[r.ID] {
		v.States = append(v.States, st)
	}
	sort.Slice(v.States, func(i, j int) bool { return v.States[i].Key < v.States[j].Key })
	if e, ok := s.evals[r.ID]; ok {
		v.LastEval = &e
	}
	return v
}

// Rules lists rules with their state.
func (s *Service) Rules(ctx context.Context) ([]RuleView, error) {
	rules, err := s.repo.Rules(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]RuleView, len(rules))
	for i, r := range rules {
		out[i] = s.view(r)
	}
	return out, nil
}

// Rule returns one rule with its state.
func (s *Service) Rule(ctx context.Context, id int64) (RuleView, error) {
	r, err := s.repo.Rule(ctx, id)
	if err != nil {
		return RuleView{}, err
	}
	return s.view(r), nil
}

func (s *Service) checkRule(ctx context.Context, spec *RuleSpec) error {
	if err := spec.normalize(); err != nil {
		return err
	}
	return s.CheckChannels(ctx, spec.Channels)
}

// CreateRule stores a new rule.
func (s *Service) CreateRule(ctx context.Context, spec RuleSpec, enabled bool) (RuleView, error) {
	if err := s.checkRule(ctx, &spec); err != nil {
		return RuleView{}, err
	}
	existing, err := s.repo.Rules(ctx)
	if err != nil {
		return RuleView{}, err
	}
	if len(existing) >= MaxRules {
		return RuleView{}, invalid("at most %d rules", MaxRules)
	}
	r := Rule{RuleSpec: spec, Enabled: enabled}
	if err := s.repo.SaveRule(ctx, &r, s.now()); err != nil {
		return RuleView{}, err
	}
	return s.view(r), nil
}

// UpdateRule replaces a rule. Disabling it resolves its firing series.
func (s *Service) UpdateRule(ctx context.Context, id int64, spec RuleSpec, enabled bool) (RuleView, error) {
	if err := s.checkRule(ctx, &spec); err != nil {
		return RuleView{}, err
	}
	old, err := s.repo.Rule(ctx, id)
	if err != nil {
		return RuleView{}, err
	}
	r := Rule{ID: id, RuleSpec: spec, Enabled: enabled, CreatedAt: old.CreatedAt}
	if err := s.repo.SaveRule(ctx, &r, s.now()); err != nil {
		return RuleView{}, err
	}
	if !enabled {
		s.dropRule(ctx, old)
	}
	return s.view(r), nil
}

// DeleteRule removes a rule, resolving its firing series.
func (s *Service) DeleteRule(ctx context.Context, id int64) error {
	old, err := s.repo.Rule(ctx, id)
	if err != nil {
		return err
	}
	if err := s.repo.DeleteRule(ctx, id); err != nil {
		return err
	}
	s.dropRule(ctx, old)
	return nil
}

// dropRule forgets a rule's series, sending resolved for firing ones.
func (s *Service) dropRule(ctx context.Context, r Rule) {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	if err := s.ensureLoaded(ctx); err != nil {
		s.log.Warn("load alert states", "err", err)
	}
	s.mu.Lock()
	prev := s.states[r.ID]
	delete(s.states, r.ID)
	delete(s.evals, r.ID)
	s.mu.Unlock()
	if len(prev) == 0 {
		return
	}
	if err := s.repo.SaveStates(ctx, r.ID, nil); err != nil {
		s.log.Warn("clear rule state", "rule", r.ID, "err", err)
	}
	now := s.now()
	for _, st := range prev {
		if st.State == StateFiring {
			st.UpdatedAt = now
			s.Notify(ctx, s.ruleEvent(&r, st, notify.StateResolved), r.Channels)
		}
	}
}

// PreviewRule evaluates a spec now without storing it.
func (s *Service) PreviewRule(ctx context.Context, spec RuleSpec) ([]Sample, error) {
	if err := spec.normalize(); err != nil {
		return nil, err
	}
	out, err := evaluate(ctx, s.q, s.opts.Retention, &spec, s.now())
	if err != nil {
		return nil, &ValidationError{fmt.Errorf("evaluate: %w", err)}
	}
	if out == nil {
		out = []Sample{}
	}
	return out, nil
}

// EvaluateRules runs every enabled rule once.
func (s *Service) EvaluateRules(ctx context.Context, now time.Time) {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	if err := s.ensureLoaded(ctx); err != nil {
		// Evaluating without the stored states would re-send "firing".
		if ctx.Err() == nil {
			s.log.Warn("load alert states", "err", err)
		}
		return
	}
	rules, err := s.repo.Rules(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("load alert rules", "err", err)
		}
		return
	}
	for i := range rules {
		if ctx.Err() != nil {
			return
		}
		if rules[i].Enabled {
			s.evalRule(ctx, &rules[i], now)
		}
	}
}

func (s *Service) evalRule(ctx context.Context, r *Rule, now time.Time) {
	ectx, cancel := context.WithTimeout(ctx, 30*time.Second)
	samples, err := evaluate(ectx, s.q, s.opts.Retention, &r.RuleSpec, now)
	cancel()
	info := EvalInfo{At: now.UTC(), Samples: samples}
	if info.Samples == nil {
		info.Samples = []Sample{}
	}
	if err != nil {
		// Keep the current state: a failed query says nothing about the condition.
		info.Error = truncate(err.Error(), 300)
		s.mu.Lock()
		s.evals[r.ID] = info
		s.mu.Unlock()
		if ctx.Err() == nil {
			s.log.Warn("evaluate alert rule", "rule", r.Name, "err", err)
		}
		return
	}
	if len(info.Samples) > 50 { // keep the API response small
		info.Samples = info.Samples[:50]
	}
	s.mu.Lock()
	t := advance(r, s.states[r.ID], samples, now.UTC())
	s.states[r.ID] = t.next
	s.evals[r.ID] = info
	s.mu.Unlock()
	if t.changed {
		if err := s.repo.SaveStates(ctx, r.ID, t.next); err != nil {
			s.log.Warn("save rule state", "rule", r.Name, "err", err)
		}
	}
	for _, st := range t.fired {
		s.log.Info("alert firing", "rule", r.Name, "series", st.Key, "value", st.Value)
		s.Notify(ctx, s.ruleEvent(r, st, notify.StateFiring), r.Channels)
	}
	for _, st := range t.resolved {
		s.log.Info("alert resolved", "rule", r.Name, "series", st.Key)
		s.Notify(ctx, s.ruleEvent(r, st, notify.StateResolved), r.Channels)
	}
}

func (s *Service) ruleEvent(r *Rule, st RuleState, state string) notify.Event {
	title := r.Name
	if st.Key != "" {
		title += " (" + st.Key + ")"
	}
	ev := notify.Event{
		Kind: notify.KindRule, State: state, Key: "rule:" + strconv.FormatInt(r.ID, 10) + ":" + st.Key,
		Title: title, Summary: r.Description, Severity: r.Severity, Source: r.Name,
		URL: s.Link("/alerts"), Time: st.UpdatedAt,
		Fields: []notify.Field{{Name: "Condition", Value: r.Condition()}, {Name: "Value", Value: formatValue(st.Value)}},
	}
	if svc := st.Labels["service"]; svc != "" {
		ev.Services = []string{svc}
	} else if r.Service != "" {
		ev.Services = []string{r.Service}
	}
	if state == notify.StateFiring {
		ev.Fields = append(ev.Fields, notify.Field{Name: "Pending since", Value: st.Since.UTC().Format(time.RFC3339)})
	}
	return ev
}

// FiringAlert is a pending or firing rule series, for the dashboard.
type FiringAlert struct {
	RuleState
	Rule     string `json:"rule"`
	Severity string `json:"severity"`
}

// Firing lists pending and firing series, firing first.
func (s *Service) Firing(ctx context.Context) ([]FiringAlert, error) {
	rules, err := s.repo.Rules(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[int64]Rule{}
	for _, r := range rules {
		byID[r.ID] = r
	}
	out := []FiringAlert{}
	s.mu.Lock()
	for id, states := range s.states {
		r, ok := byID[id]
		if !ok {
			continue
		}
		for _, st := range states {
			out = append(out, FiringAlert{RuleState: st, Rule: r.Name, Severity: r.Severity})
		}
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].State != out[j].State {
			return out[i].State == StateFiring
		}
		return out[i].Since.Before(out[j].Since)
	})
	return out, nil
}

// --------------------------------------------------------------- silences ---

// Silences lists silences; all includes ended ones.
func (s *Service) Silences(ctx context.Context, all bool) ([]Silence, error) {
	return s.repo.Silences(ctx, s.now(), all)
}

// CreateSilence stores a silence. A zero StartsAt means now.
func (s *Service) CreateSilence(ctx context.Context, sil Silence) (Silence, error) {
	sil.ID = 0
	if sil.StartsAt.IsZero() {
		sil.StartsAt = s.now().UTC().Truncate(time.Second)
	}
	if err := sil.validate(); err != nil {
		return sil, err
	}
	n, err := s.repo.CountSilences(ctx, s.now())
	if err != nil {
		return sil, err
	}
	if n >= MaxSilences {
		return sil, invalid("at most %d active silences", MaxSilences)
	}
	err = s.repo.SaveSilence(ctx, &sil, s.now())
	return sil, err
}

// UpdateSilence replaces a silence's matchers and times.
func (s *Service) UpdateSilence(ctx context.Context, id int64, sil Silence) (Silence, error) {
	list, err := s.repo.Silences(ctx, s.now(), true)
	if err != nil {
		return sil, err
	}
	i := slices.IndexFunc(list, func(x Silence) bool { return x.ID == id })
	if i < 0 {
		return sil, ErrNotFound
	}
	sil.ID, sil.CreatedBy, sil.CreatedAt = id, list[i].CreatedBy, list[i].CreatedAt
	if sil.StartsAt.IsZero() {
		sil.StartsAt = list[i].StartsAt
	}
	if err := sil.validate(); err != nil {
		return sil, err
	}
	err = s.repo.SaveSilence(ctx, &sil, s.now())
	return sil, err
}

// DeleteSilence removes a silence.
func (s *Service) DeleteSilence(ctx context.Context, id int64) error {
	return s.repo.DeleteSilence(ctx, id)
}

// Notifications lists the notification log, newest first.
func (s *Service) Notifications(ctx context.Context, limit int) ([]Notification, error) {
	return s.repo.Notifications(ctx, limit)
}
