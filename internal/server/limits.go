package server

import (
	"log/slog"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/ingest"
	"github.com/xyz0kRATOS/nex/internal/server/quota"
	"github.com/xyz0kRATOS/nex/internal/server/store"
)

// applyLimits configures ingest quotas, cardinality caps, attribute limits
// and head sampling (server.limits, server.sampling; docs/scaling.md).
func applyLimits(cfg config.ServerConfig, st store.Dimensions, in *ingest.Ingester, log *slog.Logger) *quota.Limiter {
	l := cfg.Limits
	st.SetLimits(store.Limits{
		MaxResources: l.MaxResources, MaxSeries: l.MaxSeries, MaxSeriesPerMetric: l.MaxSeriesPerMetric,
		ActiveWindow: l.ActiveWindow.Std(),
	})
	in.Attrs = ingest.AttrLimits{MaxAttributes: l.MaxAttributes, MaxValueBytes: int(l.MaxAttributeValueBytes)}
	in.Sampling = ingest.Sampling{Enabled: cfg.Sampling.Enabled, Probability: cfg.Sampling.Probability, KeepErrors: cfg.Sampling.KeepErrors}
	in.Log = log.With("component", "ingest")
	var rates quota.Rates
	rates[quota.Logs] = float64(l.LogsPerSecond)
	rates[quota.Spans] = float64(l.SpansPerSecond)
	rates[quota.Points] = float64(l.PointsPerSecond)
	rates[quota.Bytes] = float64(l.BytesPerSecond)
	in.Quota = quota.New(rates, l.Burst.Std())
	if cfg.Sampling.Enabled {
		log.Info("trace head sampling enabled", "probability", cfg.Sampling.Probability, "keep_errors", cfg.Sampling.KeepErrors)
	}
	return in.Quota
}

// quotaToken carries a verified ingest token's identity and rate overrides
// to the quota check.
func quotaToken(t auth.TokenInfo) quota.Token {
	var o [4]int64
	o[quota.Logs], o[quota.Spans], o[quota.Points], o[quota.Bytes] = t.Rates.Logs, t.Rates.Spans, t.Rates.Points, t.Rates.Bytes
	return quota.Token{ID: t.ID, Name: t.Name, Overrides: o}
}
