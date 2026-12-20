package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	logspb "go.opentelemetry.io/proto/otlp/logs/v1"

	"github.com/xyz0kRATOS/nex/internal/agent/k8sapi"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// fakeCluster serves the API endpoints the collector uses plus a kubelet
// summary.
type fakeCluster struct {
	t      *testing.T
	events chan string // watch lines for /api/v1/events
	mu     sync.Mutex
	lease  *k8sapi.Lease
	auth   []string
}

func (f *fakeCluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.mu.Unlock()
	q := r.URL.Query()
	watch := q.Get("watch") != ""
	switch {
	case r.URL.Path == "/api/v1/pods" && !watch:
		if q.Get("fieldSelector") != "spec.nodeName=node-1" {
			f.t.Errorf("pods listed without the node field selector: %s", r.URL)
		}
		b, _ := json.Marshal(webPod())
		fmt.Fprintf(w, `{"metadata":{"resourceVersion":"10"},"items":[%s]}`, b)
	case r.URL.Path == "/api/v1/events" && !watch:
		_, _ = w.Write([]byte(`{"metadata":{"resourceVersion":"100"},"items":[]}`))
	case r.URL.Path == "/api/v1/events" && watch:
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for {
			select {
			case l := <-f.events:
				_, _ = w.Write([]byte(l + "\n"))
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
				return
			}
		}
	case watch:
		<-r.Context().Done()
	case r.URL.Path == "/apis/apps/v1/namespaces/shop/replicasets/web-5f6d7c8b9":
		_, _ = w.Write([]byte(`{"metadata":{"name":"web-5f6d7c8b9","ownerReferences":[{"kind":"Deployment","name":"web","controller":true}]}}`))
	case r.URL.Path == "/api/v1/namespaces/shop/pods/api-6b7c8d9f5-zzzzz":
		p := testPod("api-6b7c8d9f5-zzzzz", "shop", "uid-api")
		p.Spec.NodeName = ""
		p.Metadata.Labels["app"] = "api"
		b, _ := json.Marshal(p)
		_, _ = w.Write(b)
	case strings.HasPrefix(r.URL.Path, "/apis/coordination.k8s.io/v1/namespaces/nex/leases"):
		f.serveLease(w, r)
	case r.URL.Path == "/stats/summary":
		_, _ = w.Write([]byte(`{
			"node":{"nodeName":"node-1","cpu":{"usageNanoCores":1500000000},"memory":{"workingSetBytes":4000000000}},
			"pods":[{"podRef":{"name":"web-5f6d7c8b9-abcde","namespace":"shop","uid":"uid-web"},
				"startTime":"2024-05-01T09:00:00Z",
				"cpu":{"usageNanoCores":250000000},"memory":{"workingSetBytes":134217728},
				"network":{"rxBytes":100,"txBytes":200},
				"containers":[{"name":"nginx","startTime":"2024-05-01T09:00:01Z",
					"cpu":{"usageNanoCores":250000000,"usageCoreNanoSeconds":5000000000},
					"memory":{"workingSetBytes":134217728}}]},
				{"podRef":{"name":"other-x2x7z","namespace":"kube-system","uid":"uid-other"},
				"containers":[{"name":"c","cpu":{"usageNanoCores":1000000}}]}]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeCluster) serveLease(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
		if f.lease == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(f.lease)
	default:
		var l k8sapi.Lease
		_ = json.NewDecoder(r.Body).Decode(&l)
		l.Metadata.ResourceVersion = fmt.Sprint(time.Now().UnixNano())
		f.lease = &l
		_ = json.NewEncoder(w).Encode(l)
	}
}

func TestCollectorEndToEnd(t *testing.T) {
	dir := t.TempDir()
	tokFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokFile, []byte("sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	logRoot := filepath.Join(dir, "pods")
	f := &fakeCluster{t: t, events: make(chan string, 10)}
	srv := httptest.NewServer(f)
	defer srv.Close()

	cfg := config.Default().Agent.Collectors.Kubernetes
	cfg.Enabled = true
	cfg.NodeName = "node-1"
	cfg.APIServer = srv.URL
	cfg.TokenFile = tokFile
	cfg.CAFile = ""
	cfg.LogPath = logRoot
	cfg.KubeletEndpoint = srv.URL
	cfg.KubeletInterval = config.Duration(time.Hour)
	cfg.LeaseNamespace = "nex"

	sink := &eventSink{}
	c, err := New(Options{
		Config: cfg, Sink: sink, HostAttrs: nil, DataDir: dir,
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Getenv: func(k string) string { return map[string]string{"POD_NAME": "agent-abc"}[k] },
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.Node() != "node-1" || otlpx.Get(c.HostAttrs(), "k8s.node.name") != "node-1" {
		t.Fatal("node name")
	}
	c.logs.ScanInterval = 50 * time.Millisecond
	c.logs.PollInterval = 20 * time.Millisecond

	// The container's log file exists (empty) when the agent starts; what
	// it writes afterwards is shipped.
	logFile := filepath.Join(logRoot, "shop_web-5f6d7c8b9-abcde_uid-web", "nginx", "0.log")
	if err := os.MkdirAll(filepath.Dir(logFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	runners := c.Runners()
	if len(runners) != 2 || runners[0].Name() != "kubernetes" || runners[1].Name() != "kubernetes-logs" {
		t.Fatalf("runners %v", runners)
	}
	for _, r := range runners {
		wg.Go(func() { _ = r.Run(ctx) })
	}
	defer func() { cancel(); wg.Wait() }()

	waitFor(t, "pod metadata", func() bool { return c.Store().Ready() })

	// Let the tailer's first scan (after its 100ms metadata poll) open the
	// still-empty file, so what follows counts as new output.
	time.Sleep(300 * time.Millisecond)
	lines := strings.Join([]string{
		`2024-05-01T10:00:00.000000001Z stdout F 10.1.0.1 - - [01/May/2024:10:00:00 +0000] "GET /api HTTP/1.1" 500 12 "-" "curl/8"`,
		`2024-05-01T10:00:01Z stderr P part one, `,
		`2024-05-01T10:00:01Z stderr F part two`,
	}, "\n") + "\n"
	if err := os.WriteFile(logFile, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	// A cluster event about this pod, one about a pending pod elsewhere, and
	// one about a node; the leader (us) ships them.
	waitFor(t, "leadership", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.lease != nil && *f.lease.Spec.HolderIdentity == "agent-abc"
	})
	f.events <- `{"type":"ADDED","object":{"metadata":{"name":"e1","namespace":"shop","uid":"ev1","resourceVersion":"101"},"involvedObject":{"kind":"Pod","namespace":"shop","name":"web-5f6d7c8b9-abcde","uid":"uid-web"},"reason":"BackOff","message":"Back-off restarting failed container","type":"Warning","count":3,"lastTimestamp":"2024-05-01T10:00:05Z","source":{"component":"kubelet","host":"node-1"}}}`
	f.events <- `{"type":"ADDED","object":{"metadata":{"name":"e2","namespace":"shop","uid":"ev2","resourceVersion":"102"},"involvedObject":{"kind":"Pod","namespace":"shop","name":"api-6b7c8d9f5-zzzzz"},"reason":"FailedScheduling","message":"0/3 nodes are available","type":"Warning"}}`
	f.events <- `{"type":"ADDED","object":{"metadata":{"name":"e3","uid":"ev3","resourceVersion":"103"},"involvedObject":{"kind":"Node","name":"node-2"},"reason":"NodeNotReady","message":"Node is not ready","type":"Normal"}}`

	byBody := func(sub string) (*logspb.LogRecord, map[string]string) {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		for _, rl := range sink.logs {
			for _, sl := range rl.ScopeLogs {
				for _, lr := range sl.LogRecords {
					if strings.Contains(lr.Body.GetStringValue(), sub) {
						return lr, attrMap(rl.Resource.Attributes)
					}
				}
			}
		}
		return nil, nil
	}
	waitFor(t, "logs and events", func() bool {
		a, _ := byBody("GET /api")
		b, _ := byBody("part one, part two")
		e1, _ := byBody("BackOff")
		e2, _ := byBody("FailedScheduling")
		e3, _ := byBody("NodeNotReady")
		return a != nil && b != nil && e1 != nil && e2 != nil && e3 != nil
	})

	lr, res := byBody("GET /api")
	if res["service.name"] != "web" || res["k8s.deployment.name"] != "web" || res["k8s.container.name"] != "nginx" || res["k8s.node.name"] != "node-1" {
		t.Errorf("log resource %v", res)
	}
	if lr.SeverityText != "ERROR" {
		t.Errorf("nginx 500 should parse as ERROR (format from annotation), got %q", lr.SeverityText)
	}
	if lr.TimeUnixNano != uint64(time.Date(2024, 5, 1, 10, 0, 0, 1, time.UTC).UnixNano()) {
		t.Errorf("CRI timestamp not used: %d", lr.TimeUnixNano)
	}
	lr, _ = byBody("part one, part two")
	if attrMap(lr.Attributes)["log.iostream"] != "stderr" {
		t.Errorf("stream attribute: %v", attrMap(lr.Attributes))
	}

	lr, res = byBody("BackOff")
	if lr.SeverityText != "WARN" || res["service.name"] != "web" || res["k8s.pod.name"] != "web-5f6d7c8b9-abcde" {
		t.Errorf("BackOff event: %s %v", lr.SeverityText, res)
	}
	if _, ok := res["host.name"]; ok {
		t.Error("cluster events must not carry the reporting agent's host")
	}
	if m := attrMap(lr.Attributes); m["k8s.event.reason"] != "BackOff" || m["k8s.event.count"] != "3" || m["k8s.event.source"] != "kubelet" {
		t.Errorf("event attrs %v", m)
	}
	if _, res = byBody("FailedScheduling"); res["service.name"] != "api" || res["k8s.namespace.name"] != "shop" {
		t.Errorf("FailedScheduling resource (pod fetched from the API): %v", res)
	}
	if lr, res = byBody("NodeNotReady"); lr.SeverityText != "INFO" || res["k8s.node.name"] != "node-2" {
		t.Errorf("node event: %s %v", lr.SeverityText, res)
	}

	// Kubelet metrics (scraped once at start).
	waitFor(t, "kubelet metrics", func() bool {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		return len(sink.mets) > 0
	})
	sink.mu.Lock()
	metrics := map[string]map[string]string{}
	for _, rm := range sink.mets {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				metrics[m.Name+"@"+otlpx.Get(rm.Resource.Attributes, "k8s.pod.name")] = attrMap(rm.Resource.Attributes)
			}
		}
	}
	sink.mu.Unlock()
	for _, want := range []string{
		"k8s.node.cpu.usage@", "k8s.node.memory.working_set@",
		"k8s.pod.cpu.usage@web-5f6d7c8b9-abcde", "k8s.pod.network.io@web-5f6d7c8b9-abcde",
		"container.cpu.usage@web-5f6d7c8b9-abcde", "container.cpu.utilization@web-5f6d7c8b9-abcde",
		"container.memory.utilization@web-5f6d7c8b9-abcde", "container.restarts@web-5f6d7c8b9-abcde",
		"container.cpu.usage@other-x2x7z",
	} {
		if _, ok := metrics[want]; !ok {
			t.Errorf("missing metric %s (have %d)", want, len(metrics))
		}
	}
	if m := metrics["container.cpu.usage@web-5f6d7c8b9-abcde"]; m["container.name"] != "shop/web-5f6d7c8b9-abcde/nginx" {
		t.Errorf("container metric resource %v", m)
	}
	if m := metrics["container.cpu.usage@other-x2x7z"]; m["service.name"] != "other" || m["k8s.container.name"] != "c" {
		t.Errorf("unknown pod fallback resource %v", m)
	}

	f.mu.Lock()
	for _, a := range f.auth {
		if a != "Bearer sa-token" {
			t.Errorf("request without the service account token: %q", a)
			break
		}
	}
	f.mu.Unlock()
}

func TestDescribeLogFallback(t *testing.T) {
	cfg := config.Default().Agent.Collectors.Kubernetes
	cfg.Metadata, cfg.Events, cfg.KubeletMetrics = false, false, false
	cfg.LogPath = filepath.FromSlash("/var/log/pods")
	cfg.ExcludeNamespaces = []string{"kube-system"}
	c, err := New(Options{
		Config: cfg, Sink: &eventSink{}, DataDir: t.TempDir(), Log: slog.New(slog.DiscardHandler),
		Getenv: func(k string) string { return map[string]string{"NODE_NAME": "n9"}[k] },
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.Node() != "n9" || c.client != nil {
		t.Fatal("node from $NODE_NAME, no API client without metadata/events/kubelet")
	}
	p := filepath.Join(cfg.LogPath, "shop_checkout-7d9f8b6c5-x2x7z_u1", "app", "0.log")
	res, format, _ := c.describeLog(p)
	m := attrMap(res.Attributes)
	if m["service.name"] != "checkout" || m["k8s.pod.uid"] != "u1" || m["k8s.node.name"] != "n9" || format != "" {
		t.Fatalf("fallback resource %v %q", m, format)
	}
	if res2, _, _ := c.describeLog(p); res2 != res {
		t.Fatal("fallback resource should be cached")
	}
	if r, _, _ := c.describeLog("/elsewhere/x.log"); r != nil {
		t.Fatal("unparseable path")
	}
	if !c.skipLog(LogRef{Namespace: "kube-system"}) || c.skipLog(LogRef{Namespace: "shop"}) {
		t.Fatal("exclude_namespaces")
	}
	// Without an API client the collector idles until cancelled.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Run(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestKubeletConvertUsesLimits(t *testing.T) {
	s := NewStore("node-1", nil, nil, nil)
	s.Replace(context.Background(), []*k8sapi.Pod{webPod()})
	k := &kubeletScraper{store: s, cores: 8}
	var sum summary
	_ = json.Unmarshal([]byte(`{"pods":[{"podRef":{"name":"web-5f6d7c8b9-abcde","namespace":"shop","uid":"uid-web"},
		"containers":[{"name":"nginx","cpu":{"usageNanoCores":250000000},"memory":{"workingSetBytes":134217728}}]}]}`), &sum)
	got := map[string]float64{}
	for _, rm := range k.convert(&sum, time.Now()) {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if g := m.GetGauge(); g != nil {
					got[m.Name] = g.DataPoints[0].GetAsDouble()
				}
			}
		}
	}
	// 0.25 cores of a 500m limit; 128Mi of 256Mi.
	if got["container.cpu.utilization"] != 0.5 || got["container.memory.utilization"] != 0.5 {
		t.Fatalf("utilization %v", got)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
