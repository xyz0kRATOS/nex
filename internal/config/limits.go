package config

import (
	"errors"
	"fmt"
	"time"
)

// LimitsConfig protects the server from floods and cardinality explosions
// (docs/scaling.md). Rates are per ingest token; 0 means unlimited. A token
// can override each rate (`nexctl token update --rate ...`).
type LimitsConfig struct {
	// LogsPerSecond, SpansPerSecond and PointsPerSecond cap records accepted
	// per token per second (metric points count histogram points too).
	LogsPerSecond   int `yaml:"logs_per_second"`
	SpansPerSecond  int `yaml:"spans_per_second"`
	PointsPerSecond int `yaml:"points_per_second"`
	// BytesPerSecond caps uncompressed OTLP bytes per token per second.
	BytesPerSecond ByteSize `yaml:"bytes_per_second"`
	// Burst is how many seconds of each rate a token may send at once.
	Burst Duration `yaml:"burst"`

	// MaxResources caps distinct active resources (service instances,
	// containers, hosts). New ones beyond it share one overflow resource.
	MaxResources int `yaml:"max_resources"`
	// MaxSeries caps distinct active metric series; MaxSeriesPerMetric caps
	// them per metric name. New series beyond either cap are folded into an
	// overflow series labelled otel_metric_overflow="true".
	MaxSeries          int `yaml:"max_series"`
	MaxSeriesPerMetric int `yaml:"max_series_per_metric"`
	// ActiveWindow: resources and series unseen for this long stop counting
	// toward the caps (and leave the in-memory cache).
	ActiveWindow Duration `yaml:"active_window"`
	// MaxAttributes caps attributes stored per log record or span; the rest
	// are dropped. 0 = unlimited.
	MaxAttributes int `yaml:"max_attributes"`
	// MaxAttributeValueBytes truncates longer attribute values (and metric
	// label values). 0 = unlimited.
	MaxAttributeValueBytes ByteSize `yaml:"max_attribute_value_bytes"`
}

// ServerSampling is head sampling of spans that SDKs send straight to the
// server. RED metrics and service edges are computed from every span before
// sampling, so they stay exact.
type ServerSampling struct {
	Enabled bool `yaml:"enabled"`
	// Probability (0..1) of storing a trace, decided from a hash of the trace
	// id so every span of a trace (and every agent) agrees.
	Probability float64 `yaml:"probability"`
	// KeepErrors also stores error spans of traces that were not sampled.
	KeepErrors bool `yaml:"keep_errors"`
}

// AgentSampling is tail-based trace sampling in the agent: spans are held
// per trace for DecisionWait, then the whole trace is kept if any span
// failed or was slow, otherwise with Probability.
type AgentSampling struct {
	Enabled     bool    `yaml:"enabled"`
	Probability float64 `yaml:"probability"`
	// DecisionWait is how long spans of a trace are buffered before deciding.
	DecisionWait Duration `yaml:"decision_wait"`
	// SlowThreshold keeps traces with any span at least this long (0 = off).
	SlowThreshold Duration `yaml:"slow_threshold"`
	// MaxSpans bounds buffered spans; past it the oldest traces are decided early.
	MaxSpans int `yaml:"max_spans"`
	// Services overrides the slow threshold per service.name.
	Services map[string]ServiceSampling `yaml:"services"`
}

// ServiceSampling overrides sampling for one service.
type ServiceSampling struct {
	SlowThreshold Duration `yaml:"slow_threshold"`
}

func defaultLimits() LimitsConfig {
	return LimitsConfig{
		Burst:        Duration(10 * time.Second),
		MaxResources: 10_000, MaxSeries: 100_000, MaxSeriesPerMetric: 20_000,
		ActiveWindow:  Duration(time.Hour),
		MaxAttributes: 128, MaxAttributeValueBytes: 4 << 10,
	}
}

func defaultServerSampling() ServerSampling {
	return ServerSampling{Probability: 0.1, KeepErrors: true}
}

func defaultAgentSampling() AgentSampling {
	return AgentSampling{
		Probability: 0.1, DecisionWait: Duration(10 * time.Second), SlowThreshold: Duration(time.Second),
		MaxSpans: 50_000, Services: map[string]ServiceSampling{},
	}
}

func (l LimitsConfig) validate() error {
	var errs []error
	for _, f := range []struct {
		name string
		v    int64
	}{
		{"logs_per_second", int64(l.LogsPerSecond)},
		{"spans_per_second", int64(l.SpansPerSecond)},
		{"points_per_second", int64(l.PointsPerSecond)},
		{"bytes_per_second", int64(l.BytesPerSecond)},
		{"max_resources", int64(l.MaxResources)},
		{"max_series", int64(l.MaxSeries)},
		{"max_series_per_metric", int64(l.MaxSeriesPerMetric)},
		{"max_attributes", int64(l.MaxAttributes)},
		{"max_attribute_value_bytes", int64(l.MaxAttributeValueBytes)},
	} {
		if f.v < 0 {
			errs = append(errs, fmt.Errorf("server.limits.%s: must not be negative (0 = unlimited)", f.name))
		}
	}
	if b := l.Burst.Std(); b < time.Second || b > time.Hour {
		errs = append(errs, errors.New("server.limits.burst: must be between 1s and 1h"))
	}
	if l.ActiveWindow.Std() < time.Minute {
		errs = append(errs, errors.New("server.limits.active_window: must be at least 1m"))
	}
	if v := l.MaxAttributeValueBytes; v > 0 && v < 64 {
		errs = append(errs, errors.New("server.limits.max_attribute_value_bytes: must be 0 or at least 64"))
	}
	return errors.Join(errs...)
}

func (s ServerSampling) validate() error {
	if s.Probability < 0 || s.Probability > 1 {
		return errors.New("server.sampling.probability: must be between 0 and 1")
	}
	return nil
}

func (s AgentSampling) validate() error {
	var errs []error
	if s.Probability < 0 || s.Probability > 1 {
		errs = append(errs, errors.New("agent.sampling.probability: must be between 0 and 1"))
	}
	if d := s.DecisionWait.Std(); d < time.Second || d > 5*time.Minute {
		errs = append(errs, errors.New("agent.sampling.decision_wait: must be between 1s and 5m"))
	}
	if s.SlowThreshold < 0 {
		errs = append(errs, errors.New("agent.sampling.slow_threshold: must not be negative"))
	}
	if s.MaxSpans < 100 || s.MaxSpans > 10_000_000 {
		errs = append(errs, errors.New("agent.sampling.max_spans: must be between 100 and 10000000"))
	}
	for name, o := range s.Services {
		if o.SlowThreshold < 0 {
			errs = append(errs, fmt.Errorf("agent.sampling.services.%s.slow_threshold: must not be negative", name))
		}
	}
	return errors.Join(errs...)
}
