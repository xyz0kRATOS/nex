package kubernetes

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/xyz0kRATOS/nex/internal/agent/integrations"
	"github.com/xyz0kRATOS/nex/internal/agent/k8sapi"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// Store is the agent's view of the pods on its node, kept current by a
// list+watch filtered to spec.nodeName, so its size is bounded by the node's
// pod capacity (110 by default). It precomputes each container's resource
// attributes, so lookups on the hot path (every log batch) are map reads.
type Store struct {
	node      string
	podLabels []string
	hostAttrs []*commonpb.KeyValue
	owners    *ownerResolver
	// onEvent receives container lifecycle records (restarts, OOM kills)
	// detected from pod status changes.
	onEvent func(res *resourcepb.Resource, lr *logspb.LogRecord)

	mu    sync.RWMutex
	pods  map[string]*podInfo // by UID
	byIP  map[netip.Addr]string
	byCID map[string]containerRef // container ID (without runtime prefix)
	// Static pods: the kubelet names their log directories and stats after
	// the pod's config hash, which differs from the API (mirror) pod's UID.
	byHash map[string]string // config hash -> UID
	ready  bool              // first list done
}

// AnnotationMirror is set by the kubelet on the API object of a static pod
// (its "mirror pod") to the pod's config hash: the UID the kubelet uses in
// /var/log/pods/<ns>_<pod>_<uid>/ and in /stats/summary.
const AnnotationMirror = "kubernetes.io/config.mirror"

type containerRef struct{ uid, container string }

type podInfo struct {
	pod        *k8sapi.Pod
	workload   Workload
	service    string
	podRes     *resourcepb.Resource            // pod-level attributes (OTLP from the pod)
	containers map[string]*resourcepb.Resource // by container name
	formats    map[string]string               // log format by container name
	limits     map[string]limits
	restarts   map[string]int
	collect    bool
}

type limits struct {
	cpu float64 // cores
	mem int64   // bytes
}

// NewStore returns an empty store. owners may be nil (no API lookups).
func NewStore(node string, podLabels []string, hostAttrs []*commonpb.KeyValue, get getMetaFunc) *Store {
	return &Store{
		node: node, podLabels: podLabels, hostAttrs: hostAttrs, owners: newOwnerResolver(get),
		pods: map[string]*podInfo{}, byIP: map[netip.Addr]string{}, byCID: map[string]containerRef{},
		byHash: map[string]string{},
	}
}

// Ready reports whether the initial pod list has been loaded.
func (s *Store) Ready() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ready
}

// Len returns the number of pods known.
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.pods)
}

// Replace loads a full pod list (after a list or re-list).
func (s *Store) Replace(ctx context.Context, pods []*k8sapi.Pod) {
	infos := make(map[string]*podInfo, len(pods))
	for _, p := range pods {
		trim(p)
		infos[p.Metadata.UID] = s.build(ctx, p)
	}
	var evs []lifecycleEvent
	s.mu.Lock()
	// Compare restart counts with the previous view so a re-list reports
	// restarts that happened while the watch was down (and not older ones).
	for uid, in := range infos {
		if old := s.pods[uid]; old != nil {
			evs = append(evs, diffRestarts(old, in)...)
		}
	}
	s.pods = infos
	s.reindex()
	s.ready = true
	s.mu.Unlock()
	s.emit(evs)
}

// Upsert adds or updates one pod (watch ADDED/MODIFIED).
func (s *Store) Upsert(ctx context.Context, p *k8sapi.Pod) {
	trim(p)
	in := s.build(ctx, p)
	var evs []lifecycleEvent
	s.mu.Lock()
	if old := s.pods[p.Metadata.UID]; old != nil {
		evs = diffRestarts(old, in)
	}
	s.pods[p.Metadata.UID] = in
	s.reindex()
	s.mu.Unlock()
	s.emit(evs)
}

type lifecycleEvent struct {
	res *resourcepb.Resource
	lr  *logspb.LogRecord
}

// emit hands lifecycle records to onEvent outside the lock (the sink may
// block under backpressure).
func (s *Store) emit(evs []lifecycleEvent) {
	if s.onEvent == nil {
		return
	}
	for _, e := range evs {
		s.onEvent(e.res, e.lr)
	}
}

