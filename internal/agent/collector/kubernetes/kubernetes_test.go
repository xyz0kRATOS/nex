package kubernetes

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/xyz0kRATOS/nex/internal/agent/k8sapi"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

func TestParseCRI(t *testing.T) {
	cases := []struct {
		line          string
		stream, text  string
		partial, ok   bool
		wantTimestamp bool
	}{
		{"2024-05-01T10:00:00.123456789Z stdout F hello world", "stdout", "hello world", false, true, true},
		{"2024-05-01T10:00:00.123456789Z stderr P part one ", "stderr", "part one ", true, true, true},
		{"2024-05-01T10:00:00Z stdout F", "stdout", "", false, true, true},
		{"2024-05-01T10:00:00Z stdout F:x tagged", "stdout", "tagged", false, true, true},
		{"2024-05-01T10:00:00Z stdout legacy line", "stdout", "legacy line", false, true, true},
		{"not a timestamp stdout F x", "", "", false, false, false},
		{"2024-05-01T10:00:00Z weird F x", "", "", false, false, false},
		{"nospace", "", "", false, false, false},
	}
	for _, c := range cases {
		ts, stream, text, partial, ok := ParseCRI(c.line)
		if ok != c.ok || stream != c.stream || text != c.text || partial != c.partial || ts.IsZero() == c.wantTimestamp {
			t.Errorf("ParseCRI(%q) = %v %q %q %v %v", c.line, ts, stream, text, partial, ok)
		}
	}
}

func TestDecoderCRIPartialLines(t *testing.T) {
	d := NewDecoder()
	if _, ok := d.Decode("2024-05-01T10:00:00Z stdout P {\"level\":\"error\","); ok {
		t.Fatal("partial line should be buffered")
	}
	// An interleaved complete stderr line is not affected.
	got, ok := d.Decode("2024-05-01T10:00:01Z stderr F boom")
	if !ok || got.Text != "boom" || got.Stream != "stderr" {
		t.Fatalf("stderr: %+v %v", got, ok)
	}
	if !d.Pending() {
		t.Fatal("stdout partial should be pending")
	}
	got, ok = d.Decode("2024-05-01T10:00:02Z stdout F \"msg\":\"x\"}")
	if !ok || got.Text != `{"level":"error","msg":"x"}` || got.Stream != "stdout" {
		t.Fatalf("joined: %+v", got)
	}
	if got.Time.Format(time.RFC3339) != "2024-05-01T10:00:00Z" {
		t.Fatalf("joined line should keep the first piece's time, got %v", got.Time)
	}
	if d.Pending() {
		t.Fatal("nothing should be pending")
	}
	// Garbage passes through untouched.
	if got, ok := d.Decode("garbage"); !ok || got.Text != "garbage" {
		t.Fatalf("garbage: %+v", got)
	}
	// Flush returns an unterminated partial line.
	d.Decode("2024-05-01T10:00:03Z stdout P tail")
	if got, ok := d.Flush(); !ok || got.Text != "tail" {
		t.Fatalf("flush: %+v %v", got, ok)
	}
	if _, ok := d.Flush(); ok {
		t.Fatal("flush twice")
	}
}

func TestDecoderCapsJoinedLines(t *testing.T) {
	d := NewDecoder()
	chunk := strings.Repeat("x", 40<<10)
	d.Decode("2024-05-01T10:00:00Z stdout P " + chunk)
	d.Decode("2024-05-01T10:00:00Z stdout P " + chunk)
	got, _ := d.Decode("2024-05-01T10:00:00Z stdout F end")
	if len(got.Text) != maxLineBytes {
		t.Fatalf("joined length %d, want cap %d", len(got.Text), maxLineBytes)
	}
}

