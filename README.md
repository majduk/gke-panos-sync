# Custom Kubernetes PAN-OS XML-API Dynamic Address Group (DAG) Controller

The goal of this tool is to integrate integrate Kubernetes with PaloAlto firewall in the environment is not equipped with Panorama. It provides means to publish Pod IPs to a firewall and attach them to relevant firewall rules dynamically without manual work overhead. 

Components in this repository:
1. **Event-driven K8s-to-PAN-OS XML-API controller (`type=user-id`)** using `k8s.io/client-go` `SharedIndexInformer` (with a standalone `--mode=sim` source for local runs) and namespace-only tags (`k8s.cl_<cluster>.ns_<namespace>`, SHA-256 truncated to 127 chars if needed).
2. **Active/Standby HA sync drift auditor** that queries `show high-availability state`, diffs `show object registered-ip all` across Active and Passive peers (strictly scoped to the cluster's managed prefix), and remediates drift via `push-passive`, `retouch-active`, or `detect-only`.
3. **Short-lived Pod / Job startup race mitigation (`wait-for-fw`)** — a lightweight static init-container gate that polls `/v1/ready` and blocks the main container until the Pod IP tag is ACKed on PAN-OS (returning `409 Conflict` if a recycled Pod IP still carries another namespace's stale tag).
4. **Mock PAN-OS 11.1 HA simulator (`mock-panos`)** supporting both:
   - `--mode=pair`: single-process Active/Passive HA pair for zero-cluster local testing (`127.0.0.1:18441` / `18442`).
   - `--mode=node`: distributed 2-VM HA peer with cross-VM HTTP HA2 replication (`/_ha/replicate`), coordinated failover (`/_sim/failover`), toggleable HA2 sync-drop fault (`/_sim/ha-sync-drop`), fail-closed Dynamic Address Group (DAG) + FQDN checks (`/_sim/check-egress`), and GCP load balancer health checks (`/_ha/healthz` on `:8081` returning `200` Active / `503` Passive).
5. **End-to-end GCP Terraform stack** deploying a GKE Standard cluster (Dataplane V2), 2 Shielded zonal GCE VMs running `mock-panos --mode=node`, and an Active/Standby GCP Internal Passthrough NLB (`NEVER_PERSIST`).

---

## Architecture

```text
  +-------------------------------+        HTTP GET /v1/ready?ip=...&namespace=...
  | Workload Pod / Short-Lived Job| -----------------------------------------------+
  |  [init] wait-for-fw           | <--- 200 OK (ACKed) / 503 (pending) / 409     |
  +---------------+---------------+                                                v
                  |                                                   +-------------------------+
                  | Pod IP                                            |  pan-dag-controller     |
                  | egress check                                      |  - namespace-only tags  |
                  | (GCP lab: ILB VIP                                 |  - hostNetwork excluded |
                  |  10.192.0.10:8441)   client-go SharedIndexInformer|  - IP-reuse eviction    |
                  |                 +-------------------------------> |  - /metrics (Prom)      |
                  |                 |                                 +-----------+-------------+
                  |  +--------------+----------------+                            |
                  |  | Kubernetes API (read-only SA) |  POST /api/?type=user-id (X-PAN-KEY)
                  |  +-------------------------------+  POST /api/?type=op (registered-ip, ha state)
                  |                                        +----------------------+------------------+
                  v                                        v (writes + role check)                   v (HA audit + heal)
     +-------------------------+              +-------------------------+   HA2 async sync   +-------------------------+
     | GCP Internal Passthrough|  healthz     | pan-fw-01a              | =================> | pan-fw-01b              |
     | NLB (HA failover)       |------------->| Active                  | [HA sync drift]    | Passive                 |
     | 10.192.0.10             | :8081        | VM: 10.192.0.5:8441     |                    | VM: 10.192.0.6:8441     |
     +-------------------------+ 200 / 503    | Local pair: :18441      |                    | Local pair: :18442      |
                                              +-------------------------+                    +-------------------------+
```

### How the Controller Writes to the HA Pair
Normal updates go to the **Active firewall only** — the Passive peer is only written to when the HA drift audit detects a gap and `--ha-heal-mode=push-passive` is set ([internal/controller/controller.go](internal/controller/controller.go)):

| Loop / Operation | Reads From | Writes To | Default Interval |
| :--- | :--- | :--- | :--- |
| `FlushDelta` (Pod add/update/delete) | In-memory K8s informer cache | **Active only** (unregisters before registers; relies on HA2 sync) | Event-driven (`25ms` debounce) |
| `ReconcileFull` (drift + TTL `< TTL/2` refresh) | Active | **Active only** (`persistent="0"`, `3600s` TTL) | `5m` |
| `AuditHASync` (HA sync drift check) | **Both** Active and Passive | Only on drift: `push-passive` → **Passive**; `retouch-active` → **Active**; `detect-only` → none | `30s` (`10s` in GCP lab) or on demand via `require_ha_sync=true` |
| `RefreshHARoles` (failover detection) | **Both** (`show high-availability state`) | None (switches primary write target on failover) | Every audit & reconcile tick |

---

## Repository Layout

```text
.
├── cmd/
│   ├── controller/           # pan-dag-controller entrypoint (--mode=k8s | sim)
│   ├── wait-for-fw/          # Init-container readiness gate binary
│   ├── mock-panos/           # Mock PAN-OS 11.1 simulator (--mode=pair | node)
│   └── demo/                 # Self-contained 5-scenario local demo runner
├── internal/
│   ├── tagger/               # Namespace tag derivation, truncation, hostNetwork/namespace filtering
│   ├── panos/                # PAN-OS 11.1 XML-API client (X-PAN-KEY, batching, retries, custom CA)
│   ├── controller/           # Reconciler, K8s SharedIndexInformer, HA audit/heal, HTTP API
│   ├── gate/                 # Polling client for /v1/ready
│   ├── metrics/              # Prometheus text exposition metrics
│   └── mockpanos/            # Single-process pair & distributed 2-VM node simulators
├── deploy/
│   ├── k8s/                  # RBAC, Secret template, controller Deployment, ValidatingAdmissionPolicy, sample Job
│   ├── panos/                # SCM Pro / PAN-OS DAG policy example
│   └── terraform/
│       ├── gcp/              # Terraform stack (GKE + 2-VM mock PAN-OS HA) + deploy/verify/destroy scripts
│       └── gcp-byol-vmseries/# Terraform stack (single unlicensed PAN-OS 11.1 BYOL VM) + deploy/destroy scripts
├── Dockerfile                # Multi-stage distroless non-root images (controller, wait-for-fw)
└── Makefile                  # Local build, race-checked tests, demo, interactive sim targets
```

---
## Quick Start

**Prerequisites**
- A VPC-native **GKE Standard** cluster (`1.30+` for `ValidatingAdmissionPolicy`, Dataplane V2 recommended) with `--disable-default-snat` enabled so raw Pod IPs reach PAN-OS.
- `TCP/443` reachability from `pan-dag-system` Pods to your PAN-OS management interfaces (or internal Transit Interface Management Profiles).
- PAN-OS / SCM Pro configured per [deploy/panos/scm-dag-policy-example.md](deploy/panos/scm-dag-policy-example.md) (dedicated least-privilege XML-API admin role, Dynamic Address Groups (DAGs) matching `k8s.cl_<cluster>.ns_<namespace>`, and static outbound NAT).
- `kubectl` configured for the target cluster (`gcloud container clusters get-credentials <cluster> --region <region> --project <project>`).

**1. Build and push container images to Artifact Registry**
```bash
export AR_REPO="<region>-docker.pkg.dev/<project>/<repo>"
gcloud auth configure-docker "<region>-docker.pkg.dev"

docker build --target controller  -t "${AR_REPO}/pan-dag-controller:poc" .
docker build --target wait-for-fw -t "${AR_REPO}/pan-dag-wait-for-fw:poc" .
docker push "${AR_REPO}/pan-dag-controller:poc"
docker push "${AR_REPO}/pan-dag-wait-for-fw:poc"
```

**2. Apply Kubernetes RBAC**

Create the `pan-dag-controller` ServiceAccount and its least-privilege RBAC bindings (read-only watch access and `Lease` access for leader election) using [deploy/k8s/00-namespace-rbac.yaml](deploy/k8s/00-namespace-rbac.yaml):
```bash
kubectl apply -f deploy/k8s/00-namespace-rbac.yaml
```

**3. Create the PAN-OS XML-API key Secret**

Generate an API key for the dedicated least-privilege XML-API admin account following the Palo Alto Networks [Generate API Key](https://docs.paloaltonetworks.com/ngfw/api/api-authentication-and-security/generate-api-key) guide (see also [Get Started with the PAN-OS XML API](https://docs.paloaltonetworks.com/pan-os/11-1/pan-os-panorama-api/get-started-with-the-pan-os-xml-api)). The controller mounts this Secret read-only at `/etc/panos-secret/api-key` and hot-reloads it on rotation (in production, sync from Secret Manager via CSI Driver or External Secrets Operator; see [deploy/k8s/01-secret-example.yaml](deploy/k8s/01-secret-example.yaml) for per-peer keys).
```bash
kubectl -n pan-dag-system create secret generic panos-xml-api-key \
  --from-literal="api-key=${PAN_API_KEY}"
```

**4. Configure and deploy `pan-dag-controller`**

Edit [deploy/k8s/02-controller-deploy.yaml](deploy/k8s/02-controller-deploy.yaml) to set:
- `image`: `${AR_REPO}/pan-dag-controller:poc` (pin `@sha256:...` in production).
- `--cluster`: your GKE cluster name (embedded in `k8s.cl_<cluster>.ns_<namespace>`).
- `--peer-a-name` / `--peer-a-url` and `--peer-b-name` / `--peer-b-url` (omit `--peer-b-url` for a standalone firewall).
- `--tls-ca-file`: mount your PAN-OS management CA bundle if using a private CA (`--tls-insecure` is rejected in `--mode=k8s`).
- `--ha-heal-mode`: defaults to `push-passive`; switch to `retouch-active` or `detect-only` if your PAN-OS 11.1 build rejects direct writes to the Passive peer.
- `--namespace-label-selector`: defaults to `pan-dag-egress=enabled` (set to `""` to disable label filtering and use static `--include-namespaces`/`--exclude-namespaces` instead).

Then apply the controller (and admission guardrails for opted-in namespaces) and verify:
```bash
kubectl apply -f deploy/k8s/02-controller-deploy.yaml
kubectl apply -f deploy/k8s/03-validating-admission.yaml

# Expect 2 Running pods with 1/2 READY: only the elected, initially-reconciled
# Lease leader passes /readyz and receives /v1/ready traffic on :8080.
kubectl -n pan-dag-system get pods,lease -o wide
kubectl -n pan-dag-system logs -l app=pan-dag-controller --tail=50
```

Label each workload namespace you want the controller to watch and register into PAN-OS DAGs (matching `--namespace-label-selector`, and also enabling `NetworkPolicy` access to `/v1/ready` on `:8080`). Changes are picked up dynamically without restarting the controller:
```bash
# Opt in namespaces (Pods are registered as k8s.cl_<cluster>.ns_<namespace>)
kubectl label namespace app1 app2 app3 pan-dag-egress=enabled --overwrite

# Opt out a namespace (dynamically unregisters its Pods from PAN-OS)
kubectl label namespace app1 pan-dag-egress-
```

---

## High Availability

For production deployments, make both the **controller tier** and the **PAN-OS firewall tier** resilient to zone, node, and process failures without introducing dual-writer races.

### 1. Controller Tier

- **Multi-zone placement:** Run on a **regional GKE cluster** across 3 zones with `replicas: 2` (or `3` for upgrade headroom). In [deploy/k8s/02-controller-deploy.yaml](deploy/k8s/02-controller-deploy.yaml), change `topologySpreadConstraints[].whenUnsatisfiable` from `ScheduleAnyway` (used so single-zone labs can schedule) to `DoNotSchedule`, and keep hostname `podAntiAffinity` plus `priorityClassName: pan-dag-controller-critical`.
- **Single active writer via `Lease`:** Kubernetes `coordination.k8s.io/v1` leader election (`--leader-elect=true`, `LeaseDuration: 15s`, `RenewDeadline: 10s`, `RetryPeriod: 2s`, `ReleaseOnCancel: true`) ensures only one replica writes to PAN-OS at a time. Standby replicas keep only the admin port (`:9090`) serving probes/metrics and do not start Pod/Namespace informers until elected.
- **Leader-only `/v1/ready` routing:** Standby replicas return `200` on `/healthz` and `503` on `/readyz`. Seeing `1/2 READY` (or `1/3 READY`) is expected — it ensures the `pan-dag-controller` `Service` (`:8080`) routes `/v1/ready` strictly to the elected leader after its informer stores and initial `ReconcileFull` complete.
- **Failover & TTL behavior:**
  - *Graceful restart / rolling update (`SIGTERM`):* `ReleaseOnCancel: true` drops the `Lease` immediately so a standby takes over within a few seconds.
  - *Abrupt node/zone loss:* A standby acquires the `Lease` once the `15s` lease expires, syncs informers, and runs a full reconcile.
  - *Impact during takeover:* Existing Pod tags stay active on PAN-OS until `--tag-ttl-seconds` (`3600s`, refreshed at `< TTL/2`) expires, so running traffic is unaffected. Newly starting Pods gated by `wait-for-fw` wait (fail-closed) until the new leader is ready; size `--timeout` above your expected leader takeover time (e.g. `30s–45s`).
- **`PodDisruptionBudget` & node upgrades:** Because only 1 replica reports `Ready`, a `PodDisruptionBudget` with `maxUnavailable: 1` protects the leader from voluntary eviction, which can pause automated drains on the node hosting the leader. Validate drain behavior against your GKE upgrade strategy (use surge upgrades or plan graceful leader step-down during maintenance windows).
- **Per-peer credentials & secret rotation:** Mount API keys as read-only files via Secret Manager CSI Driver or External Secrets Operator (`--api-key-file` or separate `--peer-a-api-key-file` / `--peer-b-api-key-file`). Keys and optional server TLS certs (`--tls-cert-file`/`--tls-key-file`) hot-reload in place without restarting the leader.

### 2. Firewall Tier

- **Automatic failover & retry in the controller:** `RefreshHARoles` queries `show high-availability state` on **both** peers during every audit/reconcile tick and immediately after any failed `FlushDelta` write. If roles flipped, the remaining uncommitted batches retry immediately on the new Active peer; otherwise a jittered exponential-backoff queue retries (`--delta-retry-base` → `--delta-retry-max`, default `200ms` → `30s`).
- **Split-brain:** Because both peers are always checked, the controller raises `pan_dag_ha_split_brain=1` if both report active or `pan_dag_ha_no_active=1` if neither does, keeping the current write target unchanged until operators intervene.
- **Passive peer drift reconciliation (`--ha-heal-mode`):** `AuditHASync` periodically diffs `show object registered-ip all` across both peers (strictly scoped to `k8s.cl_<cluster>.ns_`):
  - `push-passive` *(default)*: pushes missing/stale entries directly to the Passive peer for minimal failover drift.
  - `retouch-active`: re-writes drifted entries on the Active peer to re-trigger HA2 sync (use if your PAN-OS 11.1 build rejects direct Passive XML-API writes).
  - `detect-only`: logs and exposes drift metrics without modifying either firewall.
- **Keep outbound NAT static:** Always anchor PAN-OS outbound SNAT rules to static Pod CIDR address objects — never to a DAG — so NAT survives controller or XML-API outages.
- **Active-Active / MIG note:** The controller currently supports 1 (standalone) or 2 (Active/Standby) peers; N-node Active-Active VM-Series MIGs require dynamic peer fan-out or Panorama/User-ID redistribution not supported in this version of the controller.

### 3. Failover-Critical Workloads (`wait-for-fw`)

- Use `REQUIRE_HA_SYNC=false` *(default)* for normal workloads to unblock as soon as the **Active** firewall ACKs the tag.
- Set `REQUIRE_HA_SYNC=true` on failover-critical Jobs/services so startup also waits for **Passive** peer verification. Tune `--ha-audit-min-interval` (default `2s`) to coalesce concurrent polls during scale-ups and protect PAN-OS management-plane CPU.

### 4. Recommended HA Alerts (`:9090/metrics`)

| Condition | Meaning / Action |
| :--- | :--- |
| `sum(pan_dag_is_leader) != 1` (for >30s) | No active leader (or unexpected dual leader); inspect `Lease` and controller logs. |
| `pan_dag_ha_split_brain == 1` | Both PAN-OS peers report active; investigate HA1/HA2 link immediately. |
| `pan_dag_ha_no_active == 1` | Neither PAN-OS peer reports active (or both unreachable via XML API). |
| `pan_dag_ha_drift_remaining > 0` (for >2 audit cycles) | Passive firewall remains out of sync with Active; verify HA2 and `--ha-heal-mode`. |
| `increase(pan_dag_ha_failovers_detected_total[5m]) > 0` | PAN-OS Active/Passive failover occurred; confirm ILB backend health flipped. |
| `rate(pan_dag_api_errors_total[5m]) > 0` or rising `pan_dag_delta_retries_total` | XML-API failures or mgmt-plane connectivity/credential issue. |

---

## Security

The controller runs in the egress security path and is designed around least privilege, spoof resistance, and fail-closed defaults.

### Tag Integrity
- **Namespace-only tags:** Tags are derived strictly from `metadata.namespace` (`k8s.cl_<cluster>.ns_<namespace>`). Pod labels are ignored so workload owners cannot spoof another application's Dynamic Address Group.
- **Strict prefix isolation:** Only tags matching `k8s.cl_<cluster>.ns_` are audited, unregistered, or healed; unrelated static or other-cluster PAN-OS tags are never modified.
- **Recycled Pod IP safety:** Unregistrations are always pushed *before* registrations (`ApplyTagDiffWithProgress`). While draining Pods (`DeletionTimestamp != nil`) retain their tag until terminal/deleted, a new non-deleting Pod claiming the same IP takes precedence immediately, and `/v1/ready` returns `409 Conflict` until any stale foreign managed tag is evicted.
- **Host-namespace exclusion:** `hostNetwork: true` Pods (whose IP matches the GKE Node IP) plus loopback, link-local, and unspecified IPs are excluded in code. As defense-in-depth, [deploy/k8s/03-validating-admission.yaml](deploy/k8s/03-validating-admission.yaml) enforces `ValidatingAdmissionPolicy` rules (`failurePolicy: Fail`, `Deny`) blocking `hostNetwork`, `hostPID`, and `hostIPC` in opted-in namespaces, and includes `protect-pan-dag-namespace-label` (`Audit`/`Warn` by default; switch to `Deny` for platform admins/GitOps SAs in production).
- **Fail-closed startup gating:** `wait-for-fw` exits non-zero on timeout and fails fast on HTTP `401`/`403` denials.

### Least-Privilege RBAC
- **Kubernetes RBAC ([deploy/k8s/00-namespace-rbac.yaml](deploy/k8s/00-namespace-rbac.yaml)):** Cluster-wide access is strictly read-only (`get`, `list`, `watch`) on `pods` and `namespaces` (zero access to `secrets`, `configmaps`, or workload mutations). Leader-election writes are scoped to `coordination.k8s.io/leases` in `pan-dag-system` with `get`/`update`/`patch`/`watch` restricted to `resourceNames: ["pan-dag-controller-leader"]`. Optional `authentication.k8s.io/tokenreviews` (`create`) RBAC is commented out until `--ready-auth-mode=tokenreview` is enabled.
- **PAN-OS XML-API role ([deploy/panos/scm-dag-policy-example.md](deploy/panos/scm-dag-policy-example.md)):** Use a dedicated PAN-OS admin role limited to XML-API `User-ID Agent` and `Operational Requests` (`show object registered-ip all`, `show high-availability state`), with configuration, commit, WebUI, and CLI access disabled.
- **File-mounted rotatable secrets:** API keys are mounted read-only (`defaultMode: 0440`, `fsGroup: 65532`) and hot-reloaded on change without restarting the controller (`--api-key-file`, or separate `--peer-a-api-key-file` / `--peer-b-api-key-file`), compatible with Secret Manager CSI Driver and External Secrets Operator.

### Network Security
- **Header-only API key auth:** PAN-OS API keys are sent exclusively in the `X-PAN-KEY` HTTP header — never in URL query parameters — preventing leakage in HTTP access/proxy logs.
- **TLS 1.2+ enforcement:** The PAN-OS client enforces TLS 1.2+ with custom CA verification (`--tls-ca-file`), and `--tls-insecure` is rejected at startup in `--mode=k8s`. The workload-facing `:8080` listener supports optional TLS 1.2+ with automatic certificate hot-reload (`--tls-cert-file`/`--tls-key-file`), paired with `--tls-ca-file` in `wait-for-fw`.
- **Split ports:** `:8080` (`pan-dag-controller`) exposes only `GET /v1/ready` (`/_sim/*` endpoints are registered only in `--mode=sim`). `:9090` (`pan-dag-controller-metrics`) isolates `/healthz`, `/readyz`, and `/metrics`. `/v1/state` (cluster-wide Pod IP map) is disabled by default (`--enable-debug-state=false`, returning `404`).
- **`/v1/ready` authentication & throttling:** In `--mode=k8s`, the controller enforces caller `RemoteAddr == ip` by default (`--ready-check-source-ip=true`), rejecting queries with `403` (`pan_dag_ready_checks_total{result="denied"}`). Optional `--ready-auth-mode=tokenreview` (`--ready-token-audience`) validates a projected ServiceAccount bearer token (`--token-file` in `wait-for-fw`) and verifies its namespace matches the queried `namespace`. On-demand `require_ha_sync=true` audits are throttled via `--ha-audit-min-interval` (`2s`) and in-flight coalescing.
- **Ingress & egress `NetworkPolicy` ([deploy/k8s/02-controller-deploy.yaml](deploy/k8s/02-controller-deploy.yaml)):** Allows `:8080` ingress only from namespaces labeled `pan-dag-egress=enabled`; restricts `:9090` ingress to `pan-dag-system`, `gmp-system`, and `monitoring`; restricts controller egress to DNS (`UDP/TCP 53`) and `TCP/443` (narrow further with `ipBlock` CIDRs for your Kubernetes API server and PAN-OS management IPs in production).

### Pod Hardening
- **Minimal images:** Static Go binaries (`CGO_ENABLED=0`, `-trimpath`) built into `gcr.io/distroless/static-debian12:nonroot` (no shell or package manager).
- **Restricted Pod Security:** `pan-dag-system` enforces `pod-security.kubernetes.io/enforce: restricted`. Both `pan-dag-controller` and `wait-for-fw` run as UID/GID `65532` (`runAsNonRoot: true`), `readOnlyRootFilesystem: true`, `allowPrivilegeEscalation: false`, `seccompProfile: RuntimeDefault`, and `capabilities.drop: ["ALL"]`. Sample workload Jobs set `automountServiceAccountToken: false`.

---

## Automatic `wait-for-fw` injection

By default, workloads declare the `wait-for-fw` init-container explicitly (see [deploy/k8s/04-sample-gated-job.yaml](deploy/k8s/04-sample-gated-job.yaml)) so the base deployment stays free of admission webhook infrastructure.

To enforce first-packet readiness automatically without modifying application manifests, inject `wait-for-fw` at Pod admission time for namespaces labeled `pan-dag-egress=enabled`:

- **Policy engine (recommended if already deployed, e.g., Kyverno):** Uses a declarative `ClusterPolicy` with zero extra custom code.
- **Custom `MutatingWebhookConfiguration`:** A small HTTPS mutating webhook server (backed by cert-manager or cluster-issued TLS certs) scoped with `namespaceSelector: {matchLabels: {pan-dag-egress: enabled}}`.

### Example Kyverno `ClusterPolicy`

```yaml
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: inject-wait-for-fw
spec:
  admission: true
  background: false
  failurePolicy: Fail # Use Ignore only if Pod startup availability outweighs first-packet race risk.
  rules:
    - name: add-wait-for-fw-init-container
      match:
        any:
          - resources:
              kinds: ["Pod"]
              namespaceSelector:
                matchLabels:
                  pan-dag-egress: "enabled"
      exclude:
        any:
          - resources:
              namespaces: ["pan-dag-system", "kube-system"]
          - resources:
              annotations:
                pan-dag-egress/skip-wait: "true"
      preconditions:
        all:
          - key: "{{ request.object.spec.hostNetwork || `false` }}"
            operator: Equals
            value: false
      mutate:
        patchStrategicMerge:
          spec:
            initContainers:
              - name: wait-for-pan-tag
                image: <region>-docker.pkg.dev/<project>/<repo>/pan-dag-wait-for-fw:poc
                env:
                  - name: CONTROLLER_URL
                    value: "http://pan-dag-controller.pan-dag-system.svc.cluster.local:8080"
                  - name: POD_IP
                    valueFrom:
                      fieldRef:
                        fieldPath: status.podIP
                  - name: POD_NAMESPACE
                    valueFrom:
                      fieldRef:
                        fieldPath: metadata.namespace
                args: ["--poll-interval=50ms", "--timeout=30s"]
                resources:
                  requests: { cpu: 10m, memory: 16Mi }
                  limits: { cpu: 50m, memory: 32Mi }
                securityContext:
                  allowPrivilegeEscalation: false
                  readOnlyRootFilesystem: true
                  runAsNonRoot: true
                  runAsUser: 65532
                  capabilities: { drop: ["ALL"] }
```

**Injection considerations:**
- Always exclude `pan-dag-system` and `kube-system` to prevent circular bootstrap deadlocks.
- Exclude `hostNetwork: true` Pods (the controller intentionally skips them, so `wait-for-fw` would time out).
- If controller TLS and/or `--ready-auth-mode=tokenreview` are enabled, also inject the CA ConfigMap volume (`CONTROLLER_TLS_CA_FILE`) and projected ServiceAccount token volume (`CONTROLLER_TOKEN_FILE`).
- Decide explicitly on `failurePolicy: Fail` (strict zero-race) vs. `Ignore` (fail-open during admission webhook outages).

---

## Observability

### Prometheus Metrics (`:9090/metrics`)

The controller exposes Prometheus text-format metrics (`0.0.4`) on its dedicated internal admin port (`:9090`, Service `pan-dag-controller-metrics`). Pod scrape annotations (`prometheus.io/scrape`, `prometheus.io/port: "9090"`, `prometheus.io/path: "/metrics"`) and ingress `NetworkPolicy` allowances for `pan-dag-system`, `gmp-system`, and `monitoring` are included in [deploy/k8s/02-controller-deploy.yaml](deploy/k8s/02-controller-deploy.yaml).

| Metric | Type | Description |
| :--- | :--- | :--- |
| `pan_dag_desired_pods` | Gauge | Eligible Kubernetes Pods currently tracked for tagging. |
| `pan_dag_watched_namespaces` | Gauge | Namespaces matching `--namespace-label-selector` (`0` if disabled). |
| `pan_dag_is_leader` | Gauge | `1` if this replica holds the leader-election `Lease`, else `0`. |
| `pan_dag_initial_synced` | Gauge | `1` once informer sync and initial PAN-OS reconcile complete. |
| `pan_dag_register_total` | Counter | Total IP-to-tag registrations pushed to PAN-OS. |
| `pan_dag_unregister_total` | Counter | Total IP-to-tag unregistrations pushed to PAN-OS. |
| `pan_dag_ip_reuse_evictions_total` | Counter | Stale namespace tags evicted before reusing a recycled Pod IP. |
| `pan_dag_excluded_hostnetwork_pods_total` | Counter | Pods skipped because `hostNetwork=true`. |
| `pan_dag_reconcile_runs_total` | Counter | Periodic full reconciliation passes completed. |
| `pan_dag_last_sync_duration_milliseconds` | Gauge | Duration of the most recent PAN-OS `user-id` batch sync. |
| `pan_dag_delta_retries_total` | Counter | Scheduled exponential-backoff retries after failed syncs. |
| `pan_dag_api_errors_total` | Counter | Total PAN-OS XML-API request errors. |
| `pan_dag_ha_active_peer_info{peer="..."}` | Gauge | Currently recognized Active PAN-OS peer (value `1`). |
| `pan_dag_ha_failovers_detected_total` | Counter | Active/Passive HA role transitions observed. |
| `pan_dag_ha_split_brain` | Gauge | `1` if multiple PAN-OS peers report active simultaneously. |
| `pan_dag_ha_no_active` | Gauge | `1` if zero PAN-OS peers report active. |
| `pan_dag_ha_audit_runs_total` | Counter | Active-vs-Passive HA sync audit passes completed. |
| `pan_dag_ha_audit_throttled_total` | Counter | On-demand HA audit triggers coalesced by cooldown or active run. |
| `pan_dag_ha_drift_detected_total` | Counter | Drift entries found between Active and Passive peers. |
| `pan_dag_ha_drift_healed_total` | Counter | Drift entries auto-healed on the Passive peer. |
| `pan_dag_ha_drift_remaining` | Gauge | Current unresolved drift entries between Active and Passive peers. |
| `pan_dag_ready_checks_total{result="..."}` | Counter | `/v1/ready` gate outcomes (`ready`, `pending`, `conflict`, `denied`). |

See [Recommended HA Alerts](#4-recommended-ha-alerts-9090metrics) for alert thresholds based on these metrics.

#### Example GKE Managed Service for Prometheus (`PodMonitoring`)

```yaml
apiVersion: monitoring.googleapis.com/v1
kind: PodMonitoring
metadata:
  name: pan-dag-controller
  namespace: pan-dag-system
spec:
  selector:
    matchLabels:
      app: pan-dag-controller
  endpoints:
    - port: admin
      path: /metrics
      interval: 15s
```

### Logs
- `pan-dag-controller` emits structured JSON logs (`log/slog`) to `stdout` (collected automatically by Cloud Logging on GKE) covering delta syncs, batch counts/durations, recycled-IP evictions, namespace opt-in/opt-out events, HA role transitions, split-brain/no-active errors, drift detection/healing, and denied `/v1/ready` calls.
- `wait-for-fw` emits concise single-line `READY` (with IP, tag, active peer, attempts, elapsed latency) or `FAIL-CLOSED` messages to `stdout`/`stderr`.
- For post-incident forensics (*which Pod owned IP `x` at timestamp `t`?*), correlate controller logs with GKE **VPC Flow Logs** (`INCLUDE_ALL_METADATA`, which preserves `src_gke_details.pod` when default SNAT is disabled) and PAN-OS traffic/URL/IP-tag logs in your SIEM.

### Health Probes & Optional Debug State
- `GET :9090/healthz` — process liveness probe (`200 ok`).
- `GET :9090/readyz` — readiness probe (`200 ready` only when holding the leader `Lease` and `pan_dag_initial_synced == 1`; `503` otherwise).
- `GET :9090/v1/state` — disabled by default (`404`). Pass `--enable-debug-state=true` only for troubleshooting and inspect via `kubectl -n pan-dag-system port-forward svc/pan-dag-controller-metrics 9090:9090`.

---

## XML-API calls

All controller-to-firewall calls are `POST /api/` requests encoded as `application/x-www-form-urlencoded` with the API key sent exclusively in the `X-PAN-KEY` header (never in URL query parameters), implemented in [internal/panos/xmlapi.go](internal/panos/xmlapi.go).

Unregistrations and registrations are sent in **separate** batched requests (default max `500` entries per batch), always sending unregistrations first. On the wire, `cmd` is compact single-line URL-encoded XML (pretty-printed below for readability).

### 1. Register Pod IP → Tag (`type=user-id`)

```http
POST /api/ HTTP/1.1
Host: 10.0.255.5
Content-Type: application/x-www-form-urlencoded
X-PAN-KEY: <PAN_OS_API_KEY>

type=user-id&cmd=<URL-encoded XML below>
```

Decoded `cmd` payload (`persistent="0"` avoids writing ephemeral Pod churn to disk; default `timeout="3600"` from `--tag-ttl-seconds`):

```xml
<uid-message>
  <version>2.0</version>
  <type>update</type>
  <payload>
    <register>
      <entry ip="10.196.1.17" persistent="0">
        <tag>
          <member timeout="3600">k8s.cl_gke-prod-app-01.ns_app1</member>
        </tag>
      </entry>
      <entry ip="10.196.1.19" persistent="0">
        <tag>
          <member timeout="3600">k8s.cl_gke-prod-app-01.ns_app2</member>
        </tag>
      </entry>
    </register>
  </payload>
</uid-message>
```

Equivalent `curl`:

```bash
curl --cacert panos-ca.pem -X POST "https://10.0.255.5/api/" \
  -H "X-PAN-KEY: ${PAN_API_KEY}" \
  --data-urlencode "type=user-id" \
  --data-urlencode 'cmd=<uid-message><version>2.0</version><type>update</type><payload><register><entry ip="10.196.1.17" persistent="0"><tag><member timeout="3600">k8s.cl_gke-prod-app-01.ns_app1</member></tag></entry></register></payload></uid-message>'
```

### 2. Unregister Pod IP → Tag (`type=user-id`)

Same endpoint and headers (`type=user-id`), without `persistent` or `timeout` attributes:

```xml
<uid-message>
  <version>2.0</version>
  <type>update</type>
  <payload>
    <unregister>
      <entry ip="10.196.1.17">
        <tag>
          <member>k8s.cl_gke-prod-app-01.ns_app1</member>
        </tag>
      </entry>
    </unregister>
  </payload>
</uid-message>
```

### 3. Read Current Registered IPs (`type=op` — full reconcile & HA drift audit)

Same endpoint and headers:

```text
type=op
cmd=<show><object><registered-ip><all></all></registered-ip></object></show>
```

### 4. Check HA Role (`type=op` — sent to both peers)

Same endpoint and headers:

```text
type=op
cmd=<show><high-availability><state></state></high-availability></show>
```

---

## References

### PAN-OS XML API & Dynamic Address Groups (DAGs)
- [Get Started with the PAN-OS XML API (PAN-OS 11.1)](https://docs.paloaltonetworks.com/pan-os/11-1/pan-os-panorama-api/get-started-with-the-pan-os-xml-api) — `/api/` endpoint usage and `X-PAN-KEY` header authentication.
- [PAN-OS XML API Request Types and Actions](https://docs.paloaltonetworks.com/ngfw/api/pan-os-xml-api-request-types-and-actions) — `type=user-id` and `type=op` request semantics.
- [Apply User-ID Mapping and Populate Dynamic Address Groups (XML API)](https://docs.paloaltonetworks.com/ngfw/api/pan-os-xml-api-use-cases/apply-user-id-mapping-and-populate-dynamic-address-groups-api) — `<uid-message>` `<register>` / `<unregister>` XML payload schema (`<tag><member timeout="...">`).
- [Register IP Addresses and Tags Dynamically](https://docs.paloaltonetworks.com/network-security/security-policy/administration/objects/addresses/register-ip-addresses-and-tags-dynamically) — runtime `registered-ip` mappings, timeouts, persistence, and dynamic DAG evaluation without commit.
- [Use Tags to Group and Visually Distinguish Objects (PAN-OS 11.1)](https://docs.paloaltonetworks.com/pan-os/11-1/pan-os-admin/policy/use-tags-to-group-and-visually-distinguish-objects) — tag naming and length constraints.
- [CLI Commands for Dynamic IP Addresses and Tags (PAN-OS 11.1)](https://docs.paloaltonetworks.com/pan-os/11-1/pan-os-admin/policy/cli-commands-for-dynamic-ip-addresses-and-tags) — `show object registered-ip all`, `show object dynamic-address-group all`, and IP-tag troubleshooting commands.

### High Availability & PAN-OS 11.1 Release Notes
- [HA Synchronization Reference (PAN-OS 11.1)](https://docs.paloaltonetworks.com/pan-os/11-1/pan-os-admin/high-availability/reference-ha-synchronization) — Active/Passive HA synchronization behavior across peers.
- [PAN-OS 11.1.10-h35 Addressed Issues](https://docs.paloaltonetworks.com/pan-os/11-1/pan-os-release-notes/pan-os-11-1-10-known-and-addressed-issues/pan-os-11-1-10-h35-addressed-issues) and [PAN-OS 11.1.16-h3 Addressed Issues](https://docs.paloaltonetworks.com/pan-os/11-1/pan-os-release-notes/pan-os-11-1-16-known-and-addressed-issues/pan-os-11-1-16-h3-addressed-issues) — documents `PAN-329738` (PA-VM registered IP-Tag mappings failing to populate DAG membership after an upgrade).

### Policy Design (Custom URL Categories / SNI)
- [Create a Custom URL Category](https://docs.paloaltonetworks.com/advanced-url-filtering/administration/configuring-url-filtering/url-category-exceptions/create-a-custom-url-category) — TLS SNI/CN hostname matching used in [deploy/panos/scm-dag-policy-example.md](deploy/panos/scm-dag-policy-example.md) to avoid per-object FQDN IP resolution limits.

### Native Kubernetes & SCM / Panorama Feature Parity
- [Strata Cloud Manager and Panorama Feature Parity](https://docs.paloaltonetworks.com/compatibility-matrix/reference/feature-parity) — Panorama-only status of the Kubernetes plugin and CN-Series relative to SCM.
- [Panorama Plugin for Kubernetes Release Notes](https://docs.paloaltonetworks.com/plugins/vm-series-and-panorama-plugins-release-notes/panorama-plugin-for-kubernetes) — Panorama-managed Kubernetes integration overview.
- [Cloud IP-Tag Collector on SCM (GCP)](https://docs.paloaltonetworks.com/strata-cloud-manager/navigation/configuration-scm/configuration-ip-tag-collection/cloud-ip-tag-collector-on-scm-gcp) — GCP VM-level IP-tag harvesting in SCM.
- [Configure an IP-Tag Cloud Connection (Cloud Identity Engine)](https://docs.paloaltonetworks.com/identity/cloud-identity-engine/identify-users-and-devices-with-cie/redistribute-identification-information-from-ngfws-to-the-cloud/configure-an-ip-tag-cloud-connection) — CIE IP-tag redistribution.
- [Prisma AIRS — Harvesting IP-Tags from Kubernetes Clusters](https://docs.paloaltonetworks.com/prisma-airs/ai-runtime-security/airs-vm-firewall/use-case-harvesting-ip-tags-k8s-clusters) — Prisma AIRS Kubernetes IP-tag collection scope.

