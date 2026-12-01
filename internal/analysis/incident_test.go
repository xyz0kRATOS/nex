package analysis

import (
	"strings"
	"testing"
)

const base = int64(1_764_000_000)

// The flagship scenario: payments' CPU saturates, then payments starts
// failing, and checkout fails 40s... well, a minute later because it calls it.
func TestDownstreamFailureAfterSaturation(t *testing.T) {
	in := IncidentInput{
		Start: base, End: base + 600,
		Signals: []Signal{
			{Service: "payments", Kind: "cpu_saturation", Start: base, Detail: "CPU at 96% of its limit"},
			{Service: "payments", Kind: "error_rate", Start: base + 60, Value: 0.3, Detail: "error rate 30%"},
			{Service: "checkout", Kind: "error_rate", Start: base + 120, Value: 0.28, Detail: "error rate 28%"},
			{Service: "gateway", Kind: "error_rate", Start: base + 120, Value: 0.27, Detail: "error rate 27%"},
		},
		Edges: []EdgeStat{
			{Parent: "gateway", Child: "checkout", ErrRate: 0.27, BaseErrRate: 0.001},
			{Parent: "checkout", Child: "payments", ErrRate: 0.3, BaseErrRate: 0.001},
		},
		Services: map[string]bool{"gateway": true, "checkout": true, "payments": true},
		Origins: []Origin{
			{Affected: "checkout", Service: "payments", Operation: "POST /charge", Message: "gateway timeout", Traces: 45, Sampled: 50, Downstream: true, Example: "abc"},
			{Affected: "gateway", Service: "payments", Operation: "POST /charge", Message: "gateway timeout", Traces: 40, Sampled: 50, Downstream: true},
		},
	}
	a := AnalyzeIncident(in)
	rc := a.RootCause
	if rc == nil || rc.Name != "payments" || rc.Confidence != "high" {
		t.Fatalf("root cause = %+v\ncandidates = %+v", rc, a.Candidates)
	}
	want := "checkout, gateway are failing because payments started failing 1m earlier, after its CPU at 96% of its limit"
	if !strings.HasPrefix(rc.Summary, want) {
		t.Fatalf("summary = %q\nwant prefix %q", rc.Summary, want)
	}
	n := 0
	for _, r := range rc.Reasons {
		if strings.Contains(r, "start in payments") {
			n++
			if !strings.Contains(r, "in checkout, gateway") || !strings.HasPrefix(r, "90%") {
				t.Errorf("merged origin reason = %q", r)
			}
		}
	}
	if n != 1 {
		t.Errorf("one origin seen from two services should be one reason: %v", rc.Reasons)
	}
	if strings.Join(rc.Others, ",") != "checkout,gateway" {
		t.Errorf("others = %v", rc.Others)
	}
	var exampleTrace bool
	for _, l := range rc.Evidence {
		if l.Type == "trace" && l.Params["id"] == "abc" {
			exampleTrace = true
		}
	}
	if !exampleTrace {
		t.Errorf("evidence lacks the example trace: %+v", rc.Evidence)
	}
	// Timeline: saturation first, then payments errors, then the dependency degradation.
	kinds := []string{}
	for _, e := range a.Timeline {
		kinds = append(kinds, e.Kind+":"+e.Service)
	}
	if kinds[0] != "saturation:payments" || kinds[1] != "anomaly:payments" {
		t.Errorf("timeline = %v", kinds)
	}
	if !strings.Contains(strings.Join(kinds, " "), "dependency:checkout") {
		t.Errorf("timeline lacks checkout → payments degradation: %v", kinds)
	}
}

func TestDeployCausedRegression(t *testing.T) {
	in := IncidentInput{
		Start: base, End: base + 300,
		Signals: []Signal{{Service: "api", Kind: "error_rate", Start: base, Value: 0.4, Detail: "error rate 40%"}},
		Events:  []Event{{TS: base - 120, Kind: "deploy", Service: "api", Title: "v2.3.0"}},
		Origins: []Origin{{Affected: "api", Service: "api", Operation: "GET /items", Message: "nil pointer", Traces: 30, Sampled: 30}},
	}
	a := AnalyzeIncident(in)
	if a.RootCause == nil || a.RootCause.Name != "api" {
		t.Fatalf("got %+v", a.RootCause)
	}
	if a.RootCause.Summary != "api started failing, after deployed (v2.3.0) 2m before its first anomaly." {
		t.Errorf("summary = %q", a.RootCause.Summary)
	}
	if a.Timeline[0].Kind != "deploy" {
		t.Errorf("deploy should open the timeline: %+v", a.Timeline)
	}
}