func TestDecoderDockerJSON(t *testing.T) {
	d := NewDecoder()
	if _, ok := d.Decode(`{"log":"first half ","stream":"stdout","time":"2024-05-01T10:00:00.5Z"}`); ok {
		t.Fatal("partial json-file line should be buffered")
	}
	got, ok := d.Decode(`{"log":"second half\r\n","stream":"stdout","time":"2024-05-01T10:00:01Z"}`)
	if !ok || got.Text != "first half second half" || got.Stream != "stdout" || got.Time.IsZero() {
		t.Fatalf("docker joined: %+v", got)
	}
	got, ok = d.Decode(`{"log":"err\n","stream":"stderr","time":"2024-05-01T10:00:01Z"}`)
	if !ok || got.Text != "err" || got.Stream != "stderr" {
		t.Fatalf("docker stderr: %+v", got)
	}
}

func TestParseLogPath(t *testing.T) {
	root := filepath.FromSlash("/var/log/pods")
	p := filepath.Join(root, "shop_checkout-7d9f8b6c5-x2x7z_0b6f5a2e-1c2d-4e5f-8a9b-0c1d2e3f4a5b", "app", "3.log")
	ref, ok := ParseLogPath(root, p)
	if !ok || ref.Namespace != "shop" || ref.Pod != "checkout-7d9f8b6c5-x2x7z" ||
		ref.UID != "0b6f5a2e-1c2d-4e5f-8a9b-0c1d2e3f4a5b" || ref.Container != "app" || ref.Restart != 3 {
		t.Fatalf("got %+v %v", ref, ok)
	}
	for _, bad := range []string{
		filepath.Join(root, "ns_pod_uid", "app", "0.log.20240101-000000"),
		filepath.Join(root, "ns_pod", "app", "0.log"),
		filepath.Join(root, "ns_pod_uid", "app", "x.log"),
		filepath.Join(root, "ns_pod_uid", "0.log"),
		filepath.FromSlash("/elsewhere/ns_pod_uid/app/0.log"),
	} {
		if _, ok := ParseLogPath(root, bad); ok {
			t.Errorf("ParseLogPath(%q) should fail", bad)
		}
	}
}

