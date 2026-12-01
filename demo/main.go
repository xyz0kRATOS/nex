// Command demo is a small multi-service shop used to exercise nex:
//
//	loadgen -> gateway -> checkout -> payments -> (postgres, simulated)
//
// One binary, one role per container (-role or $DEMO_ROLE). Services send
// traces with the OpenTelemetry SDK to $OTEL_EXPORTER_OTLP_ENDPOINT (the nex
// agent) and write JSON logs carrying trace_id/span_id to stdout, which the
// agent's Docker collector picks up and links to the traces.
//
// payments accepts fault injection:
//
//	curl -X POST localhost:8082/fault -d '{"mode":"error","error_rate":0.5}'
//	curl -X POST localhost:8082/fault -d '{"mode":"latency","latency_ms":1500}'
//	curl -X POST localhost:8082/fault -d '{"mode":"none"}'
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

func main() { os.Exit(run()) }

func run() int {
	role := flag.String("role", env("DEMO_ROLE", ""), "gateway | checkout | payments | loadgen")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(&traceHandler{slog.NewJSONHandler(os.Stdout, nil)})

	if *role == "loadgen" {
		loadgen(ctx, log)
		return 0
	}
	shutdown, err := initTracing(ctx, *role)
	if err != nil {
		log.Error("tracing setup failed", "err", err)
		return 1
	}
	defer func() { _ = shutdown(context.Background()) }()

	mux := http.NewServeMux()
	client := &http.Client{Transport: otelhttp.NewTransport(http.DefaultTransport), Timeout: 10 * time.Second}
	switch *role {
	case "gateway":
		mux.HandleFunc("GET /api/checkout", gateway(client, log))
	case "checkout":
		mux.HandleFunc("POST /checkout", checkout(client, log))
	case "payments":
		p := &payments{log: log}
		mux.HandleFunc("POST /charge", p.charge)
		mux.HandleFunc("POST /fault", p.setFault)
		mux.HandleFunc("GET /fault", p.getFault)
	default:
		log.Error("unknown role", "role", *role)
		return 2
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })

	srv := &http.Server{Addr: ":8080", Handler: otelhttp.NewHandler(mux, *role), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Info("service started", "role", *role, "addr", srv.Addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("server failed", "err", err)
		return 1
	}
	return 0
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func initTracing(ctx context.Context, role string) (func(context.Context) error, error) {
	if os.Getenv("OTEL_SERVICE_NAME") == "" {
		_ = os.Setenv("OTEL_SERVICE_NAME", role)
	}
	exp, err := otlptracegrpc.New(ctx) // honours OTEL_EXPORTER_OTLP_ENDPOINT / _INSECURE
	if err != nil {
		return nil, err
	}
	res, err := resource.New(ctx, resource.WithFromEnv(), resource.WithTelemetrySDK(), resource.WithHost())
	if err != nil {
		return nil, err
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp, sdktrace.WithBatchTimeout(2*time.Second)), sdktrace.WithResource(res))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	return tp.Shutdown, nil
}

// traceHandler adds trace_id and span_id from the context to every log line.
type traceHandler struct{ slog.Handler }

func (h *traceHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
	}
	return h.Handler.Handle(ctx, r)
}

func (h *traceHandler) WithAttrs(a []slog.Attr) slog.Handler {
	return &traceHandler{h.Handler.WithAttrs(a)}
}

func (h *traceHandler) WithGroup(n string) slog.Handler { return &traceHandler{h.Handler.WithGroup(n)} }

// ---------------------------------------------------------------- gateway ---

func gateway(client *http.Client, log *slog.Logger) http.HandlerFunc {
	target := env("CHECKOUT_URL", "http://checkout:8080") + "/checkout"
	return func(w http.ResponseWriter, r *http.Request) {
		order := rand.IntN(1_000_000)
		req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, target, nil)
		req.Header.Set("X-Order-Id", strconv.Itoa(order))
		resp, err := client.Do(req)
		if err != nil {
			log.ErrorContext(r.Context(), "checkout unreachable", "order", order, "err", err.Error())
			http.Error(w, "checkout unavailable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 500 {
			log.WarnContext(r.Context(), "checkout failed", "order", order, "status", resp.StatusCode)
			http.Error(w, "checkout failed", http.StatusBadGateway)
			return
		}
		log.InfoContext(r.Context(), "checkout completed", "order", order)
		_, _ = io.WriteString(w, "ok\n")
	}
}

// --------------------------------------------------------------- checkout ---

