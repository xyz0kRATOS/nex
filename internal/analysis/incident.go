package analysis

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// Incident root-cause analysis: rule-based and explainable. Candidates (the
// affected services, the services their failures originate in, and
// uninstrumented dependencies) collect points from independent rules, each
// adding a sentence of evidence:
//
//	error origins   +4 x share of an affected service's failing traces that
//	                start in the candidate (or its calls to a dependency)
//	                +3 x share that start in the affected service itself
//	first anomaly   +2 for the earliest anomaly (+1 each on a tie)
//	graph position  +1.5 when affected services call it and it calls nothing failing
//	recent change   +3 for a deploy in the 30 minutes before its first anomaly,
//	                +2.5 for crash restarts or OOM kills
//	saturation      +2 when CPU/memory saturation began before its errors or slowdown
//	failing calls   +3 when calls from an affected service to an uninstrumented
//	                dependency started failing or slowing down (+1 for a service)
//
// The highest score wins; confidence reflects its size and lead.

// Signal is one anomaly in an incident.
type Signal struct {
	Service     string  `json:"service"`
	Kind        string  `json:"kind"` // detect.Kind values
	Start       int64   `json:"start"`
	Value       float64 `json:"value"`
	Baseline    float64 `json:"baseline"`
	Detail      string  `json:"detail"`
	Fingerprint int64   `json:"fingerprint,omitempty"`
}

// EdgeStat compares a dependency during the incident with before it.
type EdgeStat struct {
	Parent, Child string
	Calls         uint64
	ErrRate, P95  float64
	BaseErrRate   float64
	BaseP95       float64
}

// Event is a deploy or container lifecycle event.
type Event struct {
	TS       int64
	Kind     string // deploy, oom, die, restart, health_status, start
	Service  string
	Title    string
	ExitCode string
}

// Origin is where an affected service's failing traces start (from
// query.ErrorOrigins).
type Origin struct {
	Affected   string
	Service    string
	Operation  string
	Peer       string
	Message    string
	Traces     int
	Sampled    int
	Example    string
	Downstream bool
}

// ErrorGroup is a log signature seen during the incident.
type ErrorGroup struct {
	Service     string
	Fingerprint string
	Template    string
	Count       int64
	FirstSeen   int64
}

// IncidentInput is the evidence gathered for one incident.
type IncidentInput struct {
	Start, End  int64 // unix seconds; End is "now" for an open incident
	Resolved    bool
	Signals     []Signal
	Edges       []EdgeStat
	Services    map[string]bool // instrumented services
	Events      []Event
	Origins     []Origin
	ErrorGroups []ErrorGroup
}

// Link points at evidence in the dashboard.
type Link struct {
	Type   string            `json:"type"` // logs, traces, trace, metric, service, edge
	Label  string            `json:"label"`
	Params map[string]string `json:"params"`
}

// TimelineEntry is one step of the incident's story.
type TimelineEntry struct {
	TS       int64  `json:"ts"`
	Kind     string `json:"kind"` // deploy, restart, oom, health, anomaly, new_error, saturation, dependency, recovery
	Service  string `json:"service,omitempty"`
	Title    string `json:"title"`
	Detail   string `json:"detail,omitempty"`
	Evidence []Link `json:"evidence,omitempty"`
}

// Candidate is a possible root cause with its points.
type Candidate struct {
	Name    string   `json:"name"`
	Via     string   `json:"via,omitempty"` // for dependencies: the service calling it
	Kind    string   `json:"kind"`          // service or dependency
	Score   float64  `json:"score"`
	Reasons []string `json:"reasons"`
}

// RootCause is the conclusion.
type RootCause struct {
	Candidate
	Confidence string   `json:"confidence"` // high, medium, low
	Summary    string   `json:"summary"`
	Evidence   []Link   `json:"evidence"`
	Others     []string `json:"others"` // affected services explained by it
}

// IncidentAnalysis is the explained incident.
type IncidentAnalysis struct {
	Affected   []string        `json:"affected"`
	RootCause  *RootCause      `json:"root_cause,omitempty"`
	Candidates []Candidate     `json:"candidates"`
	Timeline   []TimelineEntry `json:"timeline"`
	// Summary is an optional natural-language summary from a Summarizer.
	Summary string `json:"summary,omitempty"`
}

type cand struct {
	Candidate
	first   int64
	kinds   map[string]bool
	signals bool
}

