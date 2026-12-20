package kubernetes

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/xyz0kRATOS/nex/internal/agent/k8sapi"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

var eventsScope = &commonpb.InstrumentationScope{Name: "nex-agent/k8s-events"}

// getPodFunc fetches a pod (for events about pods on other nodes).
type getPodFunc func(ctx context.Context, namespace, name string) (*k8sapi.Pod, error)

// eventConverter turns cluster events into log records. Events about pods
// are attributed to the pod's service (looked up via the API, cached), so a
// FailedScheduling or BackOff shows up under the service it hurts.
type eventConverter struct {
	store  *Store
	getPod getPodFunc
	owners *ownerResolver

	mu    sync.Mutex
	cache map[string]podCacheEntry
	max   int
	ttl   time.Duration
	now   func() time.Time
}

type podCacheEntry struct {
	attrs []*commonpb.KeyValue
	at    time.Time
}

func newEventConverter(store *Store, getPod getPodFunc, get getMetaFunc) *eventConverter {
	return &eventConverter{
		store: store, getPod: getPod, owners: newOwnerResolver(get),
		cache: map[string]podCacheEntry{}, max: 512, ttl: 5 * time.Minute, now: time.Now,
	}
}

// convert renders one event (ADDED or MODIFIED: a repeat bumps its count).
func (ec *eventConverter) convert(ctx context.Context, e *k8sapi.Event) ([]*logspb.ResourceLogs, bool) {
	if e.Reason == "" && e.Message == "" {
		return nil, false
	}
	ts := eventTime(e)
	sevNum, sevText := logspb.SeverityNumber_SEVERITY_NUMBER_INFO, "INFO"
	if strings.EqualFold(e.Type, "Warning") {
		sevNum, sevText = logspb.SeverityNumber_SEVERITY_NUMBER_WARN, "WARN"
	}
	obj := e.InvolvedObject
	body := strings.TrimSpace(e.Message)
	if e.Reason != "" {
		body = e.Reason + ": " + body
	}
	count := e.Count
	if e.Series != nil && e.Series.Count > count {
		count = e.Series.Count
	}
	attrs := []*commonpb.KeyValue{
		otlpx.Str("k8s.event.reason", e.Reason),
		otlpx.Str("k8s.event.type", e.Type),
		otlpx.Str("k8s.object.kind", obj.Kind),
		otlpx.Str("k8s.object.name", obj.Name),
		otlpx.Str("k8s.event.uid", e.Metadata.UID),
	}
	if count > 1 {
		attrs = append(attrs, otlpx.Int("k8s.event.count", int64(count)))
	}
	if obj.FieldPath != "" {
		attrs = append(attrs, otlpx.Str("k8s.object.field_path", obj.FieldPath))
	}
	if src := firstNonEmpty(e.Source.Component, e.ReportingComponent); src != "" {
		attrs = append(attrs, otlpx.Str("k8s.event.source", src))
	}
	lr := &logspb.LogRecord{
		TimeUnixNano:         uint64(ts.UnixNano()),
		ObservedTimeUnixNano: uint64(ec.now().UnixNano()),
		SeverityNumber:       sevNum, SeverityText: sevText,
		Body:       otlpx.StrValue(body),
		Attributes: attrs,
	}
	res := &resourcepb.Resource{Attributes: ec.resourceAttrs(ctx, e)}
	return []*logspb.ResourceLogs{{
		Resource:  res,
		ScopeLogs: []*logspb.ScopeLogs{{Scope: eventsScope, LogRecords: []*logspb.LogRecord{lr}}},
	}}, true
}

