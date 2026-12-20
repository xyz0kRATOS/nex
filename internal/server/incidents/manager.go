package incidents

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/xyz0kRATOS/nex/internal/analysis"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/detect"
	"github.com/xyz0kRATOS/nex/internal/server/query"
	"github.com/xyz0kRATOS/nex/internal/server/store"
)

const (
	// Lag lets a minute's data reach the rollups (aggregates flush every 15s)
	// before it is evaluated.
	Lag = 90 * time.Second
	// QuietPeriod without anomalies resolves an incident.
	QuietPeriod = 5 * time.Minute
	// reanalyzeEvery bounds how often an unchanged open incident's analysis
	// is recomputed (it samples traces).
	reanalyzeEvery = 2 * time.Minute
	// summarizeEvery bounds Summarizer calls per open incident.
	summarizeEvery = 5 * time.Minute
	// summarizeTimeout bounds one Summarizer call.
	summarizeTimeout = 3 * time.Minute
	// muteWindow is how far back manual resolutions mute their signals.
	muteWindow = 24 * time.Hour
)

// Incident changes reported to Manager.OnChange.
const (
	ChangeOpened   = "opened"
	ChangeResolved = "resolved" // by detection or by hand
	ChangeReopened = "reopened" // by hand
)

// Manager runs detection and maintains incidents.
type Manager struct {
	// OnChange, if set, is called after an incident is opened, resolved or
	// reopened and saved (ChangeOpened, ChangeResolved, ChangeReopened). It
	// runs on the detection goroutine, or the API request's for changes made
	// by hand, so it must return quickly. Set it before Run.
	OnChange func(change string, inc Incident)

	repo       *Repo
	s          ServiceLister
	q          *query.Engine
	cfg        config.IncidentsConfig
	log        *slog.Logger
	summarizer Summarizer
	now        func() time.Time

	mu       sync.Mutex
	lastEval int64
	analyzed map[int64]time.Time
	summed   map[int64]time.Time
	cache    map[int64]map[string]*query.MinuteStats // closed minutes
	openN    int

	// sumQ feeds the background summary worker, so a slow Summarizer never
	// delays detection.
	sumQ chan int64
}

// ServiceLister lists known services (store.TelemetryStore implements it).
type ServiceLister interface {
	ServiceList() []store.ServiceInfo
}

// NewManager builds a manager over the incidents in meta (control-plane
// SQLite, whatever the telemetry backend) and the services in s.
// summarizer may be nil.
func NewManager(meta *sql.DB, s ServiceLister, q *query.Engine, cfg config.IncidentsConfig, summarizer Summarizer, log *slog.Logger) *Manager {
	return &Manager{
		repo: NewRepo(meta), s: s, q: q, cfg: cfg, log: log, summarizer: summarizer, now: time.Now,
		analyzed: map[int64]time.Time{}, summed: map[int64]time.Time{}, cache: map[int64]map[string]*query.MinuteStats{},
		sumQ: make(chan int64, 32),
	}
}

// Repo exposes the incident store (for the API).
func (m *Manager) Repo() *Repo { return m.repo }

