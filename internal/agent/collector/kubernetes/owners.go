package kubernetes

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/xyz0kRATOS/nex/internal/agent/k8sapi"
)

// Workload is the top-level controller of a pod.
type Workload struct {
	Kind string // Deployment, StatefulSet, DaemonSet, Job, CronJob, ReplicaSet
	Name string
}

// attrKey returns the OTel resource attribute for the workload's kind.
func (w Workload) attrKey() string {
	switch w.Kind {
	case "Deployment":
		return "k8s.deployment.name"
	case "ReplicaSet":
		return "k8s.replicaset.name"
	case "StatefulSet":
		return "k8s.statefulset.name"
	case "DaemonSet":
		return "k8s.daemonset.name"
	case "Job":
		return "k8s.job.name"
	case "CronJob":
		return "k8s.cronjob.name"
	}
	return ""
}

// getMetaFunc fetches an object's metadata (kind is ReplicaSet or Job).
type getMetaFunc func(ctx context.Context, kind, namespace, name string) (k8sapi.ObjectMeta, error)

// APIGetMeta fetches ReplicaSet and Job metadata from the API server.
func APIGetMeta(c *k8sapi.Client) getMetaFunc {
	return func(ctx context.Context, kind, ns, name string) (k8sapi.ObjectMeta, error) {
		var path string
		switch kind {
		case "ReplicaSet":
			path = "/apis/apps/v1/namespaces/" + ns + "/replicasets/" + name
		case "Job":
			path = "/apis/batch/v1/namespaces/" + ns + "/jobs/" + name
		default:
			return k8sapi.ObjectMeta{}, nil
		}
		var w k8sapi.Workload
		err := c.Get(ctx, path, nil, &w)
		return w.Metadata, err
	}
}

// ownerResolver walks ownerReferences up to the workload users think in:
// Pod -> ReplicaSet -> Deployment and Pod -> Job -> CronJob need one lookup
// each, which is cached (ownership of a ReplicaSet or Job never changes).
type ownerResolver struct {
	get     getMetaFunc
	timeout time.Duration
	max     int

	mu    sync.Mutex
	cache map[string]Workload
}

func newOwnerResolver(get getMetaFunc) *ownerResolver {
	return &ownerResolver{get: get, timeout: 5 * time.Second, max: 1024, cache: map[string]Workload{}}
}

// Resolve returns the pod's workload, or false for bare pods and static
// (node-owned) pods.
func (r *ownerResolver) Resolve(ctx context.Context, pod *k8sapi.Pod) (Workload, bool) {
	ref, ok := k8sapi.ControllerOf(pod.Metadata)
	if !ok {
		return Workload{}, false
	}
	ns := pod.Metadata.Namespace
	switch ref.Kind {
	case "StatefulSet", "DaemonSet", "Deployment", "CronJob":
		return Workload{Kind: ref.Kind, Name: ref.Name}, true
	case "ReplicaSet", "Job":
	default:
		return Workload{}, false // e.g. Node (static pods)
	}
	key := ref.Kind + "/" + ns + "/" + ref.Name
	r.mu.Lock()
	w, hit := r.cache[key]
	r.mu.Unlock()
	if hit {
		return w, true
	}
	w = Workload{Kind: ref.Kind, Name: ref.Name}
	cacheable := true
	if r.get != nil {
		gctx, cancel := context.WithTimeout(ctx, r.timeout)
		meta, err := r.get(gctx, ref.Kind, ns, ref.Name)
		cancel()
		switch {
		case err == nil:
			if up, ok := k8sapi.ControllerOf(meta); ok {
				if (ref.Kind == "ReplicaSet" && up.Kind == "Deployment") || (ref.Kind == "Job" && up.Kind == "CronJob") {
					w = Workload{Kind: up.Kind, Name: up.Name}
				}
			}
		case k8sapi.IsNotFound(err):
		default:
			cacheable = false // transient (or RBAC): use the heuristic now, retry later
			w = guessOwner(pod, ref)
		}
	} else {
		w = guessOwner(pod, ref)
	}
	if cacheable {
		r.mu.Lock()
		if len(r.cache) >= r.max {
			clear(r.cache) // simple bound; entries are cheap to re-fetch
		}
		r.cache[key] = w
		r.mu.Unlock()
	}
	return w, true
}

// guessOwner infers a Deployment from a ReplicaSet named
// <deployment>-<pod-template-hash> when the API cannot be asked.
func guessOwner(pod *k8sapi.Pod, ref k8sapi.OwnerReference) Workload {
	if ref.Kind == "ReplicaSet" {
		if h := pod.Metadata.Labels["pod-template-hash"]; h != "" {
			if d, ok := strings.CutSuffix(ref.Name, "-"+h); ok && d != "" {
				return Workload{Kind: "Deployment", Name: d}
			}
		}
	}
	return Workload{Kind: ref.Kind, Name: ref.Name}
}

// Annotations understood by nex on pods.
const (
	AnnotationService   = "nex.io/service"    // overrides service.name
	AnnotationLogFormat = "nex.io/log-format" // log parser: nginx, postgres, mysql, redis, caddy, auto
	AnnotationCollect   = "nex.io/collect"    // "false": skip this pod's logs and scrape targets
)

// ServiceName derives service.name, in order of precedence: the
// nex.io/service annotation, the app.kubernetes.io/name label, the app label,
// the owning workload's name, then the pod name. Static pods (owned by their
// Node) are named <name>-<node> by the kubelet: the node suffix is dropped so
// that, e.g., every control-plane node's etcd is one service.
func ServiceName(pod *k8sapi.Pod, w Workload) string {
	m := pod.Metadata
	for _, v := range []string{m.Annotations[AnnotationService], m.Labels["app.kubernetes.io/name"], m.Labels["app"], w.Name} {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	if ref, ok := k8sapi.ControllerOf(m); ok && ref.Kind == "Node" && ref.Name != "" {
		if base, ok := strings.CutSuffix(m.Name, "-"+ref.Name); ok && base != "" {
			return base
		}
	}
	return m.Name
}

// guessWorkloadFromPodName strips the generated suffixes from a pod name
// (<deployment>-<hash>-<5 chars>, <daemonset>-<5 chars>, <statefulset>-<n>)
// for objects we cannot look up (e.g. events about pods already gone).
func guessWorkloadFromPodName(name string) string {
	parts := strings.Split(name, "-")
	if len(parts) >= 3 && isGenerated(parts[len(parts)-1], 5) && isGenerated(parts[len(parts)-2], 0) {
		return strings.Join(parts[:len(parts)-2], "-")
	}
	if len(parts) >= 2 && (isGenerated(parts[len(parts)-1], 5) || isDigits(parts[len(parts)-1])) {
		return strings.Join(parts[:len(parts)-1], "-")
	}
	return name
}

// isGenerated reports whether s looks like a Kubernetes generated suffix:
// n chars (any of 6..10 when n is 0) from the "bcdfghjklmnpqrstvwxz2456789"
// alphabet.
func isGenerated(s string, n int) bool {
	if n > 0 && len(s) != n {
		return false
	}
	if n == 0 && (len(s) < 6 || len(s) > 10) {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("bcdfghjklmnpqrstvwxz2456789", c) {
			return false
		}
	}
	return true
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
