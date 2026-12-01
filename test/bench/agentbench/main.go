// Command agentbench measures nex-agent's resource use in Docker and writes
// the results to docs/benchmarks/agent.md. It needs Docker and the agent
// image (task docker). Run from the repo root:
//
//	go run ./test/bench/agentbench
//
// Scenarios, each after a warm-up:
//   - idle: no extra containers
//   - quiet: N containers each logging 1 line/s
//   - busy:  N containers each logging R lines/s
//
// The agent runs limited to 1 vCPU and 1 GiB and ships to a counting OTLP
// sink, so the numbers include collection, parsing, batching, compression
// and export. Memory is the container's cgroup usage as `docker stats`
// reports it (page cache excluded); CPU% is relative to one core.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	image      = flag.String("image", "ghcr.io/xyz0kratos/nex-agent:dev", "agent image")
	warmup     = flag.Duration("warmup", 20*time.Second, "warm-up before each measurement")
	duration   = flag.Duration("duration", 60*time.Second, "measurement window per scenario")
	containers = flag.Int("containers", 20, "log-generating containers")
	rate       = flag.Int("rate", 50, "lines/s per container in the busy scenario")
	out        = flag.String("out", "docs/benchmarks/agent.md", "markdown report path")
)

const label = "nexbench=1"

func main() {
	flag.Parse()
	log.SetFlags(log.Ltime)
	cleanup()
	defer cleanup()

	must("docker", "network", "create", "--label", label, "nexbench")
	log.Println("building sink image")
	must("docker", "build", "-q", "-f", "test/bench/Dockerfile.sink", "-t", "nexbench-sink", ".")
	must("docker", "pull", "-q", "alpine:3.20")
	must("docker", "run", "-d", "--label", label, "--label", "nex.collect=false", "--name", "nexbench-sink",
		"--network", "nexbench", "-p", "127.0.0.1:18080:8080", "nexbench-sink")
	must("docker", "run", "-d", "--label", label, "--label", "nex.collect=false", "--name", "nexbench-agent",
		"--network", "nexbench", "--cpus", "1", "--memory", "1g",
		"-e", "NEX_AGENT_SERVER_ENDPOINT=nexbench-sink:4317", "-e", "NEX_AGENT_SERVER_INSECURE=true",
		"-e", "NEX_AGENT_SERVER_TOKEN=bench", "-e", "NEX_HOSTNAME=bench-host",
		"-e", "NEX_AGENT_COLLECTORS_HOST_ROOT_PATH=/hostfs", "-e", "NEX_AGENT_HEALTH_LISTEN=0.0.0.0:13133",
		"-p", "127.0.0.1:13134:13133",
		"-v", "/var/run/docker.sock:/var/run/docker.sock:ro", "-v", "/:/hostfs:ro", *image)

	mine := map[string]bool{}
	for _, id := range strings.Fields(must("docker", "ps", "-q", "--filter", "label="+label)) {
		mine[id] = true
	}
	var others []string
	for _, id := range strings.Fields(must("docker", "ps", "-q")) {
		if !mine[id] {
			others = append(others, id)
		}
	}
	if len(others) > 0 {
		log.Printf("note: %d other running containers are also collected and affect the numbers", len(others))
	}

	var results []result
	results = append(results, measure("idle (no extra containers)", 0))

	startLoggers(*containers, 1)
	results = append(results, measure(fmt.Sprintf("%d containers × 1 line/s", *containers), *containers))
	stopLoggers()

	startLoggers(*containers, *rate)
	results = append(results, measure(fmt.Sprintf("%d containers × %d lines/s", *containers, *rate), *containers**rate))
	stopLoggers()

	st := agentStats()
	report(results, len(others), st)
	log.Printf("wrote %s", *out)
}

type result struct {
	name                  string
	expectedRate          int
	cpuAvg, cpuP95, cpuMx float64
	memAvg, memMax        float64 // MiB
	rss                   float64 // MiB, agent-reported
	deliveredRate         float64
}