func TestDiscoverLogs(t *testing.T) {
	root := t.TempDir()
	mk := func(rel string) string {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a := mk("shop_api-1_u1/api/0.log")
	mk("shop_api-1_u1/api/0.log.20240101-000000")
	mk("shop_api-1_u1/api/0.log.20240101-000000.gz")
	b := mk("shop_api-1_u1/api/1.log")
	mk("kube-system_dns_u2/coredns/0.log")
	got := DiscoverLogs(root, func(r LogRef) bool { return r.Namespace == "kube-system" })
	if strings.Join(got, ",") != strings.Join([]string{a, b}, ",") {
		t.Fatalf("got %v", got)
	}
}

func boolp(b bool) *bool { return &b }

func testPod(name, ns, uid string) *k8sapi.Pod {
	return &k8sapi.Pod{
		Metadata: k8sapi.ObjectMeta{Name: name, Namespace: ns, UID: uid, Labels: map[string]string{}, Annotations: map[string]string{}},
		Spec:     k8sapi.PodSpec{NodeName: "node-1"},
	}
}

func TestServiceNamePrecedence(t *testing.T) {
	p := testPod("checkout-abc-xyz12", "shop", "u")
	w := Workload{Kind: "Deployment", Name: "checkout-deploy"}
	if got := ServiceName(p, Workload{}); got != "checkout-abc-xyz12" {
		t.Fatalf("pod name fallback: %q", got)
	}
	if got := ServiceName(p, w); got != "checkout-deploy" {
		t.Fatalf("workload: %q", got)
	}
	p.Metadata.Labels["app"] = "app-label"
	if got := ServiceName(p, w); got != "app-label" {
		t.Fatalf("app label: %q", got)
	}
	p.Metadata.Labels["app.kubernetes.io/name"] = "k8s-name"
	if got := ServiceName(p, w); got != "k8s-name" {
		t.Fatalf("app.kubernetes.io/name: %q", got)
	}
	p.Metadata.Annotations[AnnotationService] = "annotated"
	if got := ServiceName(p, w); got != "annotated" {
		t.Fatalf("annotation: %q", got)
	}
}

// Static pods are named <name>-<node> and owned by their Node: the node
// suffix is dropped so one component on several nodes is one service.
func TestServiceNameStaticPod(t *testing.T) {
	p := testPod("etcd-cp-1", "kube-system", "u")
	p.Metadata.OwnerReferences = []k8sapi.OwnerReference{{Kind: "Node", Name: "cp-1", Controller: boolp(true)}}
	if got := ServiceName(p, Workload{}); got != "etcd" {
		t.Fatalf("static pod: %q, want etcd", got)
	}
	// A name that does not end in the node's name is kept.
	p.Metadata.Name = "etcd-other"
	if got := ServiceName(p, Workload{}); got != "etcd-other" {
		t.Fatalf("static pod without node suffix: %q", got)
	}
	// Labels still win.
	p.Metadata.Labels["app"] = "my-etcd"
	if got := ServiceName(p, Workload{}); got != "my-etcd" {
		t.Fatalf("app label on static pod: %q", got)
	}
}

func TestGuessWorkloadFromPodName(t *testing.T) {
	for in, want := range map[string]string{
		"checkout-7d9f8b6c5-x2x7z": "checkout",
		"node-exporter-x2x7z":      "node-exporter",
		"postgres-0":               "postgres",
		"standalone":               "standalone",
		"my-app-v2":                "my-app-v2",
	} {
		if got := guessWorkloadFromPodName(in); got != want {
			t.Errorf("guess(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOwnerResolution(t *testing.T) {
	calls := 0
	get := func(_ context.Context, kind, ns, name string) (k8sapi.ObjectMeta, error) {
		calls++
		switch kind + "/" + name {
		case "ReplicaSet/web-5f6d7c8b9":
			return k8sapi.ObjectMeta{OwnerReferences: []k8sapi.OwnerReference{{Kind: "Deployment", Name: "web", Controller: boolp(true)}}}, nil
		case "Job/backup-28000000":
			return k8sapi.ObjectMeta{OwnerReferences: []k8sapi.OwnerReference{{Kind: "CronJob", Name: "backup", Controller: boolp(true)}}}, nil
		case "ReplicaSet/gone":
			return k8sapi.ObjectMeta{}, &k8sapi.APIError{Code: 404}
		}
		return k8sapi.ObjectMeta{}, errors.New("connection refused")
	}
	r := newOwnerResolver(get)
	owned := func(kind, name string, labels map[string]string) *k8sapi.Pod {
		p := testPod("p", "ns", "u")
		p.Metadata.Labels = labels
		p.Metadata.OwnerReferences = []k8sapi.OwnerReference{{Kind: kind, Name: name, Controller: boolp(true)}}
		return p
	}
	ctx := context.Background()
	cases := []struct {
		pod  *k8sapi.Pod
		want Workload
		ok   bool
	}{
		{owned("ReplicaSet", "web-5f6d7c8b9", nil), Workload{"Deployment", "web"}, true},
		{owned("Job", "backup-28000000", nil), Workload{"CronJob", "backup"}, true},
		{owned("StatefulSet", "db", nil), Workload{"StatefulSet", "db"}, true},
		{owned("DaemonSet", "agent", nil), Workload{"DaemonSet", "agent"}, true},
		{owned("ReplicaSet", "gone", nil), Workload{"ReplicaSet", "gone"}, true},
		// API unavailable: infer the Deployment from pod-template-hash.
		{owned("ReplicaSet", "api-6b7c8d", map[string]string{"pod-template-hash": "6b7c8d"}), Workload{"Deployment", "api"}, true},
		{owned("Node", "node-1", nil), Workload{}, false},
		{testPod("bare", "ns", "u"), Workload{}, false},
	}
	for _, c := range cases {
		got, ok := r.Resolve(ctx, c.pod)
		if got != c.want || ok != c.ok {
			t.Errorf("Resolve(%v) = %+v %v, want %+v %v", c.pod.Metadata.OwnerReferences, got, ok, c.want, c.ok)
		}
	}
	before := calls
	r.Resolve(ctx, owned("ReplicaSet", "web-5f6d7c8b9", nil))
	if calls != before {
		t.Fatal("ReplicaSet owner should be cached")
	}
	r.Resolve(ctx, owned("ReplicaSet", "api-6b7c8d", map[string]string{"pod-template-hash": "6b7c8d"}))
	if calls != before+1 {
		t.Fatal("transient failures must not be cached")
	}
}

func attrMap(attrs []*commonpb.KeyValue) map[string]string {
	m := map[string]string{}
	for _, a := range attrs {
		switch v := a.Value.Value.(type) {
		case *commonpb.AnyValue_StringValue:
			m[a.Key] = v.StringValue
		case *commonpb.AnyValue_IntValue:
			m[a.Key] = strconv.FormatInt(v.IntValue, 10)
		case *commonpb.AnyValue_BoolValue:
			m[a.Key] = map[bool]string{true: "true", false: "false"}[v.BoolValue]
		}
	}
	return m
}

func webPod() *k8sapi.Pod {
	p := testPod("web-5f6d7c8b9-abcde", "shop", "uid-web")
	p.Metadata.Labels = map[string]string{"app.kubernetes.io/name": "web", "app.kubernetes.io/version": "1.2.3", "team": "x", "pod-template-hash": "5f6d7c8b9"}
	p.Metadata.Annotations = map[string]string{"kubectl.kubernetes.io/last-applied-configuration": strings.Repeat("x", 1000), AnnotationLogFormat: "nginx"}
	p.Metadata.OwnerReferences = []k8sapi.OwnerReference{{Kind: "ReplicaSet", Name: "web-5f6d7c8b9", Controller: boolp(true)}}
	p.Spec.Containers = []k8sapi.Container{{Name: "nginx", Image: "docker.io/library/nginx:1.27@sha256:abc"}}
	p.Spec.Containers[0].Resources.Limits = map[string]string{"cpu": "500m", "memory": "256Mi"}
	p.Status = k8sapi.PodStatus{
		Phase: "Running", PodIP: "10.1.0.5", HostIP: "192.168.1.10",
		ContainerStatuses: []k8sapi.ContainerStatus{{Name: "nginx", ContainerID: "containerd://cid-web", RestartCount: 1}},
	}
	return p
}

type eventSink struct {
	mu   sync.Mutex
	logs []*logspb.ResourceLogs
	mets []*metricspb.ResourceMetrics
}

func (s *eventSink) AddLogs(_ context.Context, rl []*logspb.ResourceLogs) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, rl...)
	return nil
}

func (s *eventSink) AddMetrics(_ context.Context, rm []*metricspb.ResourceMetrics) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mets = append(s.mets, rm...)
	return nil
}

func TestStoreAttributesAndIndexes(t *testing.T) {
	host := []*commonpb.KeyValue{otlpx.Str("host.name", "node-1")}
	s := NewStore("node-1", []string{"app.kubernetes.io/name", "team"}, host, nil)
	var evMu sync.Mutex
	var evs []*logspb.LogRecord
	s.onEvent = func(_ *resourcepb.Resource, lr *logspb.LogRecord) {
		evMu.Lock()
		evs = append(evs, lr)
		evMu.Unlock()
	}
	ctx := context.Background()
	s.Replace(ctx, []*k8sapi.Pod{webPod()})
	if !s.Ready() || s.Len() != 1 {
		t.Fatal("store not ready")
	}
	res, format, ok := s.Container("uid-web", "nginx")
	if !ok || format != "nginx" {
		t.Fatalf("container lookup: %v %q", ok, format)
	}
	m := attrMap(res.Attributes)
	want := map[string]string{
		"service.name": "web", "service.version": "1.2.3",
		"k8s.namespace.name": "shop", "k8s.pod.name": "web-5f6d7c8b9-abcde", "k8s.pod.uid": "uid-web",
		"k8s.node.name": "node-1", "k8s.deployment.name": "web", "k8s.replicaset.name": "web-5f6d7c8b9",
		"k8s.container.name": "nginx", "container.name": "shop/web-5f6d7c8b9-abcde/nginx", "container.id": "cid-web",
		"container.runtime": "containerd", "container.image.name": "docker.io/library/nginx", "container.image.tag": "1.27",
		"k8s.pod.label.app.kubernetes.io/name": "web", "k8s.pod.label.team": "x", "host.name": "node-1",
		"k8s.container.restart_count": "1",
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %q, want %q", k, m[k], v)
		}
	}
	if _, ok := m["k8s.pod.label.pod-template-hash"]; ok {
		t.Error("labels outside the allowlist must not be copied")
	}
	if v, _ := s.Pod("uid-web"); len(v.Pod.Metadata.Annotations) != 1 {
		t.Errorf("annotations should be trimmed to nex.io/ and prometheus.io/: %v", v.Pod.Metadata.Annotations)
	}

	if attrs, ok := s.ByIP(netip.MustParseAddr("10.1.0.5")); !ok || attrMap(attrs)["k8s.container.name"] != "nginx" {
		t.Fatalf("by IP: %v", ok)
	}
	if attrs, ok := s.ByContainerID("cid-web"); !ok || attrMap(attrs)["k8s.pod.name"] != "web-5f6d7c8b9-abcde" {
		t.Fatal("by container ID")
	}

	// The container is OOM-killed and restarts.
	p := webPod()
	p.Status.ContainerStatuses[0].RestartCount = 2
	p.Status.ContainerStatuses[0].ContainerID = "containerd://cid-web-2"
	p.Status.ContainerStatuses[0].LastState.Terminated = &k8sapi.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}
	s.Upsert(ctx, p)
	if _, ok := s.ByContainerID("cid-web"); ok {
		t.Error("old container ID should be dropped")
	}
	if _, ok := s.ByContainerID("cid-web-2"); !ok {
		t.Error("new container ID missing")
	}
	// It crashes again with exit code 1.
	p = webPod()
	p.Status.ContainerStatuses[0].RestartCount = 3
	p.Status.ContainerStatuses[0].LastState.Terminated = &k8sapi.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}
	s.Upsert(ctx, p)
	// A no-op update reports nothing.
	s.Upsert(ctx, p)
	evMu.Lock()
	if len(evs) != 2 {
		t.Fatalf("lifecycle events %d, want 2", len(evs))
	}
	oom, die := attrMap(evs[0].Attributes), attrMap(evs[1].Attributes)
	if oom["event.name"] != "container.oom" || evs[0].SeverityText != "ERROR" || oom["nex.event"] != "true" {
		t.Errorf("oom event: %v %s", oom, evs[0].SeverityText)
	}
	if die["event.name"] != "container.die" || die["container.exit_code"] != "1" || !strings.Contains(evs[1].Body.GetStringValue(), "exited with code 1 (Error)") {
		t.Errorf("die event: %v %q", die, evs[1].Body.GetStringValue())
	}
	evMu.Unlock()

	// Host-network pods are not indexed by IP (they share the node's).
	hn := testPod("hostnet", "kube-system", "uid-hn")
	hn.Spec.HostNetwork = true
	hn.Status.PodIP = "192.168.1.10"
	s.Upsert(ctx, hn)
	if _, ok := s.ByIP(netip.MustParseAddr("192.168.1.10")); ok {
		t.Error("host-network pod must not claim the node IP")
	}
	if len(s.Pods()) != 2 {
		t.Fatal("pods snapshot")
	}
	s.Delete(webPod())
	if _, ok := s.ByIP(netip.MustParseAddr("10.1.0.5")); ok {
		t.Error("deleted pod still indexed")
	}
	if _, _, ok := s.Container("uid-web", "nginx"); ok {
		t.Error("deleted pod still known")
	}
}

