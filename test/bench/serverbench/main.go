// Command serverbench measures nex-server on a small machine and writes
// docs/benchmarks/server.md. It needs Docker and the server image (task docker).
//
//	go run ./test/bench/serverbench
//
// Phases, against a server container limited to 1 vCPU / 2 GiB:
//  1. backfill: logs, spans and metric points spread over the last 7 days,
//     sent as fast as the server accepts them (max ingest rate)
//  2. sustained: a steady mixed load (default 2,000 events/s) with current
//     timestamps while CPU and memory are sampled
//  3. queries: typical dashboard/API queries over the backfilled data
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/xyz0kRATOS/nex/internal/agent/exporter"
	"github.com/xyz0kRATOS/nex/internal/agent/pipeline"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

var (
	image     = flag.String("image", "ghcr.io/xyz0kratos/nex-server:dev", "server image")
	backfill  = flag.Int("backfill", 5_000_000, "log records to backfill over 7 days (spans and points are added proportionally)")
	rate      = flag.Int("rate", 2000, "events/s in the sustained phase")
	duration  = flag.Duration("duration", 2*time.Minute, "sustained phase length")
	queryRuns = flag.Int("query-runs", 20, "repetitions per query")
	out       = flag.String("out", "docs/benchmarks/server.md", "report path")
)

const (
	name      = "nexbench-server"
	volume    = "nexbench-server-data"
	httpPort  = "18090"
	grpcPort  = "14317"
	batchSize = 1000
	services  = 20
)

func main() {
	flag.Parse()
	log.SetFlags(log.Ltime)
	cleanup()
	defer cleanup()

	must("docker", "volume", "create", volume)
	must("docker", "run", "-d", "--name", name, "--cpus", "1", "--memory", "2g",
		"-e", "NEX_SERVER_AUTH_BOOTSTRAP_ADMIN_PASSWORD=benchmark-password",
		"-p", "127.0.0.1:"+httpPort+":8080", "-p", "127.0.0.1:"+grpcPort+":4317",
		"-v", volume+":/var/lib/nex", "--label", "nex.collect=false", *image)
	waitHealthy()
	ingest := stdout("docker", "exec", name, "nexctl", "token", "create", "--kind", "ingest", "--name", "bench")
	read := stdout("docker", "exec", name, "nexctl", "token", "create", "--kind", "read", "--name", "bench-read")

	gen := newGenerator()
	r := report{}

	// ---- phase 1: backfill
	log.Printf("backfill: %d logs over 7 days", *backfill)
	start := time.Now()
	sent := gen.send(ingest, *backfill, 8, func(i, n int) time.Time {
		return time.Now().Add(-7 * 24 * time.Hour).Add(time.Duration(float64(7*24*time.Hour) * float64(i) / float64(n)))
	}, 0)
	r.backfillSecs = time.Since(start).Seconds()
	r.backfillEvents = sent
	waitDrained(read)
	r.backfillSecs = time.Since(start).Seconds()
	log.Printf("backfill: %d events in %.0fs = %.0f events/s", sent, r.backfillSecs, float64(sent)/r.backfillSecs)
	r.storageAfterBackfill = storageBytes(read)

	// ---- phase 2: sustained
	log.Printf("sustained: %d events/s for %s", *rate, *duration)
	var cpus, mems []float64
	stopSampling := make(chan struct{})
	samplingDone := make(chan struct{})
	go func() {
		defer close(samplingDone)
		time.Sleep(10 * time.Second) // skip the ramp-up
		for {
			select {
			case <-stopSampling:
				return
			default:
			}
			c, m := dockerStats(name)
			cpus, mems = append(cpus, c), append(mems, m)
		}
	}()
	before := ingested(read)
	r.busyBackfill = gen.busy.Load()
	sStart := time.Now()
	logsPerSec := *rate * 7 / 10 // 70% logs, 20% spans, 10% metric points
	gen.send(ingest, int(float64(logsPerSec)*duration.Seconds()), 2, func(int, int) time.Time { return time.Now() }, logsPerSec)
	r.sustainedSecs = time.Since(sStart).Seconds()
	close(stopSampling)
	<-samplingDone
	waitDrained(read)
	r.sustainedEvents = ingested(read) - before
	r.cpuAvg, r.cpuP95, r.cpuMax = summarize(cpus)
	r.memAvg, _, r.memMax = summarize(mems)
	st := status(read)
	r.commitMaxMs, r.commitLastMs = st.Writer.MaxCommitMs, st.Writer.LastCommitMs
	r.rss = float64(st.Process.RSS) / (1 << 20)
	r.busy = gen.busy.Load() - r.busyBackfill
	r.failed = gen.failed.Load()

	// ---- phase 3: queries
	time.Sleep(20 * time.Second) // let aggregates flush
	r.storageTotal = storageBytes(read)
	r.totalRows = st.Writer.RowsWritten
	r.queries = runQueries(read, gen)
	writeReport(r)
}