// Delete removes a pod (watch DELETED).
func (s *Store) Delete(p *k8sapi.Pod) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pods, p.Metadata.UID)
	s.reindex()
}

// reindex rebuilds the IP and container ID indexes (s.mu held). Pods are few,
// so a rebuild is cheaper to get right than incremental maintenance.
func (s *Store) reindex() {
	clear(s.byIP)
	clear(s.byCID)
	clear(s.byHash)
	for uid, in := range s.pods {
		p := in.pod
		if h := p.Metadata.Annotations[AnnotationMirror]; h != "" && h != uid {
			s.byHash[h] = uid
		}
		if !p.Spec.HostNetwork { // host-network pods share the node's IP: ambiguous
			ips := []string{p.Status.PodIP}
			for _, ip := range p.Status.PodIPs {
				ips = append(ips, ip.IP)
			}
			for _, ip := range ips {
				if a, err := netip.ParseAddr(ip); err == nil {
					s.byIP[a.Unmap()] = uid
				}
			}
		}
		for _, cs := range allStatuses(p) {
			if _, id := k8sapi.SplitContainerID(cs.ContainerID); id != "" {
				s.byCID[id] = containerRef{uid: uid, container: cs.Name}
			}
		}
	}
}

func allStatuses(p *k8sapi.Pod) []k8sapi.ContainerStatus {
	return append(append([]k8sapi.ContainerStatus(nil), p.Status.ContainerStatuses...), p.Status.InitContainerStatuses...)
}

// trim drops annotations nex does not read (kubectl's last-applied
// configuration alone can be many KiB per pod).
func trim(p *k8sapi.Pod) {
	for k := range p.Metadata.Annotations {
		if !strings.HasPrefix(k, "nex.io/") && !strings.HasPrefix(k, "prometheus.io/") && k != AnnotationMirror {
			delete(p.Metadata.Annotations, k)
		}
	}
	p.Metadata.ResourceVersion = ""
}

// build computes a pod's attributes (outside the lock: owner resolution may
// call the API).
func (s *Store) build(ctx context.Context, p *k8sapi.Pod) *podInfo {
	w, _ := s.owners.Resolve(ctx, p)
	in := &podInfo{
		pod: p, workload: w, service: ServiceName(p, w),
		containers: map[string]*resourcepb.Resource{},
		formats:    map[string]string{},
		limits:     map[string]limits{},
		restarts:   map[string]int{},
		collect:    !strings.EqualFold(p.Metadata.Annotations[AnnotationCollect], "false"),
	}
	base := s.podAttrs(p, w, in.service)
	in.podRes = s.resource(base)
	specs := map[string]k8sapi.Container{}
	for _, c := range append(append([]k8sapi.Container(nil), p.Spec.Containers...), p.Spec.InitContainers...) {
		specs[c.Name] = c
		in.limits[c.Name] = parseLimits(c.Resources.Limits)
	}
	statuses := map[string]k8sapi.ContainerStatus{}
	for _, cs := range allStatuses(p) {
		statuses[cs.Name] = cs
		in.restarts[cs.Name] = cs.RestartCount
	}
	for name, spec := range specs {
		attrs := append([]*commonpb.KeyValue(nil), base...)
		attrs = append(attrs,
			otlpx.Str("k8s.container.name", name),
			otlpx.Str("container.name", containerName(p.Metadata.Namespace, p.Metadata.Name, name)))
		image := spec.Image
		if cs, ok := statuses[name]; ok {
			if rt, id := k8sapi.SplitContainerID(cs.ContainerID); id != "" {
				attrs = append(attrs, otlpx.Str("container.id", id))
				if rt != "" {
					attrs = append(attrs, otlpx.Str("container.runtime", rt))
				}
			}
			attrs = append(attrs, otlpx.Int("k8s.container.restart_count", int64(cs.RestartCount)))
		}
		if image != "" {
			n, tag := splitImage(image)
			attrs = append(attrs, otlpx.Str("container.image.name", n))
			if tag != "" {
				attrs = append(attrs, otlpx.Str("container.image.tag", tag))
			}
		}
		in.containers[name] = s.resource(attrs)
		format := p.Metadata.Annotations[AnnotationLogFormat]
		if format == "" {
			format = integrations.ImageFormat(image)
		}
		in.formats[name] = format
	}
	return in
}