// AnalyzeIncident builds the root-cause hypothesis and timeline.
func AnalyzeIncident(in IncidentInput) IncidentAnalysis {
	out := IncidentAnalysis{Affected: []string{}, Candidates: []Candidate{}, Timeline: []TimelineEntry{}}
	cands := map[string]*cand{}
	get := func(name, kind, via string) *cand {
		c := cands[name]
		if c == nil {
			c = &cand{Candidate: Candidate{Name: name, Kind: kind, Via: via, Reasons: []string{}}, kinds: map[string]bool{}}
			cands[name] = c
		}
		return c
	}
	affected := map[string]bool{}
	for _, s := range in.Signals {
		c := get(s.Service, "service", "")
		if !c.signals || s.Start < c.first {
			c.first = s.Start
		}
		c.signals = true
		c.kinds[s.Kind] = true
		affected[s.Service] = true
	}
	for s := range affected {
		out.Affected = append(out.Affected, s)
	}
	sort.Strings(out.Affected)
	failing := func(svc string) bool {
		c := cands[svc]
		return c != nil && (c.kinds["error_rate"] || c.kinds["latency"] || c.kinds["log_errors"] || c.kinds["new_error"])
	}

	// 1. Error origins from traces. The same origin seen from several
	// affected services counts once (at its largest share) and is described
	// once, naming them all.
	type originKey struct{ name, rule, via, what string }
	type originAgg struct {
		share    float64
		affected []string
	}
	origins := map[originKey]*originAgg{}
	var originOrder []originKey
	for _, o := range in.Origins {
		if o.Sampled == 0 {
			continue
		}
		if o.Peer != "" && in.Services[o.Peer] {
			continue // a call to an instrumented service: its own spans are the origin
		}
		what := o.Operation
		if o.Message != "" {
			what += ": " + o.Message
		}
		k := originKey{name: o.Service, rule: "own", what: what}
		switch {
		case o.Peer != "":
			k = originKey{name: o.Peer, rule: "peer", via: o.Service, what: what}
		case o.Downstream:
			k.rule = "downstream"
		}
		a := origins[k]
		if a == nil {
			a = &originAgg{}
			origins[k] = a
			originOrder = append(originOrder, k)
		}
		a.share = max(a.share, float64(o.Traces)/float64(o.Sampled))
		if !slices.Contains(a.affected, o.Affected) {
			a.affected = append(a.affected, o.Affected)
		}
	}
	for _, k := range originOrder {
		a := origins[k]
		sort.Strings(a.affected)
		who := strings.Join(a.affected, ", ")
		switch k.rule {
		case "peer":
			c := get(k.name, "dependency", k.via)
			c.Score += 4 * a.share
			c.Reasons = append(c.Reasons, fmt.Sprintf("%s of failing requests in %s start in %s's calls to %s (%s)", pct(a.share), who, k.via, k.name, k.what))
		case "downstream":
			c := get(k.name, "service", "")
			c.Score += 4 * a.share
			c.Reasons = append(c.Reasons, fmt.Sprintf("%s of failing requests in %s start in %s (%s)", pct(a.share), who, k.name, k.what))
		default:
			c := get(k.name, "service", "")
			c.Score += 3 * a.share
			c.Reasons = append(c.Reasons, fmt.Sprintf("%s of its own failing requests start in %s itself (%s)", pct(a.share), k.name, k.what))
		}
	}

	// 2. Who went wrong first.
	var withSignals []*cand
	for _, c := range cands {
		if c.signals {
			withSignals = append(withSignals, c)
		}
	}
	sort.Slice(withSignals, func(i, j int) bool {
		if withSignals[i].first != withSignals[j].first {
			return withSignals[i].first < withSignals[j].first
		}
		return withSignals[i].Name < withSignals[j].Name
	})
	if len(withSignals) > 1 {
		earliest := withSignals[0].first
		var tied []*cand
		for _, c := range withSignals {
			if c.first == earliest {
				tied = append(tied, c)
			}
		}
		if len(tied) == 1 {
			next := withSignals[1]
			tied[0].Score += 2
			tied[0].Reasons = append(tied[0].Reasons, fmt.Sprintf("its first anomaly came %s before %s's", dur(next.first-earliest), next.Name))
		} else {
			for _, c := range tied {
				c.Score++
				c.Reasons = append(c.Reasons, "its first anomaly came in the same minute as the others'")
			}
		}
	}

	// 3. Position in the dependency graph.
	callees := map[string][]string{}
	callers := map[string][]string{}
	for _, e := range in.Edges {
		callees[e.Parent] = append(callees[e.Parent], e.Child)
		callers[e.Child] = append(callers[e.Child], e.Parent)
	}
	for _, c := range withSignals {
		var affectedCallers []string
		for _, p := range callers[c.Name] {
			if affected[p] {
				affectedCallers = append(affectedCallers, p)
			}
		}
		callsFailing := false
		for _, ch := range callees[c.Name] {
			if failing(ch) || degraded(edgeFor(in, c.Name, ch)) != "" {
				callsFailing = true
			}
		}
		if len(affectedCallers) > 0 && !callsFailing {
			sort.Strings(affectedCallers)
			c.Score += 1.5
			c.Reasons = append(c.Reasons, fmt.Sprintf("%s call it, and nothing it calls is failing", strings.Join(affectedCallers, ", ")))
		}
	}

	// 4. Recent changes.
	deployed := map[string]bool{}
	for _, ev := range in.Events { // newest deploy wins if events are newest first
		c := cands[ev.Service]
		if c == nil || !c.signals || deployed[c.Name] {
			continue
		}
		if ev.Kind == "deploy" && ev.TS <= c.first+60 && ev.TS >= c.first-30*60 {
			deployed[c.Name] = true
			c.Score += 3
			c.Reasons = append(c.Reasons, fmt.Sprintf("it was deployed (%s) %s before its first anomaly", ev.Title, dur(max(0, c.first-ev.TS))))
		}
	}
	for _, c := range withSignals {
		if c.kinds["restart"] || c.kinds["oom_kill"] {
			c.Score += 2.5
			what := "a container crashed and restarted"
			if c.kinds["oom_kill"] {
				what = "a container was killed for running out of memory"
			}
			c.Reasons = append(c.Reasons, what)
		}
	}

	// 5. Saturation before the symptoms.
	for _, c := range withSignals {
		var satStart, symStart int64 = -1, -1
		var satDetail string
		for _, s := range in.Signals {
			if s.Service != c.Name {
				continue
			}
			switch s.Kind {
			case "cpu_saturation", "memory_saturation":
				if satStart < 0 || s.Start < satStart {
					satStart, satDetail = s.Start, s.Detail
				}
			case "error_rate", "latency", "log_errors":
				if symStart < 0 || s.Start < symStart {
					symStart = s.Start
				}
			}
		}
		if satStart >= 0 && (symStart < 0 || satStart <= symStart+60) {
			c.Score += 2
			when := ""
			if symStart >= 0 {
				when = fmt.Sprintf(", %s before its errors or slowdown", dur(max(0, symStart-satStart)))
			}
			c.Reasons = append(c.Reasons, satDetail+when)
		}
	}

	// 6. Calls that started failing or slowing down.
	for _, e := range in.Edges {
		if !affected[e.Parent] {
			continue
		}
		d := degraded(&e)
		if d == "" {
			continue
		}
		bad := "calls from " + e.Parent + " " + d
		if in.Services[e.Child] {
			c := get(e.Child, "service", "")
			c.Score++
			c.Reasons = append(c.Reasons, bad)
		} else {
			c := get(e.Child, "dependency", e.Parent)
			c.Score += 3
			c.Reasons = append(c.Reasons, bad)
		}
	}

	// No rule fired: fall back to where the anomalies first appeared.
	scored := false
	for _, c := range cands {
		scored = scored || c.Score > 0
	}
	if !scored && len(withSignals) > 0 {
		c := withSignals[0]
		c.Score = 0.5
		c.Reasons = append(c.Reasons, "it is where the anomalies appeared, and no other evidence points elsewhere")
	}

	// Rank.
	for _, c := range cands {
		c.Score = float64(int(c.Score*10+0.5)) / 10
		out.Candidates = append(out.Candidates, c.Candidate)
	}
	sort.Slice(out.Candidates, func(i, j int) bool {
		if out.Candidates[i].Score != out.Candidates[j].Score {
			return out.Candidates[i].Score > out.Candidates[j].Score
		}
		return out.Candidates[i].Name < out.Candidates[j].Name
	})
	if len(out.Candidates) > 0 && out.Candidates[0].Score > 0 {
		top := out.Candidates[0]
		rc := &RootCause{Candidate: top, Evidence: []Link{}, Others: []string{}}
		lead := top.Score
		if len(out.Candidates) > 1 {
			lead -= out.Candidates[1].Score
		}
		switch {
		case top.Score >= 5 && lead >= 2:
			rc.Confidence = "high"
		case top.Score >= 3:
			rc.Confidence = "medium"
		default:
			rc.Confidence = "low"
		}
		for _, a := range out.Affected {
			if a != top.Name && a != top.Via {
				rc.Others = append(rc.Others, a)
			}
		}
		rc.Summary = summarize(rc, cands, in)
		rc.Evidence = rootEvidence(rc, in)
		out.RootCause = rc
	}
	out.Timeline = timeline(in, cands)
	return out
}

