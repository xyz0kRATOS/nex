package k8sapi

import (
	"strings"
	"time"
)

// The types below mirror the Kubernetes API objects, keeping only the fields
// nex-agent reads; encoding/json ignores the rest, which keeps memory per
// object small.

// ObjectMeta is metav1.ObjectMeta (subset).
type ObjectMeta struct {
	Name              string            `json:"name,omitempty"`
	Namespace         string            `json:"namespace,omitempty"`
	UID               string            `json:"uid,omitempty"`
	ResourceVersion   string            `json:"resourceVersion,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
	OwnerReferences   []OwnerReference  `json:"ownerReferences,omitempty"`
	CreationTimestamp *time.Time        `json:"creationTimestamp,omitempty"`
}

// OwnerReference is metav1.OwnerReference (subset).
type OwnerReference struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	UID        string `json:"uid,omitempty"`
	Controller *bool  `json:"controller,omitempty"`
}

// ControllerOf returns the managing owner (controller=true), or the first
// owner when none is marked.
func ControllerOf(m ObjectMeta) (OwnerReference, bool) {
	for _, o := range m.OwnerReferences {
		if o.Controller != nil && *o.Controller {
			return o, true
		}
	}
	if len(m.OwnerReferences) > 0 {
		return m.OwnerReferences[0], true
	}
	return OwnerReference{}, false
}

// ListMeta is metav1.ListMeta.
type ListMeta struct {
	ResourceVersion string `json:"resourceVersion,omitempty"`
	Continue        string `json:"continue,omitempty"`
}

// Status is metav1.Status, returned for errors (also inside watch streams).
type Status struct {
	Status  string `json:"status,omitempty"`
	Message string `json:"message,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Code    int    `json:"code,omitempty"`
}

// Pod is core/v1 Pod (subset).
type Pod struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     PodSpec    `json:"spec"`
	Status   PodStatus  `json:"status"`
}

// Meta implements Object.
func (p *Pod) Meta() *ObjectMeta { return &p.Metadata }

// PodSpec (subset).
type PodSpec struct {
	NodeName       string      `json:"nodeName,omitempty"`
	HostNetwork    bool        `json:"hostNetwork,omitempty"`
	Containers     []Container `json:"containers,omitempty"`
	InitContainers []Container `json:"initContainers,omitempty"`
}

// Container (subset).
type Container struct {
	Name      string          `json:"name"`
	Image     string          `json:"image,omitempty"`
	Ports     []ContainerPort `json:"ports,omitempty"`
	Resources struct {
		Limits map[string]string `json:"limits,omitempty"`
	} `json:"resources"`
}

// ContainerPort (subset).
type ContainerPort struct {
	Name          string `json:"name,omitempty"`
	ContainerPort int    `json:"containerPort"`
	Protocol      string `json:"protocol,omitempty"`
}

// PodStatus (subset).
type PodStatus struct {
	Phase                 string            `json:"phase,omitempty"`
	HostIP                string            `json:"hostIP,omitempty"`
	PodIP                 string            `json:"podIP,omitempty"`
	PodIPs                []PodIP           `json:"podIPs,omitempty"`
	ContainerStatuses     []ContainerStatus `json:"containerStatuses,omitempty"`
	InitContainerStatuses []ContainerStatus `json:"initContainerStatuses,omitempty"`
}

// PodIP is one of a pod's addresses.
type PodIP struct {
	IP string `json:"ip"`
}

// ContainerStatus (subset).
type ContainerStatus struct {
	Name         string         `json:"name"`
	ContainerID  string         `json:"containerID,omitempty"` // <runtime>://<id>
	Image        string         `json:"image,omitempty"`
	RestartCount int            `json:"restartCount"`
	State        ContainerState `json:"state"`
	LastState    ContainerState `json:"lastState"`
}

// ContainerState (subset).
type ContainerState struct {
	Running    *struct{}                 `json:"running,omitempty"`
	Waiting    *ContainerStateWaiting    `json:"waiting,omitempty"`
	Terminated *ContainerStateTerminated `json:"terminated,omitempty"`
}

// ContainerStateWaiting (subset).
type ContainerStateWaiting struct {
	Reason string `json:"reason,omitempty"`
}

// ContainerStateTerminated (subset).
type ContainerStateTerminated struct {
	ExitCode   int        `json:"exitCode"`
	Signal     int        `json:"signal,omitempty"`
	Reason     string     `json:"reason,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// SplitContainerID splits "containerd://abc" into runtime and id.
func SplitContainerID(s string) (runtime, id string) {
	if r, rest, ok := strings.Cut(s, "://"); ok {
		return r, rest
	}
	return "", s
}

// Workload is any object whose ownerReferences we follow (ReplicaSet, Job).
type Workload struct {
	Metadata ObjectMeta `json:"metadata"`
}

// Event is core/v1 Event (subset).
type Event struct {
	Metadata       ObjectMeta      `json:"metadata"`
	InvolvedObject ObjectReference `json:"involvedObject"`
	Reason         string          `json:"reason,omitempty"`
	Message        string          `json:"message,omitempty"`
	Type           string          `json:"type,omitempty"` // Normal | Warning
	Count          int             `json:"count,omitempty"`
	FirstTimestamp *time.Time      `json:"firstTimestamp,omitempty"`
	LastTimestamp  *time.Time      `json:"lastTimestamp,omitempty"`
	EventTime      *string         `json:"eventTime,omitempty"` // MicroTime
	Source         struct {
		Component string `json:"component,omitempty"`
		Host      string `json:"host,omitempty"`
	} `json:"source"`
	ReportingComponent string `json:"reportingComponent,omitempty"`
	ReportingInstance  string `json:"reportingInstance,omitempty"`
	Series             *struct {
		Count            int     `json:"count,omitempty"`
		LastObservedTime *string `json:"lastObservedTime,omitempty"`
	} `json:"series,omitempty"`
}

// Meta implements Object.
func (e *Event) Meta() *ObjectMeta { return &e.Metadata }

// ObjectReference (subset).
type ObjectReference struct {
	Kind      string `json:"kind,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
	UID       string `json:"uid,omitempty"`
	FieldPath string `json:"fieldPath,omitempty"`
}

// MicroTimeFormat is metav1.MicroTime's wire format.
const MicroTimeFormat = "2006-01-02T15:04:05.000000Z07:00"

// ParseMicroTime parses a MicroTime (or RFC 3339) string.
func ParseMicroTime(s string) (time.Time, bool) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// Lease is coordination.k8s.io/v1 Lease.
type Lease struct {
	APIVersion string     `json:"apiVersion,omitempty"`
	Kind       string     `json:"kind,omitempty"`
	Metadata   ObjectMeta `json:"metadata"`
	Spec       LeaseSpec  `json:"spec"`
}

// LeaseSpec is coordination.k8s.io/v1 LeaseSpec.
type LeaseSpec struct {
	HolderIdentity       *string `json:"holderIdentity,omitempty"`
	LeaseDurationSeconds *int32  `json:"leaseDurationSeconds,omitempty"`
	AcquireTime          *string `json:"acquireTime,omitempty"`
	RenewTime            *string `json:"renewTime,omitempty"`
	LeaseTransitions     *int32  `json:"leaseTransitions,omitempty"`
}
