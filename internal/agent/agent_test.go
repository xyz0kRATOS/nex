package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpgrpc/otlptest"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func testConfig(t *testing.T, server string) config.Config {
	t.Helper()
	cfg := config.Default()
	a := &cfg.Agent
	a.HealthListen = freeAddr(t)
	a.DataDir = filepath.Join(t.TempDir(), "agent")
	a.Server = config.AgentServer{Endpoint: server, Token: "tok", Insecure: true}
	a.Receivers.OTLP.GRPCListen, a.Receivers.OTLP.HTTPListen = freeAddr(t), freeAddr(t)
	a.Collectors.Docker.Enabled = false
	a.Collectors.EventLog.Enabled = false // other tests write to the Application log
	a.Collectors.Host.Interval = config.Duration(100 * time.Millisecond)
	a.Pipeline.BatchMaxWait = config.Duration(100 * time.Millisecond)
	a.Resource = map[string]string{"deployment.environment": "test"}
	return cfg
}

func start(t *testing.T, cfg config.Config) (cancel func() error) {
	t.Helper()
	ctx, c := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, config.Loaded{Config: cfg}, slog.New(slog.NewTextHandler(io.Discard, nil))) }()
	// Wait until the agent's listeners accept connections (a fixed sleep
	// is too short under -race on a loaded runner), and fail fast with the
	// real reason if the agent exits on its own (e.g. a port it could not
	// bind), instead of timing out later.
	addrs := []string{cfg.Agent.HealthListen}
	if r := cfg.Agent.Receivers.OTLP; r.Enabled {
		addrs = append(addrs, r.GRPCListen, r.HTTPListen)
	}
	deadline := time.Now().Add(30 * time.Second)
	for _, addr := range addrs {
		for {
			select {
			case err := <-done:
				c()
				t.Fatalf("agent exited during startup: %v", err)
			default:
			}
			conn, err := net.DialTimeout("tcp", addr, time.Second)
			if err == nil {
				_ = conn.Close()
				break
			}
			if time.Now().After(deadline) {
				c()
				t.Fatalf("agent not listening on %s: %v", addr, err)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	// Collectors (file tailers, scrapers) start alongside the listeners;
	// give them the same head start as before the listener check.
	select {
	case err := <-done:
		c()
		t.Fatalf("agent exited during startup: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	return func() error {
		c()
		select {
		case err := <-done:
			return err
		case <-time.After(15 * time.Second):
			t.Fatal("agent did not shut down")
			return nil
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second) // generous for slow CI runners
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestAgentShipsHostMetrics runs the real agent against a stub server.
func TestAgentShipsHostMetrics(t *testing.T) {
	srv, err := otlptest.Start("127.0.0.1:0", "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	cfg := testConfig(t, srv.Addr)
	stop := start(t, cfg)

	waitFor(t, "host metrics at the server", func() bool { return srv.Counts().DataPoints > 0 })
	rm := srv.Metrics()[0].ResourceMetrics[0]
	if otlpx.Get(rm.Resource.Attributes, "host.name") == "" || otlpx.Get(rm.Resource.Attributes, "deployment.environment") != "test" {
		t.Errorf("resource attrs = %v", rm.Resource.Attributes)
	}

	resp, err := http.Get("http://" + cfg.Agent.HealthListen + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	var stats struct {
		Collectors []string `json:"collectors"`
		Pipeline   struct {
			Sent map[string]int64 `json:"sent"`
		} `json:"pipeline"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&stats)
	resp.Body.Close()
	if len(stats.Collectors) < 3 || stats.Pipeline.Sent["metrics"] == 0 {
		t.Errorf("stats = %+v", stats)
	}
	if err := stop(); err != nil {
		t.Fatalf("Run returned %v", err)
	}
}

// TestAgentBuffersDuringOutage proves the disk spool: data collected while
// the server is down arrives after it comes back, including across an agent
// restart.
func TestAgentBuffersDuringOutage(t *testing.T) {
	addr := freeAddr(t) // nothing listening yet
	cfg := testConfig(t, addr)
	logFile := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(logFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Agent.Collectors.Files = []config.FileCollector{{Include: []string{logFile}, Service: "app"}}
	cfg.Agent.Collectors.Host.Enabled = false

	stop := start(t, cfg)
	time.Sleep(300 * time.Millisecond) // let the tailer open the file
	f, _ := os.OpenFile(logFile, os.O_APPEND|os.O_WRONLY, 0o600)
	for i := range 50 {
		_, _ = f.WriteString("ERROR outage line " + string(rune('A'+i%26)) + "\n")
	}
	_ = f.Close()
	time.Sleep(800 * time.Millisecond) // collected, export fails, spooled
	if err := stop(); err != nil {     // restart while still down: spool persists
		t.Fatal(err)
	}

	srv, err := otlptest.Start(addr, "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	// Same data dir (the spool), fresh listen ports: re-binding the ports the
	// first run just released can fail on slow Windows runners.
	cfg.Agent.HealthListen = freeAddr(t)
	cfg.Agent.Receivers.OTLP.GRPCListen, cfg.Agent.Receivers.OTLP.HTTPListen = freeAddr(t), freeAddr(t)
	stop = start(t, cfg)
	defer func() { _ = stop() }()
	waitFor(t, "spooled lines after recovery", func() bool { return srv.Counts().LogRecords >= 50 })
	if n := srv.Counts().LogRecords; n != 50 {
		t.Fatalf("server got %d records, want exactly 50", n)
	}
}

func TestWithOverrides(t *testing.T) {
	attrs := withOverrides(
		[]*commonpb.KeyValue{otlpx.Str("host.name", "detected"), otlpx.Str("os.type", "linux")},
		map[string]string{"host.name": "web-1", "env": "prod"})
	if otlpx.Get(attrs, "host.name") != "web-1" || otlpx.Get(attrs, "env") != "prod" || otlpx.Get(attrs, "os.type") != "linux" || len(attrs) != 3 {
		t.Fatalf("attrs = %v", attrs)
	}
}

// TestAgentRedactsAndScrapes checks that OTLP received from local apps is
// redacted before export and that configured scrape targets are collected.
func TestAgentRedactsAndScrapes(t *testing.T) {
	srv, err := otlptest.Start("127.0.0.1:0", "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	exporter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "# TYPE jobs_total counter\njobs_total 7\n")
	}))
	defer exporter.Close()

	cfg := testConfig(t, srv.Addr)
	cfg.Agent.Collectors.Host.Enabled = false
	cfg.Agent.Collectors.Prometheus.Targets = []config.ScrapeTarget{{URL: exporter.URL + "/metrics", Service: "jobs"}}
	cfg.Agent.Collectors.Prometheus.Interval = config.Duration(time.Second)
	stop := start(t, cfg)
	defer func() { _ = stop() }()

	body := `{"resourceLogs":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"app"}}]},
		"scopeLogs":[{"logRecords":[{"body":{"stringValue":"login password=hunter2 ok"},
		"attributes":[{"key":"http.request.header.authorization","value":{"stringValue":"Bearer abc"}}]}]}]}]}`
	resp, err := http.Post("http://"+cfg.Agent.Receivers.OTLP.HTTPListen+"/v1/logs", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("receiver status %d", resp.StatusCode)
	}

	waitFor(t, "redacted log at the server", func() bool { return srv.Counts().LogRecords > 0 })
	lr := srv.Logs()[0].ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	if got := lr.Body.GetStringValue(); got != "login password=[REDACTED:password] ok" {
		t.Errorf("body = %q", got)
	}
	if got := otlpx.Get(lr.Attributes, "http.request.header.authorization"); got != "[REDACTED]" {
		t.Errorf("authorization = %q", got)
	}

	waitFor(t, "scraped metrics at the server", func() bool {
		for _, req := range srv.Metrics() {
			for _, rm := range req.ResourceMetrics {
				if otlpx.Get(rm.Resource.Attributes, "service.name") != "jobs" {
					continue
				}
				for _, m := range rm.ScopeMetrics[0].Metrics {
					if m.Name == "jobs_total" {
						return true
					}
				}
			}
		}
		return false
	})
}
