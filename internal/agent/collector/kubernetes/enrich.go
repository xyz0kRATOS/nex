package kubernetes

import (
	"context"
	"maps"
	"net"
	"net/netip"
	"strconv"
	"strings"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/xyz0kRATOS/nex/internal/agent/collector/prom"
	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// mergeInto adds attrs missing from res. service.name is replaced too when
// the SDK only set its "unknown_service" placeholder.
func mergeInto(res *resourcepb.Resource, attrs []*commonpb.KeyValue) {
	for _, a := range attrs {
		if strings.HasPrefix(a.Key, "host.") || strings.HasPrefix(a.Key, "os.") {
			continue // the receiver fills host attributes itself
		}
		found := false
		for i, cur := range res.Attributes {
			if cur.Key != a.Key {
				continue
			}
			found = true
			if a.Key == "service.name" {
				if v := cur.Value.GetStringValue(); v == "" || strings.HasPrefix(v, "unknown_service") {
					res.Attributes[i] = a
				}
			}
			break
		}
		if !found {
			res.Attributes = append(res.Attributes, a)
		}
	}
}

// EnrichFromPeer adds the k8s attributes of the pod that sent OTLP data
// (identified by its source IP) to res. Attributes the SDK set win.
func (s *Store) EnrichFromPeer(peer netip.Addr, res *resourcepb.Resource) {
	if s == nil || !peer.IsValid() || res == nil {
		return
	}
	if attrs, ok := s.ByIP(peer); ok {
		mergeInto(res, attrs)
	}
}

// DockerSink is what the Docker collector writes to.
type DockerSink interface {
	AddLogs(ctx context.Context, rl []*logspb.ResourceLogs) error
	AddMetrics(ctx context.Context, rm []*metricspb.ResourceMetrics) error
}

// WrapDockerSink adds pod attributes to Docker collector output for
// containers that belong to pods (nodes using the Docker runtime via
// cri-dockerd). Resources are copied, never modified: the Docker collector
// reuses them.
func (s *Store) WrapDockerSink(inner DockerSink) DockerSink { return &dockerSink{inner: inner, s: s} }

type dockerSink struct {
	inner DockerSink
	s     *Store
}

func (d *dockerSink) enriched(res *resourcepb.Resource) *resourcepb.Resource {
	id := otlpx.Get(res.GetAttributes(), "container.id")
	if id == "" {
		return res
	}
	attrs, ok := d.s.ByContainerID(id)
	if !ok {
		return res
	}
	out := &resourcepb.Resource{Attributes: append([]*commonpb.KeyValue(nil), res.Attributes...)}
	for _, a := range attrs {
		switch {
		case a.Key == "service.name":
			// The pod-derived name beats Docker's k8s_<container>_<pod>_... one.
			for i, cur := range out.Attributes {
				if cur.Key == "service.name" {
					out.Attributes[i] = a
				}
			}
		case a.Key == "container.name":
		case !otlpx.Has(out.Attributes, a.Key):
			out.Attributes = append(out.Attributes, a)
		}
	}
	return out
}

func (d *dockerSink) AddLogs(ctx context.Context, rl []*logspb.ResourceLogs) error {
	for _, r := range rl {
		r.Resource = d.enriched(r.Resource)
	}
	return d.inner.AddLogs(ctx, rl)
}

func (d *dockerSink) AddMetrics(ctx context.Context, rm []*metricspb.ResourceMetrics) error {
	for _, r := range rm {
		r.Resource = d.enriched(r.Resource)
	}
	return d.inner.AddMetrics(ctx, rm)
}

// Prometheus pod annotations.
const (
	AnnotationScrape = "prometheus.io/scrape"
	AnnotationPort   = "prometheus.io/port"
	AnnotationPath   = "prometheus.io/path"
	AnnotationScheme = "prometheus.io/scheme"
)

// ScrapeTargets lists this node's pods annotated prometheus.io/scrape: "true",
// in the shape the Prometheus collector's discovery understands. Each agent
// only sees its own node's pods, so every pod is scraped exactly once.
func (s *Store) ScrapeTargets() []prom.Container {
	var out []prom.Container
	for _, v := range s.Pods() {
		p := v.Pod
		a := p.Metadata.Annotations
		if !v.Collect || !strings.EqualFold(a[AnnotationScrape], "true") || p.Status.Phase != "Running" || p.Status.PodIP == "" {
			continue
		}
		labels := map[string]string{prom.LabelScrape: "true"}
		if port := a[AnnotationPort]; port != "" {
			labels[prom.LabelScrapePort] = port
		}
		if path := a[AnnotationPath]; path != "" {
			labels[prom.LabelScrapePath] = path
		}
		if scheme := a[AnnotationScheme]; scheme != "" {
			labels[prom.LabelScrapeScheme] = scheme
		}
		var ports []int
		for _, c := range p.Spec.Containers {
			for _, cp := range c.Ports {
				if cp.Protocol == "" || cp.Protocol == "TCP" {
					ports = append(ports, cp.ContainerPort)
				}
			}
		}
		res := v.Resource
		// Attribute the scrape to the container exposing the port, if known.
		if port, err := strconv.Atoi(labels[prom.LabelScrapePort]); err == nil {
			for _, c := range p.Spec.Containers {
				for _, cp := range c.Ports {
					if cp.ContainerPort == port && v.Containers[c.Name] != nil {
						res = v.Containers[c.Name]
					}
				}
			}
		}
		ip := p.Status.PodIP
		if p.Spec.HostNetwork {
			ip = p.Status.HostIP
		}
		if net.ParseIP(ip) == nil {
			continue
		}
		out = append(out, prom.Container{
			ID:     "k8s:" + p.Metadata.UID,
			Name:   p.Metadata.Namespace + "/" + p.Metadata.Name,
			Labels: maps.Clone(labels),
			IPs:    map[string]string{"pod": ip},
			Ports:  ports,
			// Resource is shared read-only with the scrape loop.
			Resource: res,
		})
	}
	return out
}
