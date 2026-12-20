// Package cli provides the command-line skeleton shared by nex binaries:
// flag parsing, config loading and the run / version / config / healthcheck
// subcommands.
package cli

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/logging"
	"github.com/xyz0kRATOS/nex/internal/version"
)

// App describes one binary.
type App struct {
	Name     string
	Summary  string
	Validate func(*config.Config) error
	// HealthURL returns the local URL probed by the "healthcheck" command.
	HealthURL func(*config.Config) string
	Run       func(ctx context.Context, l config.Loaded, log *slog.Logger) error
	// ServiceName, if set, lets the binary run as a Windows service under
	// that name. Services have no console, so logs go to LogFile instead.
	ServiceName string
	LogFile     func(*config.Config) string
	// Commands are extra subcommands, e.g. nex-server backup. They parse
	// their own flags (see ParseArgs and LoadConfig).
	Commands map[string]Command
}

// Command is an extra subcommand. Run gets the arguments other than the
// command name (global flags such as --config included) and returns the
// exit code.
type Command struct {
	// Usage is the one-line synopsis shown in help, e.g. "backup --out FILE".
	Usage   string
	Summary string
	Run     func(args []string, stdout, stderr io.Writer) int
}

// extraCommand finds the first positional argument (skipping --config and
// its value) and returns it with the remaining arguments when it names one
// of app.Commands.
func extraCommand(app App, args []string) (Command, []string, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--config" || a == "-config":
			i++
			continue
		case strings.HasPrefix(a, "-"):
			continue
		}
		c, ok := app.Commands[a]
		if !ok {
			return Command{}, nil, false
		}
		rest := append(append([]string{}, args[:i]...), args[i+1:]...)
		return c, rest, true
	}
	return Command{}, nil, false
}

// ParseArgs parses fs allowing flags before and after positional arguments
// and returns the positional ones.
func ParseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	return parseInterleaved(fs, args)
}

// LoadConfig loads the configuration for a subcommand and checks it with
// validate.
func LoadConfig(path string, validate func(*config.Config) error) (config.Loaded, error) {
	l, err := config.Load(path)
	if err != nil {
		return l, err
	}
	if err := validate(&l.Config); err != nil {
		return l, fmt.Errorf("invalid configuration:\n%w", err)
	}
	return l, nil
}

