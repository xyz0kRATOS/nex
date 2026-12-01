// Package agent wires up nex-agent. M1 provides the process skeleton and the
// loopback health endpoint; collectors and shipping arrive in M2.
package agent

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/xyz0kRATOS/nex/internal/cli"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/health"
)

// App is the nex-agent command definition.
var App = cli.App{
	Name:     "nex-agent",
	Summary:  "nex telemetry agent",
	Validate: (*config.Config).ValidateAgent,
	HealthURL: func(c *config.Config) string {
		return cli.LocalURL(c.Agent.HealthListen, false, "/healthz")
	},
	Run: Run,
}

// Run starts nex-agent and blocks until ctx is cancelled.
func Run(ctx context.Context, l config.Loaded, log *slog.Logger) error {
	cfg := l.Config.Agent
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	if cfg.Server.Token == "" {
		log.Warn("agent.server.token is empty; the server will reject telemetry once ingestion auth is enabled")
	}

	reg := health.New(2 * time.Second)
	reg.Add("data_dir", health.DirWritable(cfg.DataDir))
	mux := http.NewServeMux()
	reg.Register(mux)

	log.Info("collectors not implemented yet (milestone M2)", "server", cfg.Server.Endpoint)
	return cli.Serve(ctx, cli.NewHTTPServer(cfg.HealthListen, mux), config.TLSConfig{}, log)
}
