// Package server wires up nex-server: OTLP ingestion (gRPC and HTTP), the
// storage writer and aggregators, the REST API with live tail, and
// background maintenance.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/process"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/tap"

	"github.com/xyz0kRATOS/nex/internal/cli"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/health"
	_ "github.com/xyz0kRATOS/nex/internal/otlpgrpc" // zstd compressor for gRPC ingest
	"github.com/xyz0kRATOS/nex/internal/otlprecv"
	"github.com/xyz0kRATOS/nex/internal/server/ai"
	"github.com/xyz0kRATOS/nex/internal/server/alerts"
	"github.com/xyz0kRATOS/nex/internal/server/api"
	"github.com/xyz0kRATOS/nex/internal/server/audit"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/backup"
	"github.com/xyz0kRATOS/nex/internal/server/incidents"
	"github.com/xyz0kRATOS/nex/internal/server/ingest"
	"github.com/xyz0kRATOS/nex/internal/server/logmetric"
	"github.com/xyz0kRATOS/nex/internal/server/promapi"
	"github.com/xyz0kRATOS/nex/internal/server/query"
	"github.com/xyz0kRATOS/nex/internal/server/quota"
	"github.com/xyz0kRATOS/nex/internal/server/rum"
	"github.com/xyz0kRATOS/nex/internal/server/saved"
	"github.com/xyz0kRATOS/nex/internal/server/slo"
	"github.com/xyz0kRATOS/nex/internal/server/sso"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
	"github.com/xyz0kRATOS/nex/internal/server/uptime"
	"github.com/xyz0kRATOS/nex/internal/version"
	"github.com/xyz0kRATOS/nex/internal/webui"
)

// MaxOTLPBody bounds one decompressed OTLP request.
const MaxOTLPBody = 32 << 20

// App is the nex-server command definition.
var App = cli.App{
	Name:     "nex-server",
	Summary:  "nex observability server",
	Validate: (*config.Config).ValidateServer,
	HealthURL: func(c *config.Config) string {
		return cli.LocalURL(c.Server.HTTP.Listen, c.Server.HTTP.TLS.Enabled(), "/healthz")
	},
	Run:      Run,
	Commands: commands,
}