func checkout(client *http.Client, log *slog.Logger) http.HandlerFunc {
	target := env("PAYMENTS_URL", "http://payments:8080") + "/charge"
	tracer := otel.Tracer("checkout")
	return func(w http.ResponseWriter, r *http.Request) {
		order := r.Header.Get("X-Order-Id")
		_, span := tracer.Start(r.Context(), "reserve inventory")
		time.Sleep(time.Duration(2+rand.IntN(4)) * time.Millisecond)
		span.End()

		req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, target, nil)
		req.Header.Set("X-Order-Id", order)
		resp, err := client.Do(req)
		if err != nil {
			log.ErrorContext(r.Context(), "payment request failed", "order", order, "err", err.Error())
			http.Error(w, "payments unavailable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 500 {
			log.ErrorContext(r.Context(), fmt.Sprintf("payment failed for order %s: status %d", order, resp.StatusCode))
			http.Error(w, "payment failed", http.StatusBadGateway)
			return
		}
		log.InfoContext(r.Context(), "order placed", "order", order)
		_, _ = io.WriteString(w, "ok\n")
	}
}

// --------------------------------------------------------------- payments ---

type fault struct {
	Mode      string  `json:"mode"`       // none | error | latency
	ErrorRate float64 `json:"error_rate"` // for mode=error, 0..1 (default 1)
	LatencyMs int     `json:"latency_ms"` // for mode=latency
}

type payments struct {
	log   *slog.Logger
	mu    sync.Mutex
	fault fault
}

func (p *payments) current() fault {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fault
}

func (p *payments) charge(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	order := r.Header.Get("X-Order-Id")
	f := p.current()

	// Simulated database call: a CLIENT span with db.system, so nex draws a
	// payments -> postgresql edge even though the database isn't instrumented.
	_, db := otel.Tracer("payments").Start(ctx, "SELECT accounts", trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("db.system", "postgresql"), attribute.String("db.name", "payments")))
	dbTime := time.Duration(5+rand.IntN(10)) * time.Millisecond
	if f.Mode == "latency" {
		dbTime += time.Duration(f.LatencyMs) * time.Millisecond
	}
	time.Sleep(dbTime)
	db.End()

	if f.Mode == "latency" && dbTime > time.Second {
		p.log.WarnContext(ctx, "slow query on accounts", "order", order, "duration_ms", dbTime.Milliseconds())
	}
	rate := f.ErrorRate
	if rate == 0 {
		rate = 1
	}
	if f.Mode == "error" && rand.Float64() < rate {
		span := trace.SpanFromContext(ctx)
		// Record it the way instrumented code does: an "exception" span event.
		span.RecordError(errors.New("upstream gateway timeout after 3000ms"), trace.WithStackTrace(true))
		span.SetStatus(codes.Error, "upstream gateway timeout")
		p.log.ErrorContext(ctx, fmt.Sprintf("charge failed for order %s: upstream gateway timeout after 3000ms", order))
		http.Error(w, "gateway timeout", http.StatusInternalServerError)
		return
	}
	p.log.InfoContext(ctx, "charge approved", "order", order)
	_, _ = io.WriteString(w, "approved\n")
}

func (p *payments) setFault(w http.ResponseWriter, r *http.Request) {
	var f fault
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&f); err != nil {
		http.Error(w, `expected {"mode":"none|error|latency","error_rate":0.5,"latency_ms":1500}`, http.StatusBadRequest)
		return
	}
	switch f.Mode {
	case "none", "error", "latency":
	default:
		http.Error(w, "mode must be none, error or latency", http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	p.fault = f
	p.mu.Unlock()
	p.log.Warn("fault injection changed", "mode", f.Mode, "error_rate", f.ErrorRate, "latency_ms", f.LatencyMs)
	p.getFault(w, r)
}

func (p *payments) getFault(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(p.current())
}

// ---------------------------------------------------------------- loadgen ---

func loadgen(ctx context.Context, log *slog.Logger) {
	target := env("GATEWAY_URL", "http://gateway:8080") + "/api/checkout"
	rps, _ := strconv.Atoi(env("DEMO_RPS", "5"))
	if rps <= 0 {
		rps = 5
	}
	client := &http.Client{Timeout: 15 * time.Second}
	tick := time.NewTicker(time.Second / time.Duration(rps))
	defer tick.Stop()
	log.Info("load generator started", "target", target, "rps", rps)
	var ok, failed int
	report := time.NewTicker(30 * time.Second)
	defer report.Stop()
	var mu sync.Mutex
	for {
		select {
		case <-ctx.Done():
			return
		case <-report.C:
			mu.Lock()
			log.Info("load summary", "ok", ok, "failed", failed)
			ok, failed = 0, 0
			mu.Unlock()
		case <-tick.C:
			go func() {
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
				resp, err := client.Do(req)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					failed++
					return
				}
				_ = resp.Body.Close()
				if resp.StatusCode >= 400 {
					failed++
				} else {
					ok++
				}
			}()
		}
	}
}
