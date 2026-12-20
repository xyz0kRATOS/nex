package agent

import (
	"context"
	"log/slog"
	"time"

	"github.com/xyz0kRATOS/nex/internal/agent/pipeline"
	"github.com/xyz0kRATOS/nex/internal/agent/tailsample"
	"github.com/xyz0kRATOS/nex/internal/config"
)

// traceSampler wraps the optional tail sampler; with sampling off its
// methods do nothing.
type traceSampler struct{ s *tailsample.Sampler }

// newSampler installs tail sampling on pipe when agent.sampling.enabled.
func newSampler(cfg config.AgentSampling, pipe *pipeline.Pipeline, log *slog.Logger) traceSampler {
	if !cfg.Enabled {
		return traceSampler{}
	}
	slow := make(map[string]time.Duration, len(cfg.Services))
	for name, o := range cfg.Services {
		slow[name] = o.SlowThreshold.Std()
	}
	s := tailsample.New(tailsample.Config{
		Probability: cfg.Probability, DecisionWait: cfg.DecisionWait.Std(), SlowThreshold: cfg.SlowThreshold.Std(),
		ServiceSlow: slow, MaxSpans: cfg.MaxSpans,
	}, pipe.AddSampledTraces, log.With("component", "sampling"))
	pipe.SetTraceSampler(s)
	log.Info("tail-based trace sampling enabled", "probability", cfg.Probability, "decision_wait", cfg.DecisionWait,
		"slow_threshold", cfg.SlowThreshold)
	return traceSampler{s}
}

func (t traceSampler) Run(ctx context.Context) {
	if t.s == nil {
		<-ctx.Done()
		return
	}
	t.s.Run(ctx)
}

func (t traceSampler) Stats() any {
	if t.s == nil {
		return map[string]any{"enabled": false}
	}
	return t.s.Stats()
}