// Static pods: the kubelet names log directories (and kubelet stats) after
// the config hash, not the API mirror pod's UID; both must find the pod.
func TestStoreStaticPodByConfigHash(t *testing.T) {
	s := NewStore("cp-1", nil, nil, nil)
	p := testPod("etcd-cp-1", "kube-system", "mirror-uid")
	p.Metadata.Labels["component"] = "etcd"
	p.Metadata.Annotations[AnnotationMirror] = "3212047509f1717764caf2a36bd97354"
	p.Metadata.Annotations["kubernetes.io/config.seen"] = "2026-12-20T13:35:36Z" // trimmed
	p.Metadata.OwnerReferences = []k8sapi.OwnerReference{{Kind: "Node", Name: "cp-1", Controller: boolp(true)}}
	p.Spec.Containers = []k8sapi.Container{{Name: "etcd", Image: "registry.k8s.io/etcd:3.5"}}
	p.Status.ContainerStatuses = []k8sapi.ContainerStatus{{Name: "etcd", ContainerID: "containerd://cid-etcd"}}
	s.Replace(context.Background(), []*k8sapi.Pod{p})

	for _, uid := range []string{"mirror-uid", "3212047509f1717764caf2a36bd97354"} {
		res, _, ok := s.Container(uid, "etcd")
		if !ok {
			t.Fatalf("container lookup by %s failed", uid)
		}
		m := attrMap(res.Attributes)
		if m["service.name"] != "etcd" || m["container.name"] != "kube-system/etcd-cp-1/etcd" || m["k8s.pod.uid"] != "mirror-uid" {
			t.Errorf("by %s: %v", uid, m)
		}
		if _, ok := s.Pod(uid); !ok {
			t.Errorf("pod lookup by %s failed", uid)
		}
	}
	if v, _ := s.Pod("mirror-uid"); len(v.Pod.Metadata.Annotations) != 1 {
		t.Errorf("only the mirror annotation should be kept: %v", v.Pod.Metadata.Annotations)
	}
	s.Delete(p)
	if _, _, ok := s.Container("3212047509f1717764caf2a36bd97354", "etcd"); ok {
		t.Error("deleted static pod still known by its config hash")
	}
}