// Run starts nex-server and blocks until ctx is cancelled.
func Run(ctx context.Context, l config.Loaded, log *slog.Logger) error {
	cfg := l.Config.Server
	proxies, err := config.ParsePrefixes(cfg.HTTP.TrustedProxies)
	if err != nil {
		return fmt.Errorf("server.http.trusted_proxies: %w", err)
	}
	var ssoProv *sso.Provider
	if cfg.Auth.OIDC.Enabled {
		// Single sign-on (docs/sso.md). Discovery waits for the first login,
		// so a provider that is down doesn't stop the server.
		if ssoProv, err = sso.New(cfg.Auth.OIDC, cfg.OIDCRedirectURL(), nil); err != nil {
			return fmt.Errorf("sso: %w", err)
		}
	}
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	// One server per data directory; restore checks for it too.
	lock, err := sqlite.LockDir(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	// meta.db (SQLite) holds the control plane whatever the telemetry
	// backend; the SQLite backend also keeps telemetry in data_dir
	// (docs/storage-backends.md).
	st, err := sqlite.Open(ctx, cfg.DataDir)
	if err != nil {
		return fmt.Errorf("open storage: %w", err)
	}
	defer st.Close()
	meta := st.Meta
	var tel store.TelemetryStore
	switch cfg.Storage.Backend {
	case config.StorageSQLite:
		tel = st
	default:
		return fmt.Errorf("server.storage.backend %q is not implemented", cfg.Storage.Backend)
	}

	au := auth.New(meta)
	if err := au.Bootstrap(ctx, cfg.Auth, log); err != nil {
		return fmt.Errorf("bootstrap auth: %w", err)
	}

	hub := api.NewHub()
	w := store.NewWriter(tel, log.With("component", "writer"))
	w.OnCommit = hub.Publish
	agg := ingest.NewAggregator(tel)
	in := ingest.New(tel, w, agg)
	in.Window.Logs = cfg.Retention.Logs.Std()
	in.Window.Spans = cfg.Retention.Traces.Std()
	in.Window.Points = cfg.Retention.MetricsRaw.Std()
	logMetrics := logmetric.NewRegistry(meta, tel, agg)
	if err := logMetrics.Load(ctx); err != nil {
		return fmt.Errorf("load log metrics: %w", err)
	}
	in.LogMetrics = logMetrics
	limiter := applyLimits(cfg, tel, in, log)
	auditLog := audit.New(meta)
	jb := &jobs{
		s: tel, in: in, agg: agg, au: au, ret: cfg.Retention, log: log.With("component", "jobs"),
		audit: auditLog, auditKeep: cfg.Audit.Retention.Std(),
	}
	// Backups (docs/backup.md) need a backend that can snapshot its files.
	var backups *backup.Runner
	if b, ok := tel.(store.Backupper); ok {
		backups = &backup.Runner{B: b}
	}
	backupJob := newBackupJob(cfg, backups, log.With("component", "backup"))

	engine := query.NewEngine(tel)
	// Optional Claude features (docs/ai.md): off unless enabled with a key.
	var summarizer incidents.Summarizer
	var aiClient *ai.Client
	aiInfo := api.AIInfo{}
	if cfg.AI.Active() {
		aiClient = ai.NewClient(ai.NewMessages(cfg.AI), cfg.AI)
		summarizer = ai.NewSummarizer(aiClient, engine)
		aiInfo = api.AIInfo{Enabled: true, Model: cfg.AI.Model, AutoSummaries: cfg.AI.AutoSummaries}
		log.Info("AI features enabled: incident data is sent to Anthropic", "model", cfg.AI.Model, "auto_summaries", cfg.AI.AutoSummaries)
	}
	var autoSummarizer incidents.Summarizer
	if cfg.AI.AutoSummaries {
		autoSummarizer = summarizer
	}
	incMgr := incidents.NewManager(meta, tel, engine, cfg.Incidents, autoSummarizer, log.With("component", "incidents"))
	var asker api.Asker
	if aiClient != nil {
		asker = ai.NewAsker(aiClient, ai.DataTools{
			Q: engine, Incidents: incMgr.Repo(),
			Retention: query.Retention{Raw: cfg.Retention.MetricsRaw.Std(), OneMinute: cfg.Retention.Metrics1m.Std()},
		}, cfg.AI)
	}
	alertSvc := alerts.New(meta, engine, alerts.Options{
		Config: cfg.Alerts, PublicURL: cfg.HTTP.PublicURL, Log: log.With("component", "alerts"),
		Retention: query.Retention{Raw: cfg.Retention.MetricsRaw.Std(), OneMinute: cfg.Retention.Metrics1m.Std()},
	})
	uptimeSvc := uptime.New(meta, alertSvc, cfg.Alerts.UptimeHistory.Std(), log.With("component", "uptime"))

	var rumH *rum.Handler // browser monitoring, when enabled
	started := time.Now()
	proc, _ := process.NewProcess(int32(os.Getpid())) //nolint:gosec // pids fit
	statusFn := func() map[string]any {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		var rss uint64
		if proc != nil {
			if mi, err := proc.MemoryInfo(); err == nil {
				rss = mi.RSS
			}
		}
		out := map[string]any{
			"version": version.Get(), "uptime_seconds": int64(time.Since(started).Seconds()),
			"storage_bytes": tel.Usage(), "writer": w.Stats(), "ingested": in.Stats(), "aggregator": agg.Stats(),
			"live_tails": hub.Subscribers(), "notifications": alertSvc.Stats(),
			"quotas": limiter.Stats(), "cardinality": tel.Cardinality(10), "backup": backupJob.status(),
			"process": map[string]any{"rss_bytes": rss, "heap_bytes": ms.HeapAlloc, "goroutines": runtime.NumGoroutine()},
		}
		if rumH != nil {
			out["rum"] = rumH.Stats()
		}
		return out
	}

	// Writer runs on its own context so it can drain after listeners stop.
	writerCtx, stopWriter := context.WithCancel(context.WithoutCancel(ctx))
	writerDone := make(chan struct{})
	go func() { w.Run(writerCtx); close(writerDone) }()

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	var wg sync.WaitGroup
	wg.Go(func() { jb.run(runCtx) })
	if cfg.Backup.Enabled && backups != nil {
		wg.Go(func() { backupJob.run(runCtx) })
	}

	if cfg.Alerts.Enabled {
		incMgr.OnChange = alertSvc.IncidentChanged // set before the manager runs
		wg.Go(func() { alertSvc.Run(runCtx) })
		wg.Go(func() { uptimeSvc.Run(runCtx) })
	}
	if cfg.Incidents.Enabled {
		wg.Go(func() { incMgr.Run(runCtx) })
	}

	// --- OTLP/gRPC
	lc := net.ListenConfig{}
	gln, err := lc.Listen(ctx, "tcp", cfg.OTLP.GRPCListen)
	if err != nil {
		stopWriter()
		<-writerDone
		return fmt.Errorf("otlp grpc listen: %w", err)
	}
	gopts := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(MaxOTLPBody),
		// The tap runs on the headers, before the request body is read and
		// decompressed, so unauthenticated clients can't make the server
		// buffer and decode up to MaxOTLPBody. The interceptor stays as a
		// second check (verification is cached, so it costs a map lookup).
		grpc.InTapHandle(ingestAuthTap(au)),
		grpc.UnaryInterceptor(ingestAuthInterceptor(au)),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 20 * time.Second, PermitWithoutStream: true}),
	}
	if tlsCfg := cfg.HTTP.TLS; tlsCfg.Enabled() {
		// OTLP/gRPC uses the same certificate as the HTTP listener.
		creds, err := credentials.NewServerTLSFromFile(tlsCfg.CertFile, tlsCfg.KeyFile)
		if err != nil {
			stopWriter()
			<-writerDone
			return fmt.Errorf("otlp grpc tls: %w", err)
		}
		gopts = append(gopts, grpc.Creds(creds))
	}
	gs := grpc.NewServer(gopts...)
	otlprecv.RegisterGRPC(gs, in)
	wg.Go(func() {
		log.Info("otlp grpc listening", "addr", gln.Addr().String(), "tls", cfg.HTTP.TLS.Enabled())
		if err := gs.Serve(gln); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			log.Error("otlp grpc server", "err", err)
			stop()
		}
	})

	// --- HTTP: health, OTLP/HTTP, API
	reg := health.New(2 * time.Second)
	reg.Add("data_dir", health.DirWritable(cfg.DataDir))
	reg.Add("storage", tel.Ping)
	mux := http.NewServeMux()
	reg.Register(mux)
	otlpMux := http.NewServeMux()
	otlprecv.RegisterHTTP(otlpMux, in, MaxOTLPBody)
	mux.Handle("/v1/", ingestAuthHTTP(au, otlpMux))
	apiSrv := &api.API{
		Engine: engine, Auth: au, Store: tel, Writer: w, Tail: hub, Incidents: incMgr.Repo(),
		Saved: saved.New(meta), SLOs: slo.New(meta, engine), LogMetrics: logMetrics,
		Alerts: alertSvc, Uptime: uptimeSvc,
		Retention: cfg.Retention, SessionTTL: cfg.Auth.SessionTTL.Std(), Status: statusFn,
		Log: log.With("component", "api"), TrustedProxies: proxies,
		IncidentMgr: incMgr, AI: aiInfo, Summarizer: summarizer, Asker: asker, AIRequestsPerHour: cfg.AI.UserRequestsPerHour,
		Audit: auditLog, Config: l.Config, ConfigSource: l.Source,
		Backups: backups,
	}
	if ssoProv != nil {
		apiSrv.SSO, apiSrv.PasswordLoginDisabled = ssoProv, !cfg.Auth.PasswordLoginAllowed()
		log.Info("single sign-on enabled", "issuer", cfg.Auth.OIDC.Issuer, "redirect_url", ssoProv.RedirectURL(),
			"password_login", cfg.Auth.PasswordLoginAllowed())
	}
	if cfg.RUM.Enabled {
		// Browser monitoring (docs/browser.md): /v1/rum takes only browser
		// tokens and is more specific than the OTLP routes under /v1/.
		rumH = rum.New(au, in, cfg.RUM, apiSrv.ClientKey, log.With("component", "rum"))
		mux.Handle(rum.Path, rumH)
		mux.Handle("GET "+webui.RUMPrefix, webui.RUMHandler())
		apiSrv.Browser = api.BrowserInfo{Enabled: true, ScriptPath: webui.RUMScriptPath(), Endpoint: rum.Path}
	}
	apiSrv.Register(mux)
	if pc := cfg.Prometheus; pc.Enabled {
		promapi.New(tel, au, promapi.Retention{Raw: cfg.Retention.MetricsRaw.Std(), OneMinute: cfg.Retention.Metrics1m.Std()},
			promapi.Limits{Timeout: pc.Timeout.Std(), MaxSeries: pc.MaxSeries, MaxPoints: pc.MaxPoints, MaxSamples: pc.MaxSamples, MaxConcurrent: pc.MaxConcurrent},
			log.With("component", "promapi")).Register(mux)
	}

	mux.Handle("/", webui.Handler()) // dashboard; more specific routes above take precedence

	srv := cli.NewHTTPServer(cfg.HTTP.Listen, securityHeaders(mux))
	httpErr := cli.Serve(runCtx, srv, cfg.HTTP.TLS, log)

	// Shutdown: stop accepting telemetry, drain the writer, flush aggregates.
	stop()
	stopped := make(chan struct{})
	go func() { gs.GracefulStop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		gs.Stop()
	}
	wg.Wait()
	stopWriter()
	<-writerDone
	jb.shutdown(context.Background())
	log.Info("storage flushed", "rows_written", w.Stats().RowsWritten)
	return httpErr
}