// Main runs the app with args (excluding the program name) and returns an exit code.
func Main(app App, args []string, stdout, stderr io.Writer) int {
	if c, rest, ok := extraCommand(app, args); ok {
		return c.Run(rest, stdout, stderr)
	}
	fs := flag.NewFlagSet(app.Name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nex.yaml (default: $NEX_CONFIG, ./nex.yaml, then the system path)")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "%s - %s\n\nUsage:\n  %s [--config FILE] [command]\n\n", app.Name, app.Summary, app.Name)
		fmt.Fprintf(stderr, "Commands:\n  run              start (default)\n  version          print build info\n")
		fmt.Fprintf(stderr, "  config print     print the effective config (secrets redacted)\n")
		fmt.Fprintf(stderr, "  config validate  validate the config and exit\n")
		fmt.Fprintf(stderr, "  healthcheck      probe the local health endpoint (for container HEALTHCHECK)\n")
		names := make([]string, 0, len(app.Commands))
		for n := range app.Commands {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			fmt.Fprintf(stderr, "  %-16s %s\n", n, app.Commands[n].Summary)
			if u := app.Commands[n].Usage; u != "" {
				fmt.Fprintf(stderr, "  %-16s   %s %s\n", "", app.Name, u)
			}
		}
		fmt.Fprintf(stderr, "\nFlags:\n")
		fs.PrintDefaults()
	}
	pos, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		return 2
	}

	cmd := "run"
	if len(pos) > 0 {
		cmd = pos[0]
		if cmd == "config" && len(pos) > 1 {
			cmd += " " + pos[1]
		}
	}

	if cmd == "version" {
		fmt.Fprintf(stdout, "%s %s\n", app.Name, version.Get())
		return 0
	}

	loaded, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", app.Name, err)
		return 1
	}
	cfg := &loaded.Config
	validate := func() bool {
		if err := app.Validate(cfg); err != nil {
			fmt.Fprintf(stderr, "%s: invalid configuration:\n%v\n", app.Name, err)
			return false
		}
		return true
	}

	switch cmd {
	case "run":
		if !validate() {
			return 1
		}
		if app.ServiceName != "" && isWindowsService() {
			return runAsService(app, loaded)
		}
		log := logging.New(stderr, cfg.Log)
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		log.Info("starting", "app", app.Name, "version", version.Version, "commit", version.Commit, "config", sourceName(loaded.Source))
		if err := app.Run(ctx, loaded, log); err != nil {
			log.Error("exited with error", "err", err)
			return 1
		}
		log.Info("stopped")
		return 0
	case "config print":
		out, err := cfg.YAML()
		if err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", app.Name, err)
			return 1
		}
		fmt.Fprintf(stdout, "# source: %s\n%s", sourceName(loaded.Source), out)
		return 0
	case "config validate":
		if !validate() {
			return 1
		}
		fmt.Fprintf(stdout, "configuration OK (%s)\n", sourceName(loaded.Source))
		return 0
	case "healthcheck":
		if err := probe(app.HealthURL(cfg)); err != nil {
			fmt.Fprintf(stderr, "unhealthy: %v\n", err)
			return 1
		}
		return 0
	default:
		fmt.Fprintf(stderr, "%s: unknown command %q\n\n", app.Name, cmd)
		fs.Usage()
		return 2
	}
}

// parseInterleaved allows flags before and after positional arguments.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func sourceName(s string) string {
	if s == "" {
		return "defaults + environment"
	}
	return s
}

// LocalURL turns a listen address such as ":8080" or "0.0.0.0:8080" into a
// loopback URL for self-probing.
func LocalURL(listen string, useTLS bool, path string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return ""
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	scheme := "http"
	if useTLS {
		scheme = "https"
	}
	return scheme + "://" + net.JoinHostPort(host, port) + path
}

func probe(url string) error {
	client := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			// The probe only ever targets this process on loopback, where the
			// served certificate is usually issued for the public hostname.
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // loopback self-probe
		},
	}
	resp, err := client.Get(url) //nolint:noctx // short-lived CLI probe with client timeout
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned %s", url, resp.Status)
	}
	return nil
}

// Serve runs srv until ctx is cancelled, then shuts it down gracefully.
func Serve(ctx context.Context, srv *http.Server, t config.TLSConfig, log *slog.Logger) error {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", srv.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", srv.Addr, err)
	}
	log.Info("http listening", "addr", ln.Addr().String(), "tls", t.Enabled())

	errc := make(chan error, 1)
	go func() {
		if t.Enabled() {
			errc <- srv.ServeTLS(ln, t.CertFile, t.KeyFile)
		} else {
			errc <- srv.Serve(ln)
		}
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// NewHTTPServer returns an http.Server with conservative timeouts.
func NewHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
		// WriteTimeout is left unset: live-tail SSE streams are long-lived.
		MaxHeaderBytes: 1 << 20,
	}
}

// runAsService runs the app under the Windows service control manager.
func runAsService(app App, loaded config.Loaded) int {
	w := io.Discard
	if app.LogFile != nil {
		if f, err := logging.NewRotatingFile(app.LogFile(&loaded.Config), 10<<20); err == nil {
			defer f.Close()
			w = f
		}
	}
	log := logging.New(w, loaded.Config.Log)
	log.Info("starting as service", "app", app.Name, "version", version.Version)
	if err := runService(app.ServiceName, func(ctx context.Context) error { return app.Run(ctx, loaded, log) }); err != nil {
		log.Error("service exited with error", "err", err)
		return 1
	}
	return 0
}
