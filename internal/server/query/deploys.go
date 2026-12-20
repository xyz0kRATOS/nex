package query

import (
	"context"
	"fmt"
	"time"

	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/sketch"
)

// Deploy regression verdicts.
const (
	VerdictRegression = "regression"
	VerdictOK         = "ok"
	VerdictPending    = "pending" // the "after" window hasn't elapsed yet
	VerdictNoData     = "no_data" // too few requests to judge
	minDeployCalls    = 20        // per side
	deployErrAbs      = 0.01      // error rate must rise by at least 1 point...
	deployErrFactor   = 2.0       // ...and at least double
	deployP95Factor   = 1.5       // p95 must grow by 50%...
	deployP95AbsMs    = 20.0      // ...and by at least 20ms
	maxDeployWindow   = 6 * time.Hour
	defaultDeployWin  = 15 * time.Minute
	maxDeploysChecked = 50
)

// REDWindow is a service's request totals over one window.
type REDWindow struct {
	Calls     uint64  `json:"calls"`
	Errors    uint64  `json:"errors"`
	ErrorRate float64 `json:"error_rate"`
	P95       float64 `json:"p95_ms"`
}

// DeployCheck compares a service's RED before and after one deploy.
type DeployCheck struct {
	Event   Event     `json:"event"`
	Before  REDWindow `json:"before"`
	After   REDWindow `json:"after"`
	Verdict string    `json:"verdict"`
	Reasons []string  `json:"reasons,omitempty"`
	// WindowSecs is N: before is [deploy-N, deploy), after is (deploy, deploy+N].
	WindowSecs float64 `json:"window_seconds"`
}

// CompareDeploy judges whether after is a regression over before.
// complete is false while the after window is still running.
func CompareDeploy(before, after REDWindow, complete bool) (string, []string) {
	var reasons []string
	if before.Calls >= minDeployCalls && after.Calls >= minDeployCalls {
		if d := after.ErrorRate - before.ErrorRate; d >= deployErrAbs && after.ErrorRate >= deployErrFactor*before.ErrorRate {
			reasons = append(reasons, fmt.Sprintf("error rate %.2f%% → %.2f%%", before.ErrorRate*100, after.ErrorRate*100))
		}
		if after.P95 >= deployP95Factor*before.P95 && after.P95-before.P95 >= deployP95AbsMs {
			reasons = append(reasons, fmt.Sprintf("p95 %.0fms → %.0fms", before.P95, after.P95))
		}
	}
	switch {
	case len(reasons) > 0:
		// A regression already visible in a partial window is worth flagging.
		return VerdictRegression, reasons
	case !complete:
		return VerdictPending, nil
	case before.Calls < minDeployCalls || after.Calls < minDeployCalls:
		return VerdictNoData, nil
	}
	return VerdictOK, nil
}

// DeployChecks compares RED for window before and after each deploy of
// service in [from, to), newest first (at most 50 deploys).
func (e *Engine) DeployChecks(ctx context.Context, service string, from, to time.Time, window time.Duration, now time.Time) ([]DeployCheck, error) {
	if window <= 0 {
		window = defaultDeployWin
	}
	window = min(max(window, 2*time.Minute), maxDeployWindow).Truncate(time.Minute)
	evs, err := e.Events(ctx, from, to, service, 1000)
	if err != nil {
		return nil, err
	}
	out := []DeployCheck{}
	for _, ev := range evs {
		if ev.Kind != "deploy" {
			continue
		}
		if len(out) >= maxDeploysChecked {
			break
		}
		// The deploy's own minute mixes old and new versions: skip it.
		m := ev.Time.Truncate(time.Minute)
		before, err := e.redWindow(ctx, service, m.Add(-window), m)
		if err != nil {
			return nil, err
		}
		afterStart := m.Add(time.Minute)
		afterEnd := afterStart.Add(window)
		after, err := e.redWindow(ctx, service, afterStart, afterEnd)
		if err != nil {
			return nil, err
		}
		v, reasons := CompareDeploy(before, after, !now.Before(afterEnd))
		out = append(out, DeployCheck{Event: ev, Before: before, After: after, Verdict: v, Reasons: reasons, WindowSecs: window.Seconds()})
	}
	return out, nil
}

func (e *Engine) redWindow(ctx context.Context, service string, from, to time.Time) (REDWindow, error) {
	acc := &redAcc{sk: sketch.New()}
	err := e.redRows(ctx, store.REDServices, redFilter{a: &service}, from, to, time.Minute, func(_ int64, _, _ string, calls, errs uint64, sk *sketch.Sketch) {
		acc.calls += calls
		acc.errors += errs
		acc.sk.Merge(sk)
	})
	if err != nil {
		return REDWindow{}, err
	}
	p := acc.point(time.Time{}, 0)
	return REDWindow{Calls: p.Calls, Errors: p.Errors, ErrorRate: p.ErrorRate, P95: p.P95}, nil
}