var errIngestAuth = status.Error(codes.Unauthenticated, "a valid ingest token is required (authorization: Bearer nexi_...)")

// grpcIngestToken extracts the bearer token from gRPC metadata.
func grpcIngestToken(md metadata.MD) string {
	v := md.Get("authorization")
	if len(v) == 0 {
		return ""
	}
	h := strings.TrimSpace(v[0])
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// ingestAuthTap rejects OTLP/gRPC streams without a valid ingest token before
// their message is received.
func ingestAuthTap(au *auth.Auth) tap.ServerInHandle {
	return func(ctx context.Context, info *tap.Info) (context.Context, error) {
		if _, _, err := au.VerifyToken(ctx, grpcIngestToken(info.Header), auth.KindIngest); err != nil {
			return nil, errIngestAuth
		}
		return ctx, nil
	}
}

// ingestAuthInterceptor requires an ingest token on OTLP/gRPC calls.
func ingestAuthInterceptor(au *auth.Auth) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		t, err := au.Verify(ctx, grpcIngestToken(md), auth.KindIngest)
		if err != nil {
			return nil, errIngestAuth
		}
		return handler(quota.WithToken(ctx, quotaToken(t)), req)
	}
}

// ingestAuthHTTP requires an ingest token on OTLP/HTTP requests.
func ingestAuthHTTP(au *auth.Auth, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get("Authorization")
		tok := ""
		if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
			tok = strings.TrimSpace(h[7:])
		}
		t, err := au.Verify(r.Context(), tok, auth.KindIngest)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":16,"message":"a valid ingest token is required (Authorization: Bearer nexi_...)"}`))
			return
		}
		next.ServeHTTP(w, r.WithContext(quota.WithToken(r.Context(), quotaToken(t))))
	})
}

// securityHeaders adds conservative browser security headers.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}