// Run evaluates every 30 seconds (acting once per new minute) until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	if m.summarizer != nil {
		done := make(chan struct{})
		go func() { m.RunSummaries(ctx); close(done) }()
		defer func() { <-done }()
	}
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		if err := m.Tick(ctx, m.now()); err != nil && ctx.Err() == nil {
			m.log.Warn("incident detection", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick evaluates the last complete minute before now-Lag, if not done yet.
func (m *Manager) Tick(ctx context.Context, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	end := now.Add(-Lag).Truncate(time.Minute).Unix()
	if end <= m.lastEval {
		return nil
	}
	series, err := m.gather(ctx, end)
	if err != nil {
		return err
	}
	anomalies := detect.Detect(series)
	muted, err := m.repo.mutedSignals(ctx, end-int64(muteWindow/time.Second))
	if err != nil {
		return err
	}
	anomalies = unmuted(anomalies, muted)
	adj, err := m.adjacency(ctx, end)
	if err != nil {
		return err
	}
	open, err := m.repo.open(ctx)
	if err != nil {
		return err
	}
	touched := attach(&open, anomalies, adj, end, now)
	resolved := resolve(open, end)
	m.lastEval = end
	n := 0
	for _, inc := range open {
		if inc.Status == StatusOpen {
			n++
		}
		changed := touched[inc] || resolved[inc]
		if !changed && now.Sub(m.analyzed[inc.ID]) < reanalyzeEvery {
			continue
		}
		opened := inc.ID == 0
		if opened { // get an id before analysis (the summarizer sees it)
			inc.UpdatedAt = now.UTC()
			if err := m.repo.Save(ctx, inc); err != nil {
				return err
			}
		}
		if err := m.analyze(ctx, inc, now); err != nil {
			m.log.Warn("incident analysis", "incident", inc.ID, "err", err)
		}
		inc.UpdatedAt = now.UTC()
		if err := m.repo.Save(ctx, inc); err != nil {
			return err
		}
		m.summarize(inc, now)
		m.analyzed[inc.ID] = now
		if inc.Status == StatusResolved {
			delete(m.analyzed, inc.ID)
			delete(m.summed, inc.ID)
		}
		if opened {
			m.log.Info("incident opened", "id", inc.ID, "title", inc.Title, "severity", inc.Severity)
		} else if resolved[inc] {
			m.log.Info("incident resolved", "id", inc.ID, "title", inc.Title)
		}
		m.notify(opened, resolved[inc], inc)
	}
	m.openN = n
	return nil
}

// notify reports an opened and/or resolved incident to OnChange.
func (m *Manager) notify(opened, resolved bool, inc *Incident) {
	if m.OnChange == nil {
		return
	}
	if opened {
		m.OnChange(ChangeOpened, *inc)
	}
	if resolved {
		m.OnChange(ChangeResolved, *inc)
	}
}

// OpenCount is the number of open incidents after the last evaluation.
func (m *Manager) OpenCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.openN
}

// attach adds anomalies to the open incident they belong to (one on the
// same or a directly connected service) or opens new incidents. It returns
// the incidents it changed.
func attach(open *[]*Incident, anomalies []detect.Anomaly, adj map[string]map[string]bool, end int64, now time.Time) map[*Incident]bool {
	touched := map[*Incident]bool{}
	sort.SliceStable(anomalies, func(i, j int) bool { return anomalies[i].Start < anomalies[j].Start })
	for _, a := range anomalies {
		var inc *Incident
		for _, cand := range *open {
			if cand.Status != StatusOpen {
				continue
			}
			for _, s := range cand.Services {
				if s == a.Service || adj[s][a.Service] {
					inc = cand
					break
				}
			}
			if inc != nil {
				break
			}
		}
		if inc == nil {
			inc = &Incident{
				Status: StatusOpen, Severity: SeverityWarning, StartedAt: unix(a.Start), DetectedAt: now.UTC(),
				Services: []string{}, Signals: []Signal{},
			}
			*open = append(*open, inc)
		}
		touched[inc] = true
		upsertSignal(inc, a, end)
	}
	for inc := range touched {
		refresh(inc)
	}
	return touched
}

func upsertSignal(inc *Incident, a detect.Anomaly, end int64) {
	// Activity is when the condition last occurred, not when it was last
	// reported: a crash or new error stays reported for minutes after.
	last := a.Last
	if last == 0 {
		last = end
	}
	if t := unix(last); t.After(inc.LastActivity) {
		inc.LastActivity = t
	}
	sig := Signal{Signal: analysis.Signal{
		Service: a.Service, Kind: string(a.Kind), Start: a.Start, Value: a.Value,
		Baseline: a.Baseline, Detail: a.Detail, Fingerprint: a.Fingerprint,
	}, LastSeen: last, Peak: a.Value}
	if !slices.Contains(inc.Services, a.Service) {
		inc.Services = append(inc.Services, a.Service)
	}
	for i := range inc.Signals {
		s := &inc.Signals[i]
		if s.key() != sig.key() {
			continue
		}
		s.Start = min(s.Start, sig.Start)
		s.Value, s.Detail, s.LastSeen = sig.Value, sig.Detail, max(s.LastSeen, last)
		if a.Kind == detect.Throughput {
			s.Peak = math.Min(s.Peak, a.Value)
		} else {
			s.Peak = math.Max(s.Peak, a.Value)
		}
		return
	}
	inc.Signals = append(inc.Signals, sig)
}

// refresh recomputes the derived fields: services, start, severity, title.
func refresh(inc *Incident) {
	seen := map[string]bool{}
	inc.Services = inc.Services[:0]
	var first *Signal
	for i := range inc.Signals {
		s := &inc.Signals[i]
		if !seen[s.Service] {
			seen[s.Service] = true
			inc.Services = append(inc.Services, s.Service)
		}
		if first == nil || s.Start < first.Start || (s.Start == first.Start && kindRank[s.Kind] < kindRank[first.Kind]) {
			first = s
		}
		if (s.Kind == string(detect.ErrorRate) && s.Peak >= 0.10) || s.Kind == string(detect.OOM) {
			inc.Severity = SeverityCritical
		}
	}
	sort.Strings(inc.Services)
	if first == nil {
		return
	}
	if t := unix(first.Start); t.Before(inc.StartedAt) || inc.StartedAt.IsZero() {
		inc.StartedAt = t
	}
	inc.Title = analysis.SignalTitle(first.Kind, first.Service)
	if n := len(inc.Services) - 1; n == 1 {
		inc.Title += " and 1 more service"
	} else if n > 1 {
		inc.Title += fmt.Sprintf(" and %d more services", n)
	}
}

// kindRank picks the title among signals starting in the same minute: the
// user-visible symptom first.
var kindRank = map[string]int{
	string(detect.ErrorRate): 0, string(detect.Latency): 1, string(detect.Throughput): 2, string(detect.OOM): 3,
	string(detect.Restart): 4, string(detect.CPU): 5, string(detect.Memory): 6, string(detect.LogErrors): 7,
	string(detect.NewError): 8,
}

// unmuted drops anomalies muted by a manual resolution: same signal, and
// its current run began no later than the incident was resolved by hand.
func unmuted(anomalies []detect.Anomaly, muted map[string]int64) []detect.Anomaly {
	if len(muted) == 0 {
		return anomalies
	}
	out := anomalies[:0:0]
	for _, a := range anomalies {
		k := fmt.Sprintf("%s/%s/%d", a.Service, a.Kind, a.Fingerprint)
		if at, ok := muted[k]; ok && a.Start <= at {
			continue
		}
		out = append(out, a)
	}
	return out
}

// resolve closes incidents quiet for QuietPeriod. Incidents reopened by hand
// are held open until someone resolves them.
func resolve(open []*Incident, end int64) map[*Incident]bool {
	out := map[*Incident]bool{}
	for _, inc := range open {
		if inc.Status == StatusOpen && !inc.HeldOpen && end-inc.LastActivity.Unix() >= int64(QuietPeriod/time.Second) {
			inc.Status = StatusResolved
			t := inc.LastActivity.Add(time.Minute)
			inc.ResolvedAt = &t
			out[inc] = true
		}
	}
	return out
}

// ------------------------------------------------------------- gathering ---

// gather builds every service's detection series ending at minute end.
func (m *Manager) gather(ctx context.Context, end int64) ([]detect.Series, error) {
	n := int64(detect.EvalMinutes + detect.BaselineMinutes)
	from := end - (n-1)*60
	// Minutes older than five minutes are cached: late data is rare and the
	// rollup scan is the expensive part of a run.
	fresh := end - 5*60
	for ts := range m.cache {
		if ts < from || ts >= fresh {
			delete(m.cache, ts)
		}
	}
	missingFrom := fresh
	for ts := from; ts < fresh; ts += 60 {
		if m.cache[ts] == nil {
			missingFrom = ts
			break
		}
	}
	rows, err := m.q.ServiceMinutes(ctx, time.Unix(missingFrom, 0), time.Unix(end+60, 0))
	if err != nil {
		return nil, err
	}
	for ts := missingFrom; ts < fresh; ts += 60 {
		m.cache[ts] = map[string]*query.MinuteStats{}
	}
	for svc, byTS := range rows {
		for ts, st := range byTS {
			if ts < fresh {
				m.cache[ts][svc] = st
			}
		}
	}
	stat := func(svc string, ts int64) *query.MinuteStats {
		if ts < fresh {
			return m.cache[ts][svc]
		}
		return rows[svc][ts]
	}

	// Container saturation (recent minutes only: older ones can't start a
	// new anomaly, and the detector only needs them as context).
	satFrom := end - int64(detect.EvalMinutes)*60
	cpu, err := m.perMinute(ctx, "container.cpu.utilization", "avg", satFrom, end)
	if err != nil {
		return nil, err
	}
	mem, err := m.perMinute(ctx, "container.memory.utilization", "max", satFrom, end)
	if err != nil {
		return nil, err
	}
	events, err := m.q.Events(ctx, time.Unix(from, 0), time.Unix(end+60, 0), "", 1000)
	if err != nil {
		return nil, err
	}
	restarts, ooms := map[string]map[int64]int{}, map[string]map[int64]int{}
	bump := func(mm map[string]map[int64]int, svc string, ts int64) {
		if mm[svc] == nil {
			mm[svc] = map[int64]int{}
		}
		mm[svc][ts/60*60]++
	}
	for _, ev := range events {
		switch {
		case ev.Kind == "oom":
			bump(ooms, ev.Service, ev.Time.Unix())
		case ev.Kind == "die" && crash(ev.Attrs["container.exit_code"]):
			bump(restarts, ev.Service, ev.Time.Unix())
		}
	}

	names := map[string]bool{}
	for _, si := range m.s.ServiceList() {
		names[si.Name] = true
	}
	for svc := range rows {
		names[svc] = true
	}
	var out []detect.Series
	for svc := range names {
		sens, static, p95, ok := m.settings(svc)
		if !ok {
			continue
		}
		var minutes []detect.Minute
		for ts := from; ts <= end; ts += 60 {
			st := stat(svc, ts)
			_, hasCPU := cpu[svc][ts]
			if minutes == nil && st == nil && !hasCPU && restarts[svc][ts] == 0 && ooms[svc][ts] == 0 {
				continue // before the service's first data in the window
			}
			mn := detect.Minute{TS: ts, CPU: math.NaN(), Memory: math.NaN(), Restarts: restarts[svc][ts], OOMKills: ooms[svc][ts]}
			if st != nil {
				mn.Calls, mn.Errors, mn.P95Ms = float64(st.Calls), float64(st.Errors), st.P95
				mn.LogErrors, mn.Fingerprints = st.LogErrors, st.Fingerprints
			}
			if v, ok := cpu[svc][ts]; ok {
				mn.CPU = v
			}
			if v, ok := mem[svc][ts]; ok {
				mn.Memory = v
			}
			minutes = append(minutes, mn)
		}
		if len(minutes) == 0 {
			continue
		}
		out = append(out, detect.Series{Service: svc, Minutes: minutes, Sens: sens, StaticRate: static, P95Ms: p95})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out, nil
}

// crash reports whether a container exit code is a crash (not a clean exit
// or a stop: 0, SIGKILL 137 (usually OOM or `docker stop` timeout), SIGTERM 143).
func crash(code string) bool {
	return code != "" && code != "0" && code != "137" && code != "143"
}

func (m *Manager) settings(svc string) (detect.Sensitivity, float64, float64, bool) {
	sens := detect.Preset(m.cfg.Sensitivity)
	o, ok := m.cfg.Services[svc]
	if !ok {
		return sens, 0, 0, true
	}
	if o.Disabled {
		return sens, 0, 0, false
	}
	if o.Sensitivity != "" {
		sens = detect.Preset(o.Sensitivity)
	}
	return sens, o.ErrorRate, float64(o.P95.Std()) / float64(time.Millisecond), true
}

// perMinute returns service -> minute -> value of a container metric.
func (m *Manager) perMinute(ctx context.Context, metric, agg string, from, end int64) (map[string]map[int64]float64, error) {
	r, err := m.q.Metric(ctx, query.MetricQuery{
		Name: metric, From: time.Unix(from, 0), To: time.Unix(end+60, 0), Step: time.Minute,
		Agg: agg, GroupBy: []string{"service"},
	}, query.Retention{Raw: 365 * 24 * time.Hour, OneMinute: 365 * 24 * time.Hour})
	if err != nil {
		return nil, err
	}
	out := map[string]map[int64]float64{}
	for _, s := range r.Series {
		svc := s.Labels["service"]
		if svc == "" {
			continue
		}
		if out[svc] == nil {
			out[svc] = map[int64]float64{}
		}
		for _, p := range s.Points {
			out[svc][int64(p[0])/60*60] = p[1]
		}
	}
	return out, nil
}

// adjacency is the undirected service graph of the last hour.
func (m *Manager) adjacency(ctx context.Context, end int64) (map[string]map[string]bool, error) {
	edges, err := m.q.Edges(ctx, time.Unix(end-3600, 0), time.Unix(end+60, 0))
	if err != nil {
		return nil, err
	}
	adj := map[string]map[string]bool{}
	link := func(a, b string) {
		if adj[a] == nil {
			adj[a] = map[string]bool{}
		}
		adj[a][b] = true
	}
	for _, e := range edges {
		link(e.Parent, e.Child)
		link(e.Child, e.Parent)
	}
	return adj, nil
}

// analyze gathers the evidence for an incident and explains it.
func (m *Manager) analyze(ctx context.Context, inc *Incident, now time.Time) error {
	start := inc.StartedAt
	end := now
	if inc.ResolvedAt != nil {
		end = *inc.ResolvedAt
	}
	in := analysis.IncidentInput{Start: start.Unix(), End: end.Unix(), Resolved: inc.Status == StatusResolved, Services: map[string]bool{}}
	for _, s := range inc.Signals {
		in.Signals = append(in.Signals, s.Signal)
	}
	for _, si := range m.s.ServiceList() {
		in.Services[si.Name] = true
	}
	affected := map[string]bool{}
	for _, s := range inc.Services {
		affected[s] = true
	}

	// Dependencies of affected services: during the incident vs the hour before.
	during, err := m.q.Edges(ctx, start, end.Add(time.Minute))
	if err != nil {
		return err
	}
	before, err := m.q.Edges(ctx, start.Add(-time.Hour), start)
	if err != nil {
		return err
	}
	base := map[[2]string]query.Edge{}
	for _, e := range before {
		base[[2]string{e.Parent, e.Child}] = e
	}
	for _, e := range during {
		if !affected[e.Parent] && !affected[e.Child] {
			continue
		}
		b := base[[2]string{e.Parent, e.Child}]
		in.Edges = append(in.Edges, analysis.EdgeStat{
			Parent: e.Parent, Child: e.Child, Calls: e.Calls,
			ErrRate: e.ErrorRate, P95: e.P95, BaseErrRate: b.ErrorRate, BaseP95: b.P95,
		})
	}

	events, err := m.q.Events(ctx, start.Add(-30*time.Minute), end.Add(time.Minute), "", 500)
	if err != nil {
		return err
	}
	for _, ev := range events {
		in.Events = append(in.Events, analysis.Event{
			TS: ev.Time.Unix(), Kind: ev.Kind, Service: ev.Service, Title: ev.Title,
			ExitCode: ev.Attrs["container.exit_code"],
		})
	}

	for _, svc := range inc.Services {
		res, err := m.q.ErrorOrigins(ctx, svc, start, end.Add(time.Minute), 50)
		if err != nil {
			return err
		}
		for _, o := range res.Origins {
			in.Origins = append(in.Origins, analysis.Origin{
				Affected: svc, Service: o.Service, Operation: o.Operation, Peer: o.Peer,
				Message: o.Message, Traces: o.Traces, Sampled: res.SampledTraces, Example: o.ExampleTrace, Downstream: o.Downstream,
			})
		}
	}

	groups, err := m.q.TopErrors(ctx, start.Add(-time.Minute), end.Add(time.Minute), "", 50)
	if err != nil {
		return err
	}
	for _, g := range groups {
		if affected[g.Service] {
			in.ErrorGroups = append(in.ErrorGroups, analysis.ErrorGroup{
				Service: g.Service, Fingerprint: g.Fingerprint,
				Template: g.Template, Count: g.Count, FirstSeen: g.FirstSeen.Unix(),
			})
		}
	}

	summary := inc.Analysis.Summary
	inc.Analysis = analysis.AnalyzeIncident(in)
	inc.Analysis.Summary = summary
	return nil
}

// summarize queues the incident for the optional Summarizer, at most every
// few minutes while open and once more on resolution. It never blocks: when
// the queue is full the incident is retried on a later run.
func (m *Manager) summarize(inc *Incident, now time.Time) {
	if m.summarizer == nil {
		return
	}
	if inc.Status == StatusOpen && now.Sub(m.summed[inc.ID]) < summarizeEvery {
		return
	}
	select {
	case m.sumQ <- inc.ID:
		m.summed[inc.ID] = now
	default:
	}
}

// RunSummaries runs queued Summarizer calls one at a time until ctx ends.
func (m *Manager) RunSummaries(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-m.sumQ:
			_ = m.SummarizeNow(ctx, id)
		}
	}
}