func TestEnrichFromPeer(t *testing.T) {
	s := NewStore("node-1", nil, []*commonpb.KeyValue{otlpx.Str("host.name", "node-1")}, nil)
	s.Replace(context.Background(), []*k8sapi.Pod{webPod()})

	res := &resourcepb.Resource{Attributes: []*commonpb.KeyValue{otlpx.Str("service.name", "unknown_service:java")}}
	s.EnrichFromPeer(netip.MustParseAddr("::ffff:10.1.0.5"), res)
	m := attrMap(res.Attributes)
	if m["service.name"] != "web" || m["k8s.pod.name"] != "web-5f6d7c8b9-abcde" || m["k8s.namespace.name"] != "shop" {
		t.Fatalf("enriched: %v", m)
	}
	if _, ok := m["host.name"]; ok {
		t.Error("host attributes are the receiver's job")
	}

	res = &resourcepb.Resource{Attributes: []*commonpb.KeyValue{otlpx.Str("service.name", "checkout"), otlpx.Str("k8s.namespace.name", "custom")}}
	s.EnrichFromPeer(netip.MustParseAddr("10.1.0.5"), res)
	m = attrMap(res.Attributes)
	if m["service.name"] != "checkout" || m["k8s.namespace.name"] != "custom" {
		t.Fatalf("SDK-set attributes must win: %v", m)
	}

	res = &resourcepb.Resource{}
	s.EnrichFromPeer(netip.MustParseAddr("10.9.9.9"), res)
	if len(res.Attributes) != 0 {
		t.Fatal("unknown peer must not be enriched")
	}
	var nilStore *Store
	nilStore.EnrichFromPeer(netip.MustParseAddr("10.1.0.5"), res) // no panic
}