// ----------------------------------------------------------------- data ---

type generator struct {
	resources []*resourcepb.Resource
	busy      atomic.Int64
	failed    atomic.Int64
}

func newGenerator() *generator {
	g := &generator{}
	for i := range services {
		g.resources = append(g.resources, &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
			otlpx.Str("service.name", fmt.Sprintf("svc-%02d", i)), otlpx.Str("host.name", fmt.Sprintf("host-%d", i%4)),
		}})
	}
	return g
}

var messages = []struct {
	sev  logspb.SeverityNumber
	text string
}{
	{logspb.SeverityNumber_SEVERITY_NUMBER_INFO, "GET /api/orders/%d 200 in %dms"},
	{logspb.SeverityNumber_SEVERITY_NUMBER_INFO, "user %d logged in from 10.0.%d.7"},
	{logspb.SeverityNumber_SEVERITY_NUMBER_INFO, "cache hit for product %d (%d bytes)"},
	{logspb.SeverityNumber_SEVERITY_NUMBER_DEBUG, "worker %d picked job %d"},
	{logspb.SeverityNumber_SEVERITY_NUMBER_INFO, "order %d placed, total %d cents"},
	{logspb.SeverityNumber_SEVERITY_NUMBER_WARN, "slow query on accounts took %dms (limit %dms)"},
	{logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, "payment %d declined: upstream gateway timeout after %dms"},
	{logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, "dial tcp 10.0.%d.%d:5432: connect: connection refused"},
}

func randID(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rand.UintN(256)) //nolint:gosec // UintN(256) always fits in a byte
	}
	return b
}

// send emits logs plus proportional spans (2 per 7 logs) and metric points
// (1 per 7 logs) using `workers` concurrent exporters. tsFor maps record i of
// n to a timestamp. perSec > 0 paces log records to that rate.
func (g *generator) send(token string, n, workers int, tsFor func(i, n int) time.Time, perSec int) int64 {
	var total atomic.Int64
	var next atomic.Int64
	var wg sync.WaitGroup
	startAt := time.Now()
	for range workers {
		wg.Go(func() {
			exp, err := exporter.New(config.AgentServer{Endpoint: "127.0.0.1:" + grpcPort, Token: token, Insecure: true}, "serverbench")
			if err != nil {
				log.Fatal(err)
			}
			defer exp.Close()
			for {
				i := int(next.Add(batchSize)) - batchSize
				if i >= n {
					return
				}
				if perSec > 0 { // pace
					due := startAt.Add(time.Duration(float64(i) / float64(perSec) * float64(time.Second)))
					if d := time.Until(due); d > 0 {
						time.Sleep(d)
					}
				}
				cnt := min(batchSize, n-i)
				ts := tsFor(i, n)
				g.export(exp, pipeline.Logs, g.logs(cnt, ts))
				g.export(exp, pipeline.Traces, g.spans(cnt*2/7, ts))
				g.export(exp, pipeline.Metrics, g.points(cnt/7, ts))
				total.Add(int64(cnt + cnt*2/7 + cnt/7))
			}
		})
	}
	wg.Wait()
	return total.Load()
}

