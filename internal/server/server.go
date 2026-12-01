// Package server wires up nex-server. M1 provides the HTTP skeleton with
// health endpoints; ingestion, storage and the query API arrive in M3.
package server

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

// App is the nex-server command definition.
var App = cli.App{
	Name:     "nex-server",
	Summary:  "nex observability server",
	Validate: (*config.Config).ValidateServer,
	HealthURL: func(c *config.Config) string {
		return cli.LocalURL(c.Server.HTTP.Listen, c.Server.HTTP.TLS.Enabled(), "/healthz")
	},
	Run: Run,
}

// Handler builds the server's HTTP routes.
func Handler(h *health.Registry) http.Handler {
	mux := http.NewServeMux()
	h.Register(mux)
	return mux
}

// Run starts nex-server and blocks until ctx is cancelled.
func Run(ctx context.Context, l config.Loaded, log *slog.Logger) error {
	cfg := l.Config.Server
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}

	reg := health.New(2 * time.Second)
	reg.Add("data_dir", health.DirWritable(cfg.DataDir))

	srv := cli.NewHTTPServer(cfg.HTTP.Listen, Handler(reg))
	return cli.Serve(ctx, srv, cfg.HTTP.TLS, log)
}
