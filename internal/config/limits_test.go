package config

import (
	"strings"
	"testing"
	"time"
)

func TestLimitsAndSamplingValidation(t *testing.T) {
	bad := []struct {
		mut  func(*Config)
		want string
	}{
		{func(c *Config) { c.Server.Limits.LogsPerSecond = -1 }, "server.limits.logs_per_second"},
		{func(c *Config) { c.Server.Limits.Burst = 0 }, "server.limits.burst"},
		{func(c *Config) { c.Server.Limits.ActiveWindow = Duration(time.Second) }, "server.limits.active_window"},
		{func(c *Config) { c.Server.Limits.MaxAttributeValueBytes = 10 }, "max_attribute_value_bytes"},
		{func(c *Config) { c.Server.Sampling.Probability = 1.5 }, "server.sampling.probability"},
		{func(c *Config) { c.Agent.Sampling.Probability = -0.1 }, "agent.sampling.probability"},
		{func(c *Config) { c.Agent.Sampling.DecisionWait = Duration(time.Millisecond) }, "agent.sampling.decision_wait"},
		{func(c *Config) { c.Agent.Sampling.SlowThreshold = -1 }, "agent.sampling.slow_threshold"},
		{func(c *Config) { c.Agent.Sampling.MaxSpans = 1 }, "agent.sampling.max_spans"},
		{func(c *Config) {
			c.Agent.Sampling.Services = map[string]ServiceSampling{"x": {SlowThreshold: -1}}
		}, "agent.sampling.services.x"},
	}
	for _, b := range bad {
		c := Default()
		b.mut(&c)
		err := c.ValidateServer()
		if e := c.ValidateAgent(); e != nil {
			err = e
		}
		if err == nil || !strings.Contains(err.Error(), b.want) {
			t.Errorf("want error mentioning %s, got %v", b.want, err)
		}
	}
	c := Default()
	if c.Server.Sampling.Enabled || c.Agent.Sampling.Enabled {
		t.Error("sampling must default to off")
	}
}

func TestEnvFloat(t *testing.T) {
	c := Default()
	env := map[string]string{"NEX_AGENT_SAMPLING_PROBABILITY": "0.25", "NEX_SERVER_LIMITS_LOGS_PER_SECOND": "500"}
	if err := applyEnv(&c, func(k string) (string, bool) { v, ok := env[k]; return v, ok }); err != nil {
		t.Fatal(err)
	}
	if c.Agent.Sampling.Probability != 0.25 || c.Server.Limits.LogsPerSecond != 500 {
		t.Errorf("env overrides not applied: %v %v", c.Agent.Sampling.Probability, c.Server.Limits.LogsPerSecond)
	}
	env = map[string]string{"NEX_SERVER_SAMPLING_PROBABILITY": "half"}
	if err := applyEnv(&c, func(k string) (string, bool) { v, ok := env[k]; return v, ok }); err == nil {
		t.Error("bad float accepted")
	}
}