// podAttrs are the attributes shared by everything from a pod.
func (s *Store) podAttrs(p *k8sapi.Pod, w Workload, service string) []*commonpb.KeyValue {
	m := p.Metadata
	attrs := []*commonpb.KeyValue{
		otlpx.Str("service.name", service),
		otlpx.Str("k8s.namespace.name", m.Namespace),
		otlpx.Str("k8s.pod.name", m.Name),
		otlpx.Str("k8s.pod.uid", m.UID),
	}
	if node := p.Spec.NodeName; node != "" {
		attrs = append(attrs, otlpx.Str("k8s.node.name", node))
	}
	if v := m.Labels["app.kubernetes.io/version"]; v != "" {
		attrs = append(attrs, otlpx.Str("service.version", v))
	}
	if k := w.attrKey(); k != "" {
		attrs = append(attrs, otlpx.Str(k, w.Name))
	}
	// A Deployment's pods also carry their ReplicaSet (one per rollout).
	if ref, ok := k8sapi.ControllerOf(m); ok && ref.Kind == "ReplicaSet" && w.Kind == "Deployment" {
		attrs = append(attrs, otlpx.Str("k8s.replicaset.name", ref.Name))
	}
	if ref, ok := k8sapi.ControllerOf(m); ok && ref.Kind == "Job" && w.Kind == "CronJob" {
		attrs = append(attrs, otlpx.Str("k8s.job.name", ref.Name))
	}
	for _, l := range s.podLabels {
		if v, ok := m.Labels[l]; ok {
			attrs = append(attrs, otlpx.Str("k8s.pod.label."+l, v))
		}
	}
	return attrs
}

func (s *Store) resource(attrs []*commonpb.KeyValue) *resourcepb.Resource {
	r := &resourcepb.Resource{Attributes: attrs}
	otlpx.SetMissing(r, s.hostAttrs)
	return r
}

// get returns a pod by its UID, or by the config hash a static pod's log
// files and kubelet stats are named after. Callers hold s.mu.
func (s *Store) get(uid string) *podInfo {
	if in := s.pods[uid]; in != nil {
		return in
	}
	if id, ok := s.byHash[uid]; ok {
		return s.pods[id]
	}
	return nil
}

// Container returns the resource and log format of a pod's container (uid
// as in the log path: a static pod's config hash works too).
func (s *Store) Container(uid, container string) (*resourcepb.Resource, string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	in := s.get(uid)
	if in == nil {
		return nil, "", false
	}
	r, ok := in.containers[container]
	return r, in.formats[container], ok
}

// Excluded reports whether a pod opted out of collection (nex.io/collect: "false").
func (s *Store) Excluded(uid string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	in := s.get(uid)
	return in != nil && !in.collect
}

// ByIP returns the pod-level attributes of the pod with this IP (and the
// container's, when the pod has exactly one).
func (s *Store) ByIP(ip netip.Addr) ([]*commonpb.KeyValue, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	in := s.pods[s.byIP[ip.Unmap()]]
	if in == nil {
		return nil, false
	}
	if len(in.pod.Spec.Containers) == 1 {
		if r := in.containers[in.pod.Spec.Containers[0].Name]; r != nil {
			return r.Attributes, true
		}
	}
	return in.podRes.Attributes, true
}

// ByContainerID returns the attributes of the container with this runtime ID.
func (s *Store) ByContainerID(id string) ([]*commonpb.KeyValue, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ref, ok := s.byCID[id]
	if !ok {
		return nil, false
	}
	in := s.pods[ref.uid]
	if in == nil || in.containers[ref.container] == nil {
		return nil, false
	}
	return in.containers[ref.container].Attributes, true
}

// PodView is a read-only snapshot of one pod for scrape discovery and
// kubelet metrics.
type PodView struct {
	Pod        *k8sapi.Pod
	Resource   *resourcepb.Resource
	Containers map[string]*resourcepb.Resource
	Collect    bool
	limits     map[string]limits
	restarts   map[string]int
}