func symptomVerb(c *cand, plural bool) string {
	switch {
	case c != nil && c.kinds["error_rate"]:
		if plural {
			return "are failing"
		}
		return "is failing"
	case c != nil && c.kinds["latency"]:
		if plural {
			return "slowed down"
		}
		return "slowed down"
	case c != nil && c.kinds["throughput_drop"]:
		if plural {
			return "lost traffic"
		}
		return "lost traffic"
	}
	if plural {
		return "are affected"
	}
	return "is affected"
}

func rootVerb(c *cand) string {
	switch {
	case c == nil:
		return "started failing"
	case c.kinds["error_rate"] || c.kinds["new_error"] || c.kinds["log_errors"]:
		return "started failing"
	case c.kinds["latency"]:
		return "slowed down"
	case c.kinds["oom_kill"]:
		return "ran out of memory"
	case c.kinds["restart"]:
		return "crashed"
	case c.kinds["cpu_saturation"] || c.kinds["memory_saturation"]:
		return "saturated"
	}
	return "started misbehaving"
}

// summarize writes the one-sentence explanation.
func summarize(rc *RootCause, cands map[string]*cand, in IncidentInput) string {
	others := rc.Others
	var lead *cand
	earliestOther := int64(-1)
	for _, o := range others {
		if c := cands[o]; c != nil && c.signals {
			if earliestOther < 0 || c.first < earliestOther {
				earliestOther, lead = c.first, c
			}
		}
	}
	subject := strings.Join(others, ", ")
	cause := causeClause(rc, cands)
	if rc.Kind == "dependency" {
		verb := "fail or slow down"
		for _, e := range in.Edges {
			if e.Parent == rc.Via && e.Child == rc.Name && e.ErrRate < 0.05 {
				verb = "slowed down"
			}
		}
		if e := edgeFor(in, rc.Via, rc.Name); e != nil && e.ErrRate >= 0.05 {
			verb = "are failing"
		}
		if len(others) == 0 {
			return fmt.Sprintf("%s %s because its calls to %s %s.", rc.Via, symptomVerb(cands[rc.Via], false), rc.Name, verb)
		}
		return fmt.Sprintf("%s %s because %s's calls to %s %s.", subject, symptomVerb(lead, len(others) > 1), rc.Via, rc.Name, verb)
	}
	root := cands[rc.Name]
	if len(others) == 0 {
		s := fmt.Sprintf("%s %s", rc.Name, rootVerb(root))
		if cause != "" {
			s += ", " + cause
		}
		return s + "."
	}
	when := ""
	if root != nil && root.signals && earliestOther >= 0 && earliestOther > symptomStart(in, root) {
		when = " " + dur(earliestOther-symptomStart(in, root)) + " earlier"
	}
	s := fmt.Sprintf("%s %s because %s %s%s", subject, symptomVerb(lead, len(others) > 1), rc.Name, rootVerb(root), when)
	if cause != "" {
		s += ", " + cause
	}
	return s + "."
}