func (g *generator) export(exp *exporter.GRPC, sig pipeline.Signal, m proto.Message) {
	b, _ := proto.Marshal(m)
	for attempt := 0; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		err := exp.Export(ctx, sig, b)
		cancel()
		if err == nil {
			return
		}
		if strings.Contains(err.Error(), "ResourceExhausted") && attempt < 100 {
			g.busy.Add(1) // server applied backpressure; back off like an agent would
			time.Sleep(200 * time.Millisecond)
			continue
		}
		g.failed.Add(1)
		log.Printf("export %v failed: %v", sig, err)
		return
	}
}

func (g *generator) logs(n int, ts time.Time) *collogspb.ExportLogsServiceRequest {
	by := map[int][]*logspb.LogRecord{}
	for range n {
		m := messages[rand.IntN(len(messages))]
		lr := &logspb.LogRecord{
			TimeUnixNano:   uint64(ts.Add(time.Duration(rand.IntN(1000)) * time.Millisecond).UnixNano()),
			SeverityNumber: m.sev, Body: otlpx.StrValue(fmt.Sprintf(m.text, rand.IntN(100000), rand.IntN(5000))),
		}
		if rand.IntN(3) == 0 {
			lr.TraceId, lr.SpanId = randID(16), randID(8)
		}
		s := rand.IntN(services)
		by[s] = append(by[s], lr)
	}
	req := &collogspb.ExportLogsServiceRequest{}
	for s, recs := range by {
		req.ResourceLogs = append(req.ResourceLogs, &logspb.ResourceLogs{Resource: g.resources[s], ScopeLogs: []*logspb.ScopeLogs{{LogRecords: recs}}})
	}
	return req
}

func (g *generator) spans(n int, ts time.Time) *coltracepb.ExportTraceServiceRequest {
	req := &coltracepb.ExportTraceServiceRequest{}
	for i := 0; i < n; i += 2 {
		trace, parent := randID(16), randID(8)
		a, b := rand.IntN(services), rand.IntN(services)
		start := ts.Add(time.Duration(rand.IntN(1000)) * time.Millisecond)
		dur := time.Duration(5+rand.IntN(200)) * time.Millisecond
		status := &tracepb.Status{}
		if rand.IntN(20) == 0 {
			status.Code = tracepb.Status_STATUS_CODE_ERROR
		}
		req.ResourceSpans = append(req.ResourceSpans,
			&tracepb.ResourceSpans{Resource: g.resources[a], ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{
				TraceId: trace, SpanId: parent, Name: fmt.Sprintf("GET /api/v%d/items", rand.IntN(3)), Kind: tracepb.Span_SPAN_KIND_SERVER,
				StartTimeUnixNano: uint64(start.UnixNano()), EndTimeUnixNano: uint64(start.Add(dur).UnixNano()), Status: status,
			}}}}},
			&tracepb.ResourceSpans{Resource: g.resources[b], ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{
				TraceId: trace, SpanId: randID(8), ParentSpanId: parent, Name: "SELECT items", Kind: tracepb.Span_SPAN_KIND_CLIENT,
				StartTimeUnixNano: uint64(start.Add(time.Millisecond).UnixNano()), EndTimeUnixNano: uint64(start.Add(dur / 2).UnixNano()),
				Attributes: []*commonpb.KeyValue{otlpx.Str("db.system", "postgresql")},
			}}}}})
	}
	return req
}

func (g *generator) points(n int, ts time.Time) *colmetricspb.ExportMetricsServiceRequest {
	req := &colmetricspb.ExportMetricsServiceRequest{}
	for i := range n {
		s := i % services
		req.ResourceMetrics = append(req.ResourceMetrics, &metricspb.ResourceMetrics{Resource: g.resources[s], ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{
			otlpx.Gauge([]string{"container.cpu.utilization", "container.memory.usage", "system.cpu.utilization"}[i%3], "1",
				uint64(ts.Add(time.Duration(i)*time.Millisecond).UnixNano()), otlpx.F(rand.Float64())),
		}}}})
	}
	return req
}

// ---------------------------------------------------------------- queries ---

type queryResult struct {
	name     string
	p50, p95 float64
	detail   string
}