func TestDockerSinkEnrichesByContainerID(t *testing.T) {
	s := NewStore("node-1", nil, nil, nil)
	s.Replace(context.Background(), []*k8sapi.Pod{webPod()})
	inner := &eventSink{}
	ds := s.WrapDockerSink(inner)
	orig := &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
		otlpx.Str("service.name", "k8s_nginx_web"), otlpx.Str("container.id", "cid-web"), otlpx.Str("container.name", "k8s_nginx_web"),
	}}
	other := &resourcepb.Resource{Attributes: []*commonpb.KeyValue{otlpx.Str("container.id", "unrelated")}}
	_ = ds.AddMetrics(context.Background(), []*metricspb.ResourceMetrics{{Resource: orig}, {Resource: other}})
	_ = ds.AddLogs(context.Background(), []*logspb.ResourceLogs{{Resource: orig}})
	got := attrMap(inner.mets[0].Resource.Attributes)
	if got["service.name"] != "web" || got["k8s.pod.name"] == "" || got["container.name"] != "k8s_nginx_web" {
		t.Fatalf("enriched: %v", got)
	}
	if len(orig.Attributes) != 3 {
		t.Fatal("the Docker collector's resource must not be modified")
	}
	if inner.mets[1].Resource != other {
		t.Fatal("unrelated containers pass through")
	}
	if attrMap(inner.logs[0].Resource.Attributes)["service.name"] != "web" {
		t.Fatal("logs not enriched")
	}
}