// SummarizeNow asks the Summarizer for the incident's summary and stores it.
// Failures are recorded and keep the previous summary.
func (m *Manager) SummarizeNow(ctx context.Context, id int64) error {
	if m.summarizer == nil {
		return errors.New("no summarizer configured")
	}
	inc, err := m.repo.Get(ctx, id)
	if err != nil {
		return err
	}
	sctx, cancel := context.WithTimeout(ctx, summarizeTimeout)
	defer cancel()
	text, err := m.summarizer.Summarize(sctx, inc)
	now := m.now().UTC()
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("incident summarizer", "incident", id, "err", err)
			_ = m.repo.SetAISummary(ctx, id, "", "", err.Error(), now)
		}
		return err
	}
	model := ""
	if mn, ok := m.summarizer.(interface{ Model() string }); ok {
		model = mn.Model()
	}
	return m.repo.SetAISummary(ctx, id, text, model, "", now)
}

// Resolve resolves an open incident by hand. Its signals stay muted until
// they recover (see actions.go).
func (m *Manager) Resolve(ctx context.Context, id int64, actor, note string) (Incident, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inc, err := m.repo.resolveManually(ctx, id, actor, note, m.now().UTC())
	if err != nil {
		return inc, err
	}
	delete(m.analyzed, id)
	m.openN = max(0, m.openN-1)
	m.summarize(&inc, m.now())
	delete(m.summed, id)
	m.log.Info("incident resolved by hand", "id", id)
	m.notify(false, true, &inc)
	return inc, nil
}

// Reopen opens a resolved incident again and holds it open until it is
// resolved by hand.
func (m *Manager) Reopen(ctx context.Context, id int64, actor string) (Incident, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inc, err := m.repo.reopen(ctx, id, actor, m.now().UTC())
	if err != nil {
		return inc, err
	}
	m.openN++
	m.log.Info("incident reopened", "id", id)
	if m.OnChange != nil {
		m.OnChange(ChangeReopened, inc)
	}
	return inc, nil
}