func measure(name string, expected int) result {
	log.Printf("scenario %q: warming up %s", name, *warmup)
	time.Sleep(*warmup)
	log.Printf("scenario %q: measuring %s", name, *duration)
	before := sinkLogs()
	start := time.Now()
	var cpus, mems []float64
	for time.Since(start) < *duration {
		cpu, mem := dockerStats("nexbench-agent")
		cpus, mems = append(cpus, cpu), append(mems, mem)
	}
	elapsed := time.Since(start).Seconds()
	after := sinkLogs()
	r := result{name: name, expectedRate: expected}
	r.cpuAvg, r.cpuP95, r.cpuMx = summarize(cpus)
	r.memAvg, _, r.memMax = summarize(mems)
	r.rss = float64(agentStats().Process.RSS) / (1 << 20)
	r.deliveredRate = float64(after-before) / elapsed
	log.Printf("  cpu avg %.2f%% p95 %.2f%% | mem avg %.1f MiB max %.1f MiB | rss %.1f MiB | logs %.0f/s",
		r.cpuAvg, r.cpuP95, r.memAvg, r.memMax, r.rss, r.deliveredRate)
	return r
}

func startLoggers(n, perSec int) {
	log.Printf("starting %d containers at %d lines/s each", n, perSec)
	delay := 1_000_000 / perSec
	script := fmt.Sprintf(`i=0; while true; do i=$((i+1)); `+
		`if [ $((i %% 100)) -eq 0 ]; then echo "ERROR payment failed order=$i trace_id=4bf92f3577b34da6a3ce929d0e0e4736"; `+
		`else echo "INFO GET /api/orders/$i 200 12ms"; fi; usleep %d; done`, delay)
	for i := range n {
		must("docker", "run", "-d", "--label", label, "--label", "nexbench.logger=1",
			"--name", fmt.Sprintf("nexbench-log-%d", i), "alpine:3.20", "sh", "-c", script)
	}
}

func stopLoggers() {
	ids := strings.Fields(run("docker", "ps", "-aq", "--filter", "label=nexbench.logger=1"))
	if len(ids) > 0 {
		run(append([]string{"docker", "rm", "-f"}, ids...)...)
	}
}

func cleanup() {
	ids := strings.Fields(run("docker", "ps", "-aq", "--filter", "label="+label))
	if len(ids) > 0 {
		run(append([]string{"docker", "rm", "-f"}, ids...)...)
	}
	run("docker", "network", "rm", "nexbench")
}

// dockerStats samples once (docker stats blocks ~1-2s while it measures).
func dockerStats(name string) (cpuPct, memMiB float64) {
	var s struct{ CPUPerc, MemUsage string }
	if err := json.Unmarshal([]byte(run("docker", "stats", "--no-stream", "--format", "{{json .}}", name)), &s); err != nil {
		return 0, 0
	}
	cpuPct, _ = strconv.ParseFloat(strings.TrimSuffix(s.CPUPerc, "%"), 64)
	return cpuPct, parseMiB(strings.TrimSpace(strings.SplitN(s.MemUsage, "/", 2)[0]))
}

func parseMiB(s string) float64 {
	units := []struct {
		suffix string
		mul    float64
	}{{"GiB", 1024}, {"MiB", 1}, {"KiB", 1.0 / 1024}, {"B", 1.0 / (1 << 20)}}
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			v, _ := strconv.ParseFloat(strings.TrimSuffix(s, u.suffix), 64)
			return v * u.mul
		}
	}
	return 0
}