func TestScrapeTargets(t *testing.T) {
	s := NewStore("node-1", nil, nil, nil)
	scraped := webPod()
	scraped.Metadata.Annotations = map[string]string{AnnotationScrape: "true", AnnotationPort: "9113", AnnotationPath: "/stats"}
	scraped.Spec.Containers[0].Ports = []k8sapi.ContainerPort{{ContainerPort: 9113}}
	optedOut := testPod("quiet", "shop", "uid-quiet")
	optedOut.Metadata.Annotations = map[string]string{AnnotationScrape: "true", AnnotationCollect: "false"}
	optedOut.Status = k8sapi.PodStatus{Phase: "Running", PodIP: "10.1.0.6"}
	plain := testPod("plain", "shop", "uid-plain")
	plain.Status = k8sapi.PodStatus{Phase: "Running", PodIP: "10.1.0.7"}
	s.Replace(context.Background(), []*k8sapi.Pod{scraped, optedOut, plain})

	got := s.ScrapeTargets()
	if len(got) != 1 {
		t.Fatalf("targets %+v", got)
	}
	c := got[0]
	if c.IPs["pod"] != "10.1.0.5" || c.Labels["nex.scrape"] != "true" || c.Labels["nex.scrape.port"] != "9113" || c.Labels["nex.scrape.path"] != "/stats" {
		t.Fatalf("target %+v", c)
	}
	if attrMap(c.Resource.Attributes)["k8s.container.name"] != "nginx" {
		t.Fatal("target should carry the exposing container's attributes")
	}
	if !s.Excluded("uid-quiet") || s.Excluded("uid-plain") {
		t.Fatal("Excluded")
	}
}

func TestParseQuantity(t *testing.T) {
	for in, want := range map[string]float64{
		"500m": 0.5, "2": 2, "128Mi": 128 << 20, "1Gi": 1 << 30, "1G": 1e9, "1.5": 1.5, "1e3": 1000, "100k": 1e5,
	} {
		if got, ok := ParseQuantity(in); !ok || got != want {
			t.Errorf("ParseQuantity(%q) = %v %v, want %v", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "abc", "-1", "1Zi"} {
		if _, ok := ParseQuantity(bad); ok {
			t.Errorf("ParseQuantity(%q) should fail", bad)
		}
	}
}
