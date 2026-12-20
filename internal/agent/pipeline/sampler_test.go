package pipeline

import (
	"context"
	"testing"
	"time"

	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

type recordingSampler struct{ offered int }

func (r *recordingSampler) Offer(_ context.Context, rs []*tracepb.ResourceSpans) {
	r.offered += len(rs)
}

func TestTraceSamplerIntercepts(t *testing.T) {
	p, _, stop := newPipeline(t, &fakeExporter{}, Config{MaxItems: 10, MaxWait: time.Second})
	defer stop()
	rs := []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{Name: "a"}}}}}}
	smp := &recordingSampler{}
	p.SetTraceSampler(smp)
	if err := p.AddTraces(context.Background(), rs); err != nil {
		t.Fatal(err)
	}
	if smp.offered != 1 || p.Stats().Received["traces"] != 0 {
		t.Fatal("AddTraces must go to the sampler, not the batcher")
	}
	if err := p.AddSampledTraces(context.Background(), rs); err != nil {
		t.Fatal(err)
	}
	if p.Stats().Received["traces"] != 1 {
		t.Fatal("AddSampledTraces must bypass the sampler")
	}
}
