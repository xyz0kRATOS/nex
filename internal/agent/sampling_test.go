package agent

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/xyz0kRATOS/nex/internal/agent/pipeline"
	"github.com/xyz0kRATOS/nex/internal/agent/spool"
	"github.com/xyz0kRATOS/nex/internal/config"
)

func TestNewSampler(t *testing.T) {
	sp, err := spool.Open(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pipe := pipeline.New(pipeline.Config{MaxItems: 10, MaxWait: time.Second}, nil, sp, log)
	cfg := config.Default().Agent.Sampling

	off := newSampler(cfg, pipe, log)
	if m, ok := off.Stats().(map[string]any); !ok || m["enabled"] != false {
		t.Errorf("disabled stats = %v", off.Stats())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	off.Run(ctx) // returns once ctx is done

	cfg.Enabled = true
	cfg.Services = map[string]config.ServiceSampling{"payments": {SlowThreshold: config.Duration(time.Millisecond)}}
	on := newSampler(cfg, pipe, log)
	if on.s == nil {
		t.Fatal("sampler not created")
	}
	on.Run(ctx)
	if _, ok := on.Stats().(map[string]any); ok {
		t.Error("enabled sampler should report its own stats")
	}
}