func TestSlowDatabaseDependency(t *testing.T) {
	in := IncidentInput{
		Start: base, End: base + 300,
		Signals: []Signal{
			{Service: "payments", Kind: "latency", Start: base, Value: 420, Baseline: 14, Detail: "p95 420ms vs a usual 14ms"},
			{Service: "checkout", Kind: "latency", Start: base, Value: 430, Baseline: 25},
		},
		Edges: []EdgeStat{
			{Parent: "checkout", Child: "payments", P95: 425, BaseP95: 16},
			{Parent: "payments", Child: "postgresql:payments", P95: 410, BaseP95: 9},
		},
		Services: map[string]bool{"checkout": true, "payments": true},
	}
	a := AnalyzeIncident(in)
	rc := a.RootCause
	if rc == nil || rc.Name != "postgresql:payments" || rc.Kind != "dependency" || rc.Via != "payments" {
		t.Fatalf("root cause = %+v\ncandidates %+v", rc, a.Candidates)
	}
	if rc.Summary != "checkout slowed down because payments's calls to postgresql:payments slowed down." {
		t.Errorf("summary = %q", rc.Summary)
	}
}

func TestOOMAndRecovery(t *testing.T) {
	in := IncidentInput{
		Start: base, End: base + 900, Resolved: true,
		Signals: []Signal{
			{Service: "worker", Kind: "oom_kill", Start: base, Value: 1},
			{Service: "worker", Kind: "throughput_drop", Start: base + 60},
		},
		Events: []Event{{TS: base + 5, Kind: "oom", Service: "worker", Title: "container killed: out of memory"}},
	}
	a := AnalyzeIncident(in)
	if a.RootCause == nil || a.RootCause.Name != "worker" || !strings.Contains(a.RootCause.Summary, "out of memory") {
		t.Fatalf("got %+v", a.RootCause)
	}
	last := a.Timeline[len(a.Timeline)-1]
	if last.Kind != "recovery" || last.TS != base+900 {
		t.Errorf("last entry = %+v", last)
	}
}

func TestNewErrorUsesTemplateAndLowConfidence(t *testing.T) {
	in := IncidentInput{
		Start: base, End: base + 120,
		Signals:     []Signal{{Service: "api", Kind: "new_error", Start: base, Fingerprint: 77, Detail: "a new error signature appeared 6 times"}},
		ErrorGroups: []ErrorGroup{{Service: "api", Fingerprint: "77", Template: "cache miss for key <*>"}},
	}
	a := AnalyzeIncident(in)
	if a.RootCause == nil || a.RootCause.Name != "api" || a.RootCause.Confidence != "low" {
		t.Fatalf("with no evidence the affected service is a low-confidence cause: %+v", a.RootCause)
	}
	if a.RootCause.Summary != "api started failing." {
		t.Errorf("summary = %q", a.RootCause.Summary)
	}
	if len(a.Timeline) != 1 || !strings.HasPrefix(a.Timeline[0].Detail, "cache miss for key") || a.Timeline[0].Evidence[0].Params["q"] != "service:api fp:77" {
		t.Fatalf("timeline = %+v", a.Timeline)
	}
}

func TestSameMinuteTieAndDur(t *testing.T) {
	in := IncidentInput{Start: base, End: base + 60, Signals: []Signal{
		{Service: "a", Kind: "error_rate", Start: base},
		{Service: "b", Kind: "error_rate", Start: base},
	}}
	a := AnalyzeIncident(in)
	if a.RootCause == nil || a.RootCause.Confidence != "low" {
		t.Fatalf("tie should be low confidence: %+v", a.RootCause)
	}
	if dur(40) != "40s" || dur(180) != "3m" || dur(3900) != "1h 5m" {
		t.Error("dur")
	}
}