func summarize(v []float64) (avg, p95, mx float64) {
	if len(v) == 0 {
		return
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	for _, x := range s {
		avg += x
	}
	avg /= float64(len(s))
	p95 = s[min(len(s)-1, int(float64(len(s))*0.95))]
	return avg, p95, s[len(s)-1]
}

func sinkLogs() int {
	var c struct{ LogRecords int }
	getJSON("http://127.0.0.1:18080/counts", &c)
	return c.LogRecords
}

type stats struct {
	Version string `json:"version"`
	Process struct {
		RSS        uint64  `json:"rss_bytes"`
		CPUPercent float64 `json:"cpu_percent"`
	} `json:"process"`
	Pipeline struct {
		ExportErrors int64 `json:"export_errors"`
		DroppedItems int64 `json:"dropped_items"`
	} `json:"pipeline"`
}

func agentStats() stats {
	var s stats
	getJSON("http://127.0.0.1:13134/stats", &s)
	return s
}

func getJSON(url string, v any) {
	c := http.Client{Timeout: 5 * time.Second}
	resp, err := c.Get(url) //nolint:noctx // benchmark helper with client timeout
	if err != nil {
		return
	}
	defer resp.Body.Close()
	_ = json.NewDecoder(resp.Body).Decode(v)
}

func report(rs []result, others int, st stats) {
	info := strings.TrimSpace(run("docker", "info", "--format",
		"{{.OperatingSystem}} | kernel {{.KernelVersion}} | {{.NCPU}} CPUs | {{.MemTotal}} bytes RAM"))
	var b strings.Builder
	fmt.Fprintf(&b, "# nex-agent resource benchmark\n\n")
	fmt.Fprintf(&b, "Generated by `go run ./test/bench/agentbench` on %s.\n\n", time.Now().UTC().Format("2006-01-02 15:04 MST"))
	fmt.Fprintf(&b, "- Agent: `%s` (version %s), limited to 1 vCPU and 1 GiB\n", *image, st.Version)
	fmt.Fprintf(&b, "- Docker host: %s\n", info)
	fmt.Fprintf(&b, "- Collectors: host metrics, Docker (stats, logs, events), self metrics, OTLP receiver (idle)\n")
	fmt.Fprintf(&b, "- Shipping to a counting OTLP sink over gRPC with zstd\n")
	fmt.Fprintf(&b, "- Warm-up %s, then %s of samples per scenario\n", *warmup, *duration)
	if others > 0 {
		fmt.Fprintf(&b, "- %d unrelated containers were also running and being collected\n", others)
	}
	fmt.Fprintf(&b, "\n| Scenario | CPU avg | CPU p95 | CPU max | Memory avg | Memory max | RSS (agent) | Log lines/s generated (nominal) | Log lines/s delivered |\n")
	fmt.Fprintf(&b, "|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range rs {
		fmt.Fprintf(&b, "| %s | %.2f%% | %.2f%% | %.2f%% | %.1f MiB | %.1f MiB | %.1f MiB | %d | %.0f |\n",
			r.name, r.cpuAvg, r.cpuP95, r.cpuMx, r.memAvg, r.memMax, r.rss, r.expectedRate, r.deliveredRate)
	}
	fmt.Fprintf(&b, "\nExport errors during the run: %d. Items dropped: %d.\n", st.Pipeline.ExportErrors, st.Pipeline.DroppedItems)
	fmt.Fprintf(&b, "\nTarget: idle under 50 MiB and under 1%% CPU. CPU%% is relative to one core (`docker stats`). "+
		"Memory is cgroup usage excluding page cache; RSS is the agent's own measurement of its resident set.\n")
	fmt.Fprintf(&b, "\nDocker Desktop runs containers in a VM, so results on a native Linux host may differ slightly.\n")
	if err := os.WriteFile(*out, []byte(b.String()), 0o644); err != nil { //nolint:gosec // a public report
		log.Fatal(err)
	}
	fmt.Print(b.String())
}

func run(args ...string) string {
	out, _ := exec.CommandContext(context.Background(), args[0], args[1:]...).CombinedOutput() //nolint:gosec // fixed docker commands
	return string(out)
}

func must(args ...string) string {
	out, err := exec.CommandContext(context.Background(), args[0], args[1:]...).CombinedOutput() //nolint:gosec // fixed docker commands
	if err != nil {
		log.Fatalf("%s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}