func (ec *eventConverter) resourceAttrs(ctx context.Context, e *k8sapi.Event) []*commonpb.KeyValue {
	obj := e.InvolvedObject
	ns := firstNonEmpty(obj.Namespace, e.Metadata.Namespace)
	host := e.Source.Host
	switch obj.Kind {
	case "Pod":
		if attrs := ec.podAttrs(ctx, ns, obj.Name, obj.UID); attrs != nil {
			return withNode(attrs, host)
		}
		return withNode([]*commonpb.KeyValue{
			otlpx.Str("service.name", guessWorkloadFromPodName(obj.Name)),
			otlpx.Str("k8s.namespace.name", ns),
			otlpx.Str("k8s.pod.name", obj.Name),
		}, host)
	case "Node":
		return []*commonpb.KeyValue{
			otlpx.Str("service.name", "kubernetes"),
			otlpx.Str("k8s.node.name", obj.Name),
			otlpx.Str("host.name", obj.Name),
		}
	}
	attrs := []*commonpb.KeyValue{otlpx.Str("service.name", "kubernetes")}
	if ns != "" {
		attrs = append(attrs, otlpx.Str("k8s.namespace.name", ns))
	}
	w := Workload{Kind: obj.Kind, Name: obj.Name}
	if w.Kind == "ReplicaSet" {
		// <deployment>-<pod-template-hash>
		if i := strings.LastIndexByte(w.Name, '-'); i > 0 && isGenerated(w.Name[i+1:], 0) {
			w = Workload{Kind: "Deployment", Name: w.Name[:i]}
		}
	}
	if k := w.attrKey(); k != "" {
		attrs[0] = otlpx.Str("service.name", w.Name)
		attrs = append(attrs, otlpx.Str(k, w.Name))
	}
	return withNode(attrs, host)
}

func withNode(attrs []*commonpb.KeyValue, node string) []*commonpb.KeyValue {
	if node != "" && !otlpx.Has(attrs, "k8s.node.name") {
		attrs = append(attrs, otlpx.Str("k8s.node.name", node))
	}
	return attrs
}

// podAttrs returns the attributes of a pod: from the node's store when the
// pod runs here, else fetched (and cached briefly).
func (ec *eventConverter) podAttrs(ctx context.Context, ns, name, uid string) []*commonpb.KeyValue {
	if uid != "" && ec.store != nil {
		if v, ok := ec.store.Pod(uid); ok {
			return withoutHost(v.Resource.Attributes)
		}
	}
	key := ns + "/" + name
	ec.mu.Lock()
	if c, ok := ec.cache[key]; ok && ec.now().Sub(c.at) < ec.ttl {
		ec.mu.Unlock()
		return c.attrs
	}
	ec.mu.Unlock()
	if ec.getPod == nil {
		return nil
	}
	gctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	p, err := ec.getPod(gctx, ns, name)
	cancel()
	var attrs []*commonpb.KeyValue
	if err == nil && p != nil {
		w, _ := ec.owners.Resolve(ctx, p)
		attrs = ec.store.podAttrs(p, w, ServiceName(p, w))
	} else if !k8sapi.IsNotFound(err) {
		return nil // transient: don't cache
	}
	ec.mu.Lock()
	if len(ec.cache) >= ec.max {
		clear(ec.cache)
	}
	ec.cache[key] = podCacheEntry{attrs: attrs, at: ec.now()}
	ec.mu.Unlock()
	return attrs
}

// withoutHost drops the agent's own host attributes: an event is about the
// cluster, not about the node of the agent that reported it.
func withoutHost(attrs []*commonpb.KeyValue) []*commonpb.KeyValue {
	out := make([]*commonpb.KeyValue, 0, len(attrs))
	for _, a := range attrs {
		if !strings.HasPrefix(a.Key, "host.") && !strings.HasPrefix(a.Key, "os.") {
			out = append(out, a)
		}
	}
	return out
}

func eventTime(e *k8sapi.Event) time.Time {
	if e.Series != nil && e.Series.LastObservedTime != nil {
		if t, ok := k8sapi.ParseMicroTime(*e.Series.LastObservedTime); ok {
			return t
		}
	}
	if e.LastTimestamp != nil && !e.LastTimestamp.IsZero() {
		return *e.LastTimestamp
	}
	if e.EventTime != nil {
		if t, ok := k8sapi.ParseMicroTime(*e.EventTime); ok {
			return t
		}
	}
	if e.FirstTimestamp != nil && !e.FirstTimestamp.IsZero() {
		return *e.FirstTimestamp
	}
	return time.Now()
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// APIGetPod fetches a pod from the API server.
func APIGetPod(c *k8sapi.Client) getPodFunc {
	return func(ctx context.Context, ns, name string) (*k8sapi.Pod, error) {
		var p k8sapi.Pod
		if err := c.Get(ctx, fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", ns, name), nil, &p); err != nil {
			return nil, err
		}
		return &p, nil
	}
}