// causeClause picks the strongest underlying cause among the root's reasons.
func causeClause(rc *RootCause, cands map[string]*cand) string {
	c := cands[rc.Name]
	if c == nil {
		return ""
	}
	for _, r := range rc.Reasons {
		switch {
		case strings.HasPrefix(r, "it was deployed"):
			return "after " + strings.TrimPrefix(r, "it was ")
		case strings.HasPrefix(r, "a container"):
			return "after " + r
		case strings.HasPrefix(r, "CPU at") || strings.HasPrefix(r, "memory at"):
			cause, _, _ := strings.Cut(r, ", ")
			return "after its " + cause
		}
	}
	return ""
}

// degraded describes how a dependency got worse, or returns "".
func degraded(e *EdgeStat) string {
	switch {
	case e == nil:
		return ""
	case e.ErrRate >= 0.05 && e.ErrRate >= 5*e.BaseErrRate:
		return fmt.Sprintf("fail %s of the time (usually %s)", pct(e.ErrRate), pct(e.BaseErrRate))
	case e.BaseP95 > 0 && e.P95 >= 2*e.BaseP95 && e.P95-e.BaseP95 >= 50:
		return fmt.Sprintf("take %s at p95 (usually %s)", ms2(e.P95), ms2(e.BaseP95))
	}
	return ""
}