func runQueries(token string, _ *generator) []queryResult {
	// Pick a real trace id for the detail query.
	var tr struct {
		Traces []struct {
			TraceID string `json:"trace_id"`
		}
	}
	getJSON(token, "/api/v1/traces?from=now-2d&to=now-1d&limit=1", &tr)
	traceID := ""
	if len(tr.Traces) > 0 {
		traceID = tr.Traces[0].TraceID
	}
	qs := []struct{ name, path string }{
		{"Log search: text, last 1h", "/api/v1/logs?from=now-1h&limit=100&q=" + url.QueryEscape(`"gateway timeout"`)},
		{"Log search: text, last 24h", "/api/v1/logs?from=now-24h&limit=100&q=" + url.QueryEscape(`declined`)},
		{"Log search: text, last 7d", "/api/v1/logs?from=now-7d&limit=100&q=" + url.QueryEscape(`"connection refused"`)},
		{"Log filter: service + level, 24h", "/api/v1/logs?from=now-24h&limit=100&q=" + url.QueryEscape(`service:svc-07 level:>=warn`)},
		{"Log page: newest 100, no filter", "/api/v1/logs?from=now-1h&limit=100"},
		{"Top errors, 24h", "/api/v1/errors?from=now-24h"},
		{"Trace search: errors, 6h", "/api/v1/traces?from=now-6h&errors=true&limit=50"},
		{"Trace detail", "/api/v1/traces/" + traceID},
		{"Services overview, 1h", "/api/v1/services?from=now-1h"},
		{"Service RED, 24h", "/api/v1/services/svc-03/red?from=now-24h"},
		{"Edges, 1h", "/api/v1/edges?from=now-1h"},
		{"Metric query, 1h raw", "/api/v1/metrics/query?name=container.cpu.utilization&from=now-1h&step=30s&group_by=service"},
		{"Metric query, 7d (1m/1h rollups)", "/api/v1/metrics/query?name=container.cpu.utilization&from=now-7d&agg=max&group_by=service"},
	}
	var out []queryResult
	for _, q := range qs {
		var lat []float64
		var detail string
		for i := range *queryRuns {
			start := time.Now()
			body, code := get(token, q.path)
			lat = append(lat, float64(time.Since(start).Microseconds())/1000)
			if i == 0 {
				detail = fmt.Sprintf("HTTP %d, %d bytes", code, len(body))
			}
		}
		p50, p95, _ := percentiles(lat)
		log.Printf("query %-36s p50 %7.1fms p95 %7.1fms (%s)", q.name, p50, p95, detail)
		out = append(out, queryResult{q.name, p50, p95, detail})
	}
	return out
}

// ---------------------------------------------------------------- helpers ---

type statusResp struct {
	Writer struct {
		RowsWritten   int64   `json:"rows_written"`
		QueuedBatches int     `json:"queued_batches"`
		MaxCommitMs   float64 `json:"max_commit_ms"`
		LastCommitMs  float64 `json:"last_commit_ms"`
	} `json:"writer"`
	Ingested struct {
		Logs, Spans, Points int64
	} `json:"ingested"`
	Storage map[string]int64 `json:"storage_bytes"`
	Process struct {
		RSS uint64 `json:"rss_bytes"`
	} `json:"process"`
}

func status(token string) statusResp {
	var s statusResp
	getJSON(token, "/api/v1/status", &s)
	return s
}

func ingested(token string) int64 {
	s := status(token)
	return s.Ingested.Logs + s.Ingested.Spans + s.Ingested.Points
}

func storageBytes(token string) int64 {
	var n int64
	for _, v := range status(token).Storage {
		n += v
	}
	return n
}

func waitDrained(token string) {
	for range 600 {
		if s := status(token); s.Writer.QueuedBatches == 0 {
			return
		}
		time.Sleep(time.Second)
	}
}

func waitHealthy() {
	for range 120 {
		if _, code := get("", "/readyz"); code == http.StatusOK {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	log.Fatal("server never became healthy")
}

func get(token, path string) ([]byte, int) {
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://127.0.0.1:"+httpPort+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	c := http.Client{Timeout: 120 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return nil, 0
	}
	defer resp.Body.Close()
	var buf strings.Builder
	b := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(b)
		buf.Write(b[:n])
		if err != nil {
			break
		}
	}
	return []byte(buf.String()), resp.StatusCode
}