// Pods returns a snapshot of the node's pods, sorted by namespace/name.
func (s *Store) Pods() []PodView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]PodView, 0, len(s.pods))
	for _, in := range s.pods {
		out = append(out, PodView{
			Pod: in.pod, Resource: in.podRes, Containers: in.containers, Collect: in.collect,
			limits: in.limits, restarts: in.restarts,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Pod.Metadata, out[j].Pod.Metadata
		return a.Namespace+"/"+a.Name < b.Namespace+"/"+b.Name
	})
	return out
}

// Pod returns one pod's view by UID (or a static pod's config hash).
func (s *Store) Pod(uid string) (PodView, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	in := s.get(uid)
	if in == nil {
		return PodView{}, false
	}
	return PodView{
		Pod: in.pod, Resource: in.podRes, Containers: in.containers, Collect: in.collect,
		limits: in.limits, restarts: in.restarts,
	}, true
}

// diffRestarts reports containers whose restart count went up, as the same
// records the Docker collector emits for die/oom events, so incidents treat a
// crash-looping pod like a crash-looping container.
func diffRestarts(old, cur *podInfo) []lifecycleEvent {
	var out []lifecycleEvent
	for _, cs := range allStatuses(cur.pod) {
		prev, ok := old.restarts[cs.Name]
		if !ok || cs.RestartCount <= prev {
			continue
		}
		res := cur.containers[cs.Name]
		if res == nil {
			res = cur.podRes
		}
		out = append(out, lifecycleEvent{res, restartRecord(cur.pod, cs)})
	}
	return out
}

func restartRecord(p *k8sapi.Pod, cs k8sapi.ContainerStatus) *logspb.LogRecord {
	ts := time.Now()
	t := cs.LastState.Terminated
	if t != nil && t.FinishedAt != nil {
		ts = *t.FinishedAt
	}
	attrs := []*commonpb.KeyValue{otlpx.Bool("nex.event", true), otlpx.Int("k8s.container.restart_count", int64(cs.RestartCount))}
	sevNum, sevText := logspb.SeverityNumber_SEVERITY_NUMBER_WARN, "WARN"
	var body string
	switch {
	case t != nil && t.Reason == "OOMKilled":
		attrs = append(attrs, otlpx.Str("event.name", "container.oom"), otlpx.Str("container.exit_code", fmt.Sprint(t.ExitCode)))
		sevNum, sevText = logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, "ERROR"
		body = fmt.Sprintf("container %s in pod %s/%s killed: out of memory (OOMKilled)", cs.Name, p.Metadata.Namespace, p.Metadata.Name)
	case t != nil:
		attrs = append(attrs, otlpx.Str("event.name", "container.die"), otlpx.Str("container.exit_code", fmt.Sprint(t.ExitCode)))
		body = fmt.Sprintf("container %s in pod %s/%s exited with code %d", cs.Name, p.Metadata.Namespace, p.Metadata.Name, t.ExitCode)
		if t.Reason != "" {
			body += " (" + t.Reason + ")"
			attrs = append(attrs, otlpx.Str("k8s.container.terminated.reason", t.Reason))
		}
		if t.ExitCode == 0 {
			sevNum, sevText = logspb.SeverityNumber_SEVERITY_NUMBER_INFO, "INFO"
		}
	default:
		attrs = append(attrs, otlpx.Str("event.name", "container.restart"))
		body = fmt.Sprintf("container %s in pod %s/%s restarted", cs.Name, p.Metadata.Namespace, p.Metadata.Name)
	}
	return &logspb.LogRecord{
		TimeUnixNano:         uint64(ts.UnixNano()),
		ObservedTimeUnixNano: uint64(time.Now().UnixNano()),
		SeverityNumber:       sevNum, SeverityText: sevText,
		Body:       otlpx.StrValue(body),
		Attributes: attrs,
	}
}

// containerName is the container.name nex shows and filters on
// (container:shop/* selects a namespace, container:*/web-*/* a workload's pods).
func containerName(namespace, pod, container string) string {
	return namespace + "/" + pod + "/" + container
}

// splitImage splits "registry/repo/name:tag@sha256:..." into name and tag.
func splitImage(image string) (name, tag string) {
	name, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
		name, tag = name[:i], name[i+1:]
	}
	return name, tag
}