// symptomStart is when a service first showed errors or slowness (or any
// anomaly when it had none of those).
func symptomStart(in IncidentInput, c *cand) int64 {
	start := int64(-1)
	for _, s := range in.Signals {
		if s.Service == c.Name && (s.Kind == "error_rate" || s.Kind == "latency" || s.Kind == "log_errors" || s.Kind == "new_error") && (start < 0 || s.Start < start) {
			start = s.Start
		}
	}
	if start < 0 {
		return c.first
	}
	return start
}

func edgeFor(in IncidentInput, parent, child string) *EdgeStat {
	for i := range in.Edges {
		if in.Edges[i].Parent == parent && in.Edges[i].Child == child {
			return &in.Edges[i]
		}
	}
	return nil
}

func window(in IncidentInput) map[string]string {
	return map[string]string{"from": fmt.Sprint((in.Start - 5*60) * 1000), "to": fmt.Sprint((in.End + 60) * 1000)}
}

func with(m map[string]string, kv ...string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

func rootEvidence(rc *RootCause, in IncidentInput) []Link {
	w := window(in)
	var links []Link
	svc := rc.Name
	if rc.Kind == "dependency" {
		svc = rc.Via
		links = append(links, Link{Type: "edge", Label: rc.Via + " → " + rc.Name, Params: with(w, "parent", rc.Via, "child", rc.Name)})
	}
	links = append(links,
		Link{Type: "service", Label: svc, Params: with(w, "name", svc)},
		Link{Type: "logs", Label: svc + " warnings and errors", Params: with(w, "q", "service:"+svc+" level:>=warn")},
		Link{Type: "traces", Label: "failing traces through " + svc, Params: with(w, "service", svc, "errors", "1")},
	)
	seen := map[string]bool{}
	for _, o := range in.Origins {
		if o.Example != "" && (o.Service == svc || o.Peer == rc.Name) && !seen[o.Example] {
			seen[o.Example] = true
			links = append(links, Link{Type: "trace", Label: "example failing trace", Params: map[string]string{"id": o.Example}})
		}
	}
	return links
}

var kindTitle = map[string]string{
	"error_rate":        "Errors rose in %s",
	"latency":           "%s slowed down",
	"throughput_drop":   "Traffic to %s dropped",
	"log_errors":        "Error logs surged in %s",
	"new_error":         "New error in %s",
	"cpu_saturation":    "%s CPU saturated",
	"memory_saturation": "%s memory saturated",
	"restart":           "%s crashed and restarted",
	"oom_kill":          "%s ran out of memory",
}

// SignalTitle names an anomaly, e.g. "Errors rose in payments".
func SignalTitle(kind, service string) string {
	if f, ok := kindTitle[kind]; ok {
		return fmt.Sprintf(f, service)
	}
	return service + ": " + kind
}

func timeline(in IncidentInput, cands map[string]*cand) []TimelineEntry {
	w := window(in)
	out := []TimelineEntry{}
	for _, ev := range in.Events {
		if ev.TS < in.Start-30*60 || ev.TS > in.End+60 {
			continue
		}
		e := TimelineEntry{TS: ev.TS, Service: ev.Service, Detail: ev.Title}
		switch {
		case ev.Kind == "deploy":
			e.Kind, e.Title = "deploy", "Deploy of "+orDash(ev.Service)
		case ev.Kind == "oom":
			e.Kind, e.Title = "oom", ev.Service+" container killed: out of memory"
		case ev.Kind == "die" && ev.ExitCode != "" && ev.ExitCode != "0":
			e.Kind, e.Title = "restart", fmt.Sprintf("%s container exited with code %s", ev.Service, ev.ExitCode)
		case ev.Kind == "restart":
			e.Kind, e.Title = "restart", ev.Service+" container restarted"
		case ev.Kind == "health_status" && strings.Contains(ev.Title, "unhealthy"):
			e.Kind, e.Title = "health", ev.Service+" container unhealthy"
		default:
			continue
		}
		e.Evidence = []Link{{Type: "service", Label: ev.Service, Params: with(w, "name", ev.Service)}}
		out = append(out, e)
	}
	templates := map[string]string{}
	for _, g := range in.ErrorGroups {
		templates[g.Service+"/"+g.Fingerprint] = g.Template
	}
	for _, s := range in.Signals {
		title := SignalTitle(s.Kind, s.Service)
		e := TimelineEntry{TS: s.Start, Kind: "anomaly", Service: s.Service, Title: title, Detail: s.Detail}
		logs := Link{Type: "logs", Label: "warnings and errors", Params: with(w, "q", "service:"+s.Service+" level:>=warn")}
		switch s.Kind {
		case "error_rate", "log_errors":
			e.Evidence = []Link{logs, {Type: "traces", Label: "failing traces", Params: with(w, "service", s.Service, "errors", "1")}}
		case "latency":
			e.Evidence = []Link{{Type: "traces", Label: "slowest traces", Params: with(w, "service", s.Service, "sort", "duration")}}
		case "throughput_drop":
			e.Evidence = []Link{{Type: "service", Label: s.Service, Params: with(w, "name", s.Service)}}
		case "new_error":
			fp := fmt.Sprint(s.Fingerprint)
			e.Kind = "new_error"
			if t := templates[s.Service+"/"+fp]; t != "" {
				e.Detail = t + " (" + s.Detail + ")"
			}
			e.Evidence = []Link{{Type: "logs", Label: "these log lines", Params: with(w, "q", "service:"+s.Service+" fp:"+fp)}}
		case "cpu_saturation":
			e.Kind = "saturation"
			e.Evidence = []Link{{Type: "metric", Label: "container CPU", Params: with(w, "name", "container.cpu.utilization", "service", s.Service)}}
		case "memory_saturation":
			e.Kind = "saturation"
			e.Evidence = []Link{{Type: "metric", Label: "container memory", Params: with(w, "name", "container.memory.utilization", "service", s.Service)}}
		case "restart", "oom_kill":
			e.Kind = map[string]string{"restart": "restart", "oom_kill": "oom"}[s.Kind]
			e.Evidence = []Link{{Type: "service", Label: s.Service, Params: with(w, "name", s.Service)}}
		}
		out = append(out, e)
	}
	// Failing or slowing dependencies, placed at the callee's first anomaly
	// (or the incident start for uninstrumented ones).
	for _, e := range in.Edges {
		if c := cands[e.Parent]; c == nil || !c.signals {
			continue
		}
		detail := degraded(&e)
		if detail == "" {
			continue
		}
		detail = "calls " + detail
		ts := in.Start
		if c := cands[e.Child]; c != nil && c.signals {
			ts = symptomStart(in, c)
		}
		out = append(out, TimelineEntry{
			TS: ts, Kind: "dependency", Service: e.Parent,
			Title: fmt.Sprintf("%s → %s calls degraded", e.Parent, e.Child), Detail: detail,
			Evidence: []Link{{Type: "edge", Label: e.Parent + " → " + e.Child, Params: with(w, "parent", e.Parent, "child", e.Child)}},
		})
	}
	if in.Resolved {
		out = append(out, TimelineEntry{TS: in.End, Kind: "recovery", Title: "Recovered", Detail: "no anomalies for 5 minutes"})
	}
	order := map[string]int{"deploy": 0, "restart": 1, "oom": 1, "health": 2, "saturation": 3, "anomaly": 4, "new_error": 5, "dependency": 6, "recovery": 9}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].TS != out[j].TS {
			return out[i].TS < out[j].TS
		}
		return order[out[i].Kind] < order[out[j].Kind]
	})
	return out
}

func orDash(s string) string {
	if s == "" {
		return "–"
	}
	return s
}

// dur renders a gap in seconds like "40s", "3m" or "1h 5m".
func dur(secs int64) string {
	d := time.Duration(secs) * time.Second
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", secs)
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
}
