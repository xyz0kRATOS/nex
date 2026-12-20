package uptime

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/alerts"
	"github.com/xyz0kRATOS/nex/internal/server/alerts/notify"
)

// Notifier sends notifications (implemented by alerts.Service).
type Notifier interface {
	Notify(ctx context.Context, ev notify.Event, channels []string)
	CheckChannels(ctx context.Context, names []string) error
	Link(path string) string
}

// concurrency bounds probes in flight.
const concurrency = 4

// tick is how often the scheduler looks for due checks.
const tick = 5 * time.Second

// Service schedules checks and serves their state.
type Service struct {
	repo    *repo
	notify  Notifier
	history time.Duration
	log     *slog.Logger
	prober  *prober
	now     func() time.Time

	mu      sync.Mutex
	next    map[int64]time.Time // when each check is due
	running map[int64]bool
}

// New builds the service. history is how long results are kept.
func New(db *sql.DB, n Notifier, history time.Duration, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{
		repo: &repo{db: db}, notify: n, history: history, log: log, prober: newProber(), now: time.Now,
		next: map[int64]time.Time{}, running: map[int64]bool{},
	}
}

// Run runs due checks until ctx ends.
func (s *Service) Run(ctx context.Context) {
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	defer wg.Wait()
	t := time.NewTicker(tick)
	defer t.Stop()
	lastPrune := time.Time{}
	for {
		now := s.now()
		if now.Sub(lastPrune) >= time.Hour {
			if err := s.repo.prune(ctx, now.Add(-s.history)); err != nil && ctx.Err() == nil {
				s.log.Warn("prune uptime results", "err", err)
			}
			lastPrune = now
		}
		checks, err := s.repo.checks(ctx)
		if err != nil && ctx.Err() == nil {
			s.log.Warn("load uptime checks", "err", err)
		}
		for _, c := range s.due(checks, now) {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			wg.Go(func() {
				defer func() { <-sem }()
				s.runCheck(ctx, c)
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// due marks and returns the enabled checks whose interval has elapsed. A
// check never runs twice at once.
func (s *Service) due(checks []Check, now time.Time) []Check {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Check
	for _, c := range checks {
		if !c.Enabled || s.running[c.ID] {
			continue
		}
		next, ok := s.next[c.ID]
		if !ok && !c.LastCheck.IsZero() {
			next = c.LastCheck.Add(c.Interval.Std()) // resume the schedule after a restart
		}
		if now.Before(next) {
			continue
		}
		s.next[c.ID] = now.Add(c.Interval.Std())
		s.running[c.ID] = true
		out = append(out, c)
	}
	return out
}

func (s *Service) runCheck(ctx context.Context, c Check) {
	defer func() {
		s.mu.Lock()
		delete(s.running, c.ID)
		s.mu.Unlock()
	}()
	res := s.prober.probe(ctx, &c.CheckSpec, s.now().UTC())
	if ctx.Err() != nil {
		return // shutting down: the result says nothing about the target
	}
	s.record(ctx, c.ID, res)
}

// record applies a result to the stored check and notifies on changes.
func (s *Service) record(ctx context.Context, id int64, res Result) {
	c, err := s.repo.check(ctx, id) // fresh: it may have been edited meanwhile
	if err != nil || !c.Enabled {
		return
	}
	changes := apply(&c, res)
	if err := s.repo.saveStatus(ctx, &c, res); err != nil {
		s.log.Warn("save uptime result", "check", c.Name, "err", err)
	}
	for _, ch := range changes {
		ev := s.event(&c, ch, res)
		s.log.Info("uptime check "+ch, "check", c.Name)
		s.notify.Notify(ctx, ev, c.Channels)
	}
}

func (s *Service) event(c *Check, change string, res Result) notify.Event {
	id := strconv.FormatInt(c.ID, 10)
	ev := notify.Event{
		Kind: notify.KindUptime, State: notify.StateFiring, Key: "uptime:" + id, Severity: c.Severity,
		Source: c.Name, URL: s.notify.Link("/uptime?check=" + id), Time: res.Time,
		Fields: []notify.Field{{Name: "Target", Value: c.Target}},
	}
	if c.Service != "" {
		ev.Services = []string{c.Service}
	}
	switch change {
	case changeDown:
		ev.Title = c.Name + " is down"
		ev.Summary = res.Error
		ev.Fields = append(ev.Fields, notify.Field{Name: "Consecutive failures", Value: strconv.Itoa(c.Failures)})
	case changeUp:
		ev.State, ev.Title = notify.StateResolved, c.Name+" is up"
		ev.Fields = append(ev.Fields, notify.Field{Name: "Latency", Value: fmt.Sprintf("%.0f ms", res.LatencyMs)})
	case changeCert, changeCertOK:
		ev.Key = "uptime-cert:" + id
		ev.Severity = notify.SeverityWarning
		days := int(math.Floor(c.CertExpiry.Sub(res.Time).Hours() / 24))
		ev.Title = fmt.Sprintf("%s: TLS certificate expires in %d days", c.Name, days)
		if change == changeCertOK {
			ev.State, ev.Title = notify.StateResolved, c.Name+": TLS certificate renewed"
		}
		ev.Fields = append(ev.Fields, notify.Field{Name: "Expires", Value: c.CertExpiry.UTC().Format(time.RFC3339)})
	}
	return ev
}

// ---------------------------------------------------------------- the API ---

// CheckView is a check with recent statistics.
type CheckView struct {
	Check
	Uptime24h *float64 `json:"uptime_24h"` // fraction 0..1; null without results
	Uptime7d  *float64 `json:"uptime_7d"`
	LatencyMs float64  `json:"avg_latency_ms_24h"`
	CertDays  *int     `json:"cert_days_left,omitempty"`
}

func (s *Service) view(ctx context.Context, c Check) (CheckView, error) {
	v := CheckView{Check: c}
	now := s.now()
	d, err := s.repo.summary(ctx, c.ID, now.Add(-24*time.Hour))
	if err != nil {
		return v, err
	}
	w, err := s.repo.summary(ctx, c.ID, now.Add(-7*24*time.Hour))
	if err != nil {
		return v, err
	}
	if d.n > 0 {
		u := float64(d.up) / float64(d.n)
		v.Uptime24h = &u
	}
	if w.n > 0 {
		u := float64(w.up) / float64(w.n)
		v.Uptime7d = &u
	}
	v.LatencyMs = math.Round(d.latencyMs*10) / 10
	if !c.CertExpiry.IsZero() {
		days := int(math.Floor(c.CertExpiry.Sub(now).Hours() / 24))
		v.CertDays = &days
	}
	return v, nil
}

// Checks lists every check with statistics.
func (s *Service) Checks(ctx context.Context) ([]CheckView, error) {
	list, err := s.repo.checks(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]CheckView, 0, len(list))
	for _, c := range list {
		v, err := s.view(ctx, c)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// Check returns one check.
func (s *Service) Check(ctx context.Context, id int64) (CheckView, error) {
	c, err := s.repo.check(ctx, id)
	if err != nil {
		return CheckView{}, err
	}
	return s.view(ctx, c)
}

func (s *Service) validate(ctx context.Context, spec *CheckSpec) error {
	if err := spec.normalize(); err != nil {
		return err
	}
	return s.notify.CheckChannels(ctx, spec.Channels)
}

// Create stores a new check; it runs within a few seconds.
func (s *Service) Create(ctx context.Context, spec CheckSpec, enabled bool) (CheckView, error) {
	if err := s.validate(ctx, &spec); err != nil {
		return CheckView{}, err
	}
	list, err := s.repo.checks(ctx)
	if err != nil {
		return CheckView{}, err
	}
	if len(list) >= MaxChecks {
		return CheckView{}, invalid(fmt.Errorf("at most %d checks", MaxChecks))
	}
	c := Check{CheckSpec: spec, Enabled: enabled}
	if err := s.repo.save(ctx, &c, s.now()); err != nil {
		return CheckView{}, err
	}
	return s.view(ctx, c)
}

// Update replaces a check's settings and reschedules it. Disabling a down
// check (or one with a certificate warning) sends the recovery.
func (s *Service) Update(ctx context.Context, id int64, spec CheckSpec, enabled bool) (CheckView, error) {
	if err := s.validate(ctx, &spec); err != nil {
		return CheckView{}, err
	}
	old, err := s.repo.check(ctx, id)
	if err != nil {
		return CheckView{}, err
	}
	c := old
	c.CheckSpec, c.Enabled = spec, enabled
	if err := s.repo.save(ctx, &c, s.now()); err != nil {
		return CheckView{}, err
	}
	s.mu.Lock()
	delete(s.next, id)
	s.mu.Unlock()
	if !enabled {
		s.resolve(ctx, old)
	}
	return s.view(ctx, c)
}

// Delete removes a check and its results.
func (s *Service) Delete(ctx context.Context, id int64) error {
	old, err := s.repo.check(ctx, id)
	if err != nil {
		return err
	}
	if err := s.repo.delete(ctx, id); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.next, id)
	s.mu.Unlock()
	s.resolve(ctx, old)
	return nil
}

// resolve sends recoveries for a check that stops being monitored.
func (s *Service) resolve(ctx context.Context, c Check) {
	res := Result{Time: s.now().UTC()}
	if c.Status == StatusDown {
		ev := s.event(&c, changeUp, res)
		ev.Title = c.Name + " is no longer monitored"
		ev.Fields = ev.Fields[:1]
		s.notify.Notify(ctx, ev, c.Channels)
	}
	if c.CertAlert {
		s.notify.Notify(ctx, s.event(&c, changeCertOK, res), c.Channels)
	}
}

// Point is one bucket of results for charts.
type Point struct {
	Time      time.Time `json:"time"`
	Checks    int       `json:"checks"`
	Up        float64   `json:"up"`         // fraction of successful probes
	LatencyMs *float64  `json:"latency_ms"` // mean of successful probes; null if none
}

// History returns bucketed results in [from, to) (at most maxPoints
// buckets) and the most recent failures.
func (s *Service) History(ctx context.Context, id int64, from, to time.Time, maxPoints int) ([]Point, []Result, error) {
	if _, err := s.repo.check(ctx, id); err != nil {
		return nil, nil, err
	}
	rows, err := s.repo.results(ctx, id, from, to)
	if err != nil {
		return nil, nil, err
	}
	step := to.Sub(from) / time.Duration(maxPoints)
	step = max(step, time.Minute).Truncate(time.Second)
	type acc struct {
		n, up int
		lat   float64
	}
	var keys []int64
	buckets := map[int64]*acc{}
	failures := []Result{}
	for _, r := range rows {
		k := r.Time.Truncate(step).Unix()
		b := buckets[k]
		if b == nil {
			b = &acc{}
			buckets[k] = b
			keys = append(keys, k)
		}
		b.n++
		if r.OK {
			b.up++
			b.lat += r.LatencyMs
		} else {
			failures = append(failures, r)
		}
	}
	points := make([]Point, 0, len(keys))
	for _, k := range keys { // rows are sorted, so keys are too
		b := buckets[k]
		p := Point{Time: time.Unix(k, 0).UTC(), Checks: b.n, Up: float64(b.up) / float64(b.n)}
		if b.up > 0 {
			l := math.Round(b.lat/float64(b.up)*10) / 10
			p.LatencyMs = &l
		}
		points = append(points, p)
	}
	// Newest failures first, at most 20.
	for i, j := 0, len(failures)-1; i < j; i, j = i+1, j-1 {
		failures[i], failures[j] = failures[j], failures[i]
	}
	if len(failures) > 20 {
		failures = failures[:20]
	}
	return points, failures, nil
}

// Down lists enabled checks that are down, for the firing-alerts view.
func (s *Service) Down(ctx context.Context) ([]Check, error) {
	list, err := s.repo.checks(ctx)
	if err != nil {
		return nil, err
	}
	out := []Check{}
	for _, c := range list {
		if c.Enabled && (c.Status == StatusDown || c.CertAlert) {
			out = append(out, c)
		}
	}
	return out, nil
}

var _ Notifier = (*alerts.Service)(nil)