func getJSON(token, path string, v any) {
	body, _ := get(token, path)
	_ = json.Unmarshal(body, v)
}

func dockerStats(n string) (cpu, memMiB float64) {
	var s struct{ CPUPerc, MemUsage string }
	if err := json.Unmarshal([]byte(run("docker", "stats", "--no-stream", "--format", "{{json .}}", n)), &s); err != nil {
		return 0, 0
	}
	cpu, _ = strconv.ParseFloat(strings.TrimSuffix(s.CPUPerc, "%"), 64)
	m := strings.TrimSpace(strings.SplitN(s.MemUsage, "/", 2)[0])
	for _, u := range []struct {
		suf string
		mul float64
	}{{"GiB", 1024}, {"MiB", 1}, {"KiB", 1.0 / 1024}} {
		if strings.HasSuffix(m, u.suf) {
			v, _ := strconv.ParseFloat(strings.TrimSuffix(m, u.suf), 64)
			return cpu, v * u.mul
		}
	}
	return cpu, 0
}

func summarize(v []float64) (avg, p95, mx float64) {
	if len(v) == 0 {
		return
	}
	for _, x := range v {
		avg += x
	}
	avg /= float64(len(v))
	_, p95, mx = percentiles(v)
	return
}

func percentiles(v []float64) (p50, p95, mx float64) {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	at := func(q float64) float64 { return s[min(len(s)-1, int(q*float64(len(s))))] }
	return at(0.5), at(0.95), s[len(s)-1]
}

func cleanup() {
	run("docker", "rm", "-f", name)
	run("docker", "volume", "rm", volume)
}

func run(args ...string) string {
	o, _ := exec.CommandContext(context.Background(), args[0], args[1:]...).CombinedOutput() //nolint:gosec // fixed docker commands
	return string(o)
}

