# Kubernetes

nex runs on Kubernetes as two parts:

- **nex-server**: a StatefulSet with one replica and a persistent volume
  (SQLite does not scale horizontally), plus a Service for the dashboard
  (8080) and OTLP/gRPC (4317).
- **nex-agent**: a DaemonSet, one agent per node. Each agent tails its node's
  container logs, watches its node's pods for metadata, reads kubelet
  metrics, scrapes annotated pods, and receives OTLP from pods on its node.
  One agent, elected with a Lease, also ships cluster events.

```
 pods ──OTLP──▶ nex-agent Service (internalTrafficPolicy: Local) ─┐
 /var/log/pods/<ns>_<pod>_<uid>/<container>/<n>.log ──────────────┤
 kubelet /stats/summary ──────────────────────────────────────────┼─▶ nex-agent ─▶ nex-server
 pods annotated prometheus.io/scrape ─────────────────────────────┤   (DaemonSet)   (StatefulSet)
 cluster events (leader only) ────────────────────────────────────┘
```

The agent talks to the Kubernetes API with plain HTTP and the pod's service
account: no client-go, so it stays within its memory budget (see
[Resource use](#resource-use)).

## Install with Helm

The chart is in [`deploy/helm/nex`](../deploy/helm/nex).

The chart and the manifests pull `ghcr.io/xyz0kratos/nex-server` and
`nex-agent`, which are published only once a release is tagged (none is
yet). Until then build both images and push them to a registry your cluster
can pull from, then set `server.image.repository`/`tag` and
`agent.image.repository`/`tag` (or `images:` in a kustomize overlay). See
[deploy.md](deploy.md#images-and-binaries-what-is-published).

```sh
helm install nex ./deploy/helm/nex --namespace nex --create-namespace \
  --set server.adminPassword='change-me'
```

Agents wait for an ingest token (their pods show
`CreateContainerConfigError` until it exists). Create one on the server and
store it in the Secret the chart expects:

```sh
TOKEN=$(kubectl -n nex exec nex-server-0 -- nexctl token create --kind ingest --name k8s-agents)
kubectl -n nex create secret generic nex-agent-token --from-literal=token="$TOKEN"
```

(Or pass it at install time with `--set agent.token=...`, or point
`agent.existingSecret` at a Secret with a `token` key.) Open the dashboard:

```sh
kubectl -n nex port-forward svc/nex-server 8080:8080
```

Useful values (see [`values.yaml`](../deploy/helm/nex/values.yaml) for all):

| Value | Default | Meaning |
|---|---|---|
| `server.adminPassword` / `server.existingSecret` | generated | First admin's password (printed once in the server log when generated). |
| `server.aiApiKey` | empty | Enables the [AI features](ai.md). |
| `server.persistence.size` | `10Gi` | Volume for the data directory. |
| `server.ingress.enabled` | `false` | Ingress for the dashboard (`host`, `className`, `tls`). |
| `server.env` / `agent.env` | `{}` | Any `NEX_*` setting ([config.md](config.md)), e.g. `NEX_SERVER_RETENTION_LOGS: 14d`. |
| `agent.token` / `agent.existingSecret` | none | Ingest token. |
| `agent.kubernetes.excludeNamespaces` | `[]` | Namespaces whose logs are not collected. |
| `agent.kubernetes.events` | `true` | Ship cluster events (one elected agent). |
| `agent.kubernetes.kubeletMetrics` | `true` | Pod/container CPU and memory from the kubelet. |
| `agent.kubernetes.kubeletInsecureSkipVerify` | `false` | Accept the kubelet's self-signed certificate. |
| `agent.hostRootfs` | `false` | Mount `/` read-only (not just `/proc` and `/sys`) for host disk usage. |
| `agent.mountDockerContainers` | `false` | Mount `/var/lib/docker/containers` (nodes using Docker via cri-dockerd). |

## Install with plain manifests

[`deploy/kubernetes`](../deploy/kubernetes) holds the same objects as
kustomize-friendly manifests in the `nex` namespace:

```sh
# Optional, and only read on the server's first start: the first admin's password.
kubectl apply -f deploy/kubernetes/namespace.yaml
kubectl -n nex create secret generic nex-server --from-literal=admin-password='change-me'
kubectl apply -k deploy/kubernetes
kubectl -n nex rollout status statefulset/nex-server
TOKEN=$(kubectl -n nex exec nex-server-0 -- nexctl token create --kind ingest --name k8s-agents)
kubectl -n nex create secret generic nex-agent-token --from-literal=token="$TOKEN"
```

Pin image versions, storage size or agent settings with an overlay
(`images:`, patches on the `NEX_*` environment variables). `ingress.yaml` is
included but not applied by default.

## Uninstall

`helm uninstall nex -n nex` (or `kubectl delete -k deploy/kubernetes`)
leaves two things behind on purpose:

- the server's volume (`data-nex-server-0`): StatefulSet volumes are kept.
  Delete the PVC (or the namespace) to drop the data;
- each node's `/var/lib/nex-agent` (a hostPath): the agent's disk spool and
  log checkpoints. A later install on the same nodes resumes the log files
  where they were and ships whatever was still spooled. Remove the directory
  on the nodes for a clean start.

## What is collected

| Source | Where it comes from | What you get |
|---|---|---|
| **Container logs** | `/var/log/pods/<namespace>_<pod>_<uid>/<container>/<n>.log` on the node | Every container's stdout/stderr, in the CRI format (containerd, CRI-O: `<time> <stream> <P\|F> <text>`, with lines the runtime split re-joined) or Docker's json-file format (cri-dockerd). Then the agent's usual [log processing](agent.md#log-processing): JSON unpacking, severity, trace IDs, multi-line stack traces. The log time is the runtime's timestamp. |
| **Pod metadata** | list+watch of this node's pods (`fieldSelector=spec.nodeName=<node>`) | `k8s.*` resource attributes on logs, kubelet metrics, scraped metrics and OTLP data from pods (see [attributes](#attributes)). |
| **Container restarts** | restart counts in pod status | A log record per crash, like the Docker collector's events: `container.oom` (OOMKilled, ERROR) or `container.die` with the exit code and reason. They feed incidents' timelines like container crashes do. |
| **Cluster events** | watch of `/api/v1/events`, on one elected agent | Each event as a log record: body `<Reason>: <message>`, severity WARN for `Warning` events (INFO otherwise), attributes `k8s.event.reason`, `k8s.event.type`, `k8s.event.count`, `k8s.object.kind`/`name`. Events about pods are attributed to the pod's service, so `BackOff`, `FailedScheduling`, `Unhealthy` or `Evicted` show up under the service they hurt (search `service:checkout level:>=warn`). |
| **Kubelet metrics** | `https://$NODE_IP:10250/stats/summary`, every 30s | `container.cpu.usage`, `container.cpu.utilization` (of the CPU limit, or of the node's cores), `container.cpu.time`, `container.memory.usage` (working set), `container.memory.limit`/`utilization`, `container.restarts`, `container.uptime`; `k8s.pod.cpu.usage`, `k8s.pod.memory.working_set`, `k8s.pod.network.io`; `k8s.node.cpu.usage`, `k8s.node.memory.working_set`. The container names match the Docker collector's, so the Infrastructure page lists pods' containers. |
| **Prometheus pod annotations** | this node's pods | Pods annotated `prometheus.io/scrape: "true"` are scraped at `prometheus.io/port` (default: the pod's only declared port), `prometheus.io/path` (default `/metrics`), `prometheus.io/scheme`. Each agent scrapes only its own node's pods, so nothing is scraped twice. |
| **OTLP from pods** | `nex-agent.<ns>.svc:4317` (gRPC) / `:4318` (HTTP) | The agent Service has `internalTrafficPolicy: Local`, so a pod's data goes to the agent on its own node, which recognizes the pod by source IP and adds its `k8s.*` attributes. |
| **Host metrics** | `/proc`, `/sys` of the node | As on any host ([agent.md](agent.md#what-it-collects)); `host.name` is the node name. |

Point your SDKs at the node-local agent:

```yaml
env:
  - name: OTEL_EXPORTER_OTLP_ENDPOINT
    value: http://nex-agent.nex.svc:4317
  - name: OTEL_SERVICE_NAME # optional: nex derives one from the pod
    value: checkout
```

### Pod annotations

| Annotation | Effect |
|---|---|
| `nex.io/service: checkout` | `service.name` for everything from the pod. |
| `nex.io/log-format: nginx` | Log parser (`nginx`, `postgres`, `mysql`, `redis`, `caddy`, `auto`). Without it, the parser follows the image name, as for Docker containers ([integrations.md](integrations.md#log-parsers)). |
| `nex.io/collect: "false"` | Skip the pod's logs and scrape target. |
| `prometheus.io/scrape`, `prometheus.io/port`, `prometheus.io/path`, `prometheus.io/scheme` | Prometheus scraping (above). |

## Attributes

| Attribute | Value |
|---|---|
| `service.name` | First of: annotation `nex.io/service`, label `app.kubernetes.io/name`, label `app`, the owning workload's name, the pod name (for static pods, without the `-<node>` suffix the kubelet adds: `etcd`, not `etcd-cp-1`). SDK-set names win for OTLP data (unless it is the SDK's `unknown_service` placeholder). |
| `service.version` | Label `app.kubernetes.io/version`, if set. |
| `k8s.namespace.name`, `k8s.pod.name`, `k8s.pod.uid`, `k8s.node.name` | The pod. |
| `k8s.deployment.name`, `k8s.replicaset.name`, `k8s.statefulset.name`, `k8s.daemonset.name`, `k8s.job.name`, `k8s.cronjob.name` | The owning workload, following `ownerReferences` (ReplicaSet → Deployment and Job → CronJob are looked up once and cached). |
| `k8s.container.name`, `container.id`, `container.runtime`, `container.image.name`, `container.image.tag`, `k8s.container.restart_count` | The container (logs, container metrics). |
| `container.name` | `<namespace>/<pod>/<container>`. The search language's `container:` filter matches it, so `container:shop/*` selects a namespace and `container:*/checkout-*/*` a workload's pods. |
| `k8s.pod.label.<key>` | Pod labels in `agent.collectors.kubernetes.pod_labels` (default: `app` and the `app.kubernetes.io/*` recommended labels). |
| `host.name` | The node name. |

All resource attributes are stored with each resource. The dashboard's log
and trace detail views show the service, host and `container.name`
(`<namespace>/<pod>/<container>`); the other `k8s.*` attributes are not shown
there yet. Filter by them through `service.name` and `container:` (above).

## RBAC

The agent's ServiceAccount gets:

| Scope | Resources | Verbs | Why |
|---|---|---|---|
| cluster | `pods`, `nodes`, `namespaces`, `events` (core and `events.k8s.io`) | get, list, watch | Pod metadata (each agent only lists and watches its own node's pods), event collection. |
| cluster | `replicasets`, `deployments`, `statefulsets`, `daemonsets` (apps), `jobs`, `cronjobs` (batch) | get, list, watch | Resolving a pod's owning workload. |
| cluster | `nodes/stats` | get | The kubelet summary API. |
| agent namespace | `leases` (coordination.k8s.io) | create; get and update on `nex-agent-events` only | Electing the agent that ships cluster events. |

Everything cluster-wide is **read-only**. Pod objects include their
environment variables in the spec, but the agent keeps only the fields it
needs (names, labels, owners, IPs, container statuses, limits, `nex.io/` and
`prometheus.io/` annotations, and `kubernetes.io/config.mirror`, which links a
static pod to its log directory) and drops the rest on decode. The server needs
no Kubernetes permissions (`automountServiceAccountToken: false`).

## Cluster events and leader election

Every agent could watch events, but they would ship each event once per
node. Instead, agents compete for a Lease (`nex-agent-events` in the agent's
namespace, the scheme client-go's leader election uses): the holder renews it
every 5s and collects events; if it stops renewing for 15s (node lost, agent
crashed), another agent takes over. On a clean shutdown the leader releases
the lease so a successor starts at once. Events are watched from "now": the
ones that happened before an agent became leader, or while the watch was
re-listing after a 410 Gone, are not shipped.

To collect events from a dedicated Deployment instead (e.g. one replica on a
system node), set `NEX_AGENT_COLLECTORS_KUBERNETES_EVENTS=false` on the
DaemonSet, and on the Deployment `..._EVENTS=true`,
`..._LEADER_ELECTION=false` and `..._LOGS=false`.

## Security

- The agent runs as **root** (uid 0), because the kubelet writes container
  log files readable by root only. It drops **all capabilities**, cannot
  escalate privileges, has a read-only root filesystem and the
  `RuntimeDefault` seccomp profile. Host paths are mounted read-only
  (`/var/log/pods`, `/var/log/containers`, `/proc` and `/sys` at `/hostfs`),
  except its own state directory `/var/lib/nex-agent` (spool and log
  checkpoints, so a restarted agent resumes where it left off).
- The agent reads **every container's logs** on its node, which can contain
  anything your applications print. Use `exclude_namespaces`,
  `nex.io/collect: "false"` and [redaction](agent.md#sensitive-data-redaction).
- The service account token is read from its projected file (and re-read as
  it rotates); it is never logged. TLS to the API server is verified against
  the in-cluster CA. API responses and single watch events are capped
  (`max_response_bytes`, 32 MiB), and failed watches reconnect with
  exponential backoff (1s to 30s).
- The OTLP receiver listens on the pod network without authentication (as it
  does on loopback elsewhere): anything that can reach the agent Service can
  send telemetry under its own pod's identity. Restrict it with a
  NetworkPolicy if that matters.
- Agent → server traffic is plaintext gRPC inside the cluster by default
  (`NEX_AGENT_SERVER_INSECURE=true`), authenticated with the ingest token.
  Give the server TLS certificates and set the agent's CA file to encrypt it.
- The server runs as uid 65532 with no capabilities and a read-only root
  filesystem.

## Configuration

The agent's settings live under `agent.collectors.kubernetes`
([nex.example.yaml](../configs/nex.example.yaml)); the manifests set them
with `NEX_AGENT_COLLECTORS_KUBERNETES_*` environment variables.

| Setting | Default | Meaning |
|---|---|---|
| `enabled` / `auto_detect` | `false` / `true` | On when forced, or when `KUBERNETES_SERVICE_HOST` is set. |
| `node_name` | `$NODE_NAME` | This node (the manifests pass `spec.nodeName`). |
| `api_server`, `token_file`, `ca_file`, `insecure_skip_verify` | in-cluster | How to reach the API. |
| `max_response_bytes` | `32MiB` | Bound on one API response or watch event. |
| `logs`, `log_path`, `exclude_namespaces` | `true`, `/var/log/pods`, `[]` | Container log tailing. |
| `metadata`, `pod_labels` | `true`, `app` + `app.kubernetes.io/*` | Pod metadata and labels copied to attributes. |
| `events`, `leader_election`, `lease_namespace`, `lease_name` | `true`, `true`, own namespace, `nex-agent-events` | Cluster events. |
| `kubelet_metrics`, `kubelet_endpoint`, `kubelet_insecure_skip_verify`, `kubelet_interval` | `true`, `https://$NODE_IP:10250`, `false`, `30s` | Kubelet summary metrics. |
| `prometheus_discovery` | `true` | Scrape annotated pods. |

## Resource use

Pod metadata is limited to the agent's own node (at most the node's pod
capacity, 110 by default), stored in trimmed form; owner lookups and the
leader's pod lookups for events use bounded caches (1024 and 512 entries).
The pod log tailer shares one read buffer across files. Expect a few MiB on
top of the agent's usual footprint on a busy node; the agent's memory target
stays under 50 MB RSS. The manifests request 64 MiB and limit it to 256 MiB.

## Troubleshooting

| Symptom | Check |
|---|---|
| Agent pods stuck in `CreateContainerConfigError` | The `nex-agent-token` Secret is missing ([install](#install-with-helm)). |
| `kubernetes list failed ... 403` in the agent log | The ClusterRole/ClusterRoleBinding were not applied, or the DaemonSet uses another ServiceAccount. |
| `kubelet stats unavailable ... certificate` | The kubelet serves a self-signed certificate: set `kubelet_insecure_skip_verify: true` (Helm: `agent.kubernetes.kubeletInsecureSkipVerify=true`), or enable `serverTLSBootstrap` on your kubelets. |
| `kubelet stats unavailable ... 403` | `nodes/stats` missing from the ClusterRole. |
| `kubelet stats unavailable ... connection refused` | `NODE_IP` is not set (downward API `status.hostIP`) or the kubelet listens elsewhere: set `kubelet_endpoint`. |
| No container logs | `/var/log/pods` not mounted, or the files are not readable (the agent must run as root). On cri-dockerd nodes also mount `/var/lib/docker/containers`. |
| Logs have only basic `k8s.*` attributes | Pod metadata is not loaded yet (or disabled): the agent then derives namespace, pod, uid and container from the log path and guesses `service.name` from the pod name. |
| OTLP data lacks `k8s.*` attributes | The pod sends to an agent on another node (use the agent Service, which is node-local), or traffic is SNATed, or the pod uses `hostNetwork` (its IP is the node's, so it cannot be told apart). |
| No cluster events | Only the lease holder collects: `kubectl -n nex get lease nex-agent-events -o yaml` shows which agent. A 403 on leases means the Role/RoleBinding are missing. |
| Logs from before the agent started are missing | On first start, existing log files are read from their end (as files are elsewhere); later restarts resume from checkpoints in `/var/lib/nex-agent`. |