// stdout runs a command and returns its trimmed standard output only.
func stdout(args ...string) string {
	o, err := exec.CommandContext(context.Background(), args[0], args[1:]...).Output() //nolint:gosec // fixed docker commands
	if err != nil {
		log.Fatalf("%s: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(o))
}

func must(args ...string) string {
	o, err := exec.CommandContext(context.Background(), args[0], args[1:]...).CombinedOutput() //nolint:gosec // fixed docker commands
	if err != nil {
		log.Fatalf("%s: %v\n%s", strings.Join(args, " "), err, o)
	}
	return string(o)
}

// ----------------------------------------------------------------- report ---

type report struct {
	backfillEvents       int64
	backfillSecs         float64
	storageAfterBackfill int64
	sustainedEvents      int64
	sustainedSecs        float64
	cpuAvg, cpuP95       float64
	cpuMax               float64
	memAvg, memMax       float64
	rss                  float64
	commitMaxMs          float64
	commitLastMs         float64
	busy, failed         int64
	busyBackfill         int64
	storageTotal         int64
	totalRows            int64
	queries              []queryResult
}

func writeReport(r report) {
	info := strings.TrimSpace(run("docker", "info", "--format", "{{.OperatingSystem}} | kernel {{.KernelVersion}} | {{.NCPU}} CPUs | {{.MemTotal}} bytes RAM"))
	var b strings.Builder
	fmt.Fprintf(&b, "# nex-server benchmark\n\nGenerated by `go run ./test/bench/serverbench` on %s.\n\n", time.Now().UTC().Format("2006-01-02 15:04 MST"))
	fmt.Fprintf(&b, "- Server: `%s`, limited to **1 vCPU and 2 GiB**, fresh data volume\n", *image)
	fmt.Fprintf(&b, "- Docker host: %s\n", info)
	fmt.Fprintf(&b, "- Data: %d services; 70%% logs (8 message shapes, 25%% warn/error, a third with trace ids), 20%% spans (client/server pairs), 10%% metric points\n", services)
	fmt.Fprintf(&b, "- Sent over OTLP/gRPC with zstd in batches of %d log records, by the agent's own exporter\n\n", batchSize)

	fmt.Fprintf(&b, "## Ingestion\n\n| Phase | Events | Duration | Throughput |\n|---|---|---|---|\n")
	fmt.Fprintf(&b, "| Backfill (7 days of timestamps, as fast as accepted) | %d | %.0fs | **%.0f events/s** |\n", r.backfillEvents, r.backfillSecs, float64(r.backfillEvents)/r.backfillSecs)
	fmt.Fprintf(&b, "| Sustained (target %d events/s) | %d | %.0fs | %.0f events/s |\n\n", *rate, r.sustainedEvents, r.sustainedSecs, float64(r.sustainedEvents)/r.sustainedSecs)
	fmt.Fprintf(&b, "During the sustained phase (sampled every ~2s after a 10s ramp-up):\n\n")
	fmt.Fprintf(&b, "| CPU avg | CPU p95 | CPU max | Process RSS | cgroup memory incl. page cache (avg / max) | Last writer commit |\n|---|---|---|---|---|---|\n")
	fmt.Fprintf(&b, "| %.1f%% | %.1f%% | %.1f%% | **%.0f MiB** | %.0f / %.0f MiB | %.0f ms |\n\n", r.cpuAvg, r.cpuP95, r.cpuMax, r.rss, r.memAvg, r.memMax, r.commitLastMs)
	fmt.Fprintf(&b, "- CPU%% is relative to one core.\n")
	fmt.Fprintf(&b, "- **Process RSS** is the server's own memory. The cgroup figure also counts SQLite file pages the kernel keeps cached because the container's 2 GiB limit allows it; the kernel reclaims them under memory pressure, so on a 1 GiB machine the cache is simply smaller.\n")
	fmt.Fprintf(&b, "- Backpressure (RESOURCE_EXHAUSTED, retried by the client): %d during backfill, %d during the sustained phase. Failed exports: %d.\n", r.busyBackfill, r.busy, r.failed)
	fmt.Fprintf(&b, "- Longest single writer commit over the whole run: %.0f ms (during backfill, when commits hold up to 20,000 rows).\n\n", r.commitMaxMs)

	fmt.Fprintf(&b, "## Storage\n\n")
	fmt.Fprintf(&b, "- After backfill: %.0f MiB for %d events = **%.0f bytes/event** (including indexes, FTS and rollups)\n", float64(r.storageAfterBackfill)/(1<<20), r.backfillEvents, float64(r.storageAfterBackfill)/float64(r.backfillEvents))
	fmt.Fprintf(&b, "- Total at the end: %.0f MiB, %d rows written\n\n", float64(r.storageTotal)/(1<<20), r.totalRows)
	bpe := float64(r.storageAfterBackfill) / float64(r.backfillEvents)
	fmt.Fprintf(&b, "Disk needed for 7 days of retention at a constant average rate, at this density:\n\n| Average events/s | Per day | 7 days |\n|---|---|---|\n")
	for _, eps := range []float64{50, 200, 500, 2000} {
		day := eps * 86400 * bpe
		fmt.Fprintf(&b, "| %.0f | %.1f GiB | %.0f GiB |\n", eps, day/(1<<30), 7*day/(1<<30))
	}
	fmt.Fprintf(&b, "\nTraces default to 3 days and raw metrics to 7, so mixed workloads need somewhat less. Only the average rate matters for disk, not peaks.\n\n")

	fmt.Fprintf(&b, "## Query latency\n\nOver the backfilled data, %d runs each, measured from the client (includes HTTP and JSON):\n\n| Query | p50 | p95 | Response |\n|---|---|---|---|\n", *queryRuns)
	for _, q := range r.queries {
		fmt.Fprintf(&b, "| %s | %.0f ms | %.0f ms | %s |\n", q.name, q.p50, q.p95, q.detail)
	}
	fmt.Fprintf(&b, "\nDocker Desktop runs containers in a VM, so results on a native Linux VPS may differ.\n")
	if err := os.WriteFile(*out, []byte(b.String()), 0o644); err != nil { //nolint:gosec // public report
		log.Fatal(err)
	}
	fmt.Print(b.String())
}
