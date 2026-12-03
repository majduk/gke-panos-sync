# Proof of Concept Examples

This guide covers two ways to try the controller and `wait-for-fw` init-container gate:

1. [Example 1: Local Dry Run (Zero Cluster Required)](#example-1-local-dry-run-zero-cluster-required) — run the in-memory mock PAN-OS HA pair and controller locally.
2. [Example 2: GKE Run (GCP Sandbox + 2-VM Simulated PAN-OS HA Pair)](#example-2-gke-run-gcp-sandbox--2-vm-simulated-pan-os-ha-pair) — deploy a real GKE Standard cluster, two simulated PAN-OS HA VMs, and an Active/Standby Internal Passthrough NLB via Terraform.

> To deploy against an existing GKE cluster and real PAN-OS VM-Series firewalls, see [README.md](README.md#quick-start).

### Default Sample DAG Egress Rules (`mock-panos`)

Both examples use the prefix `k8s.cl_<cluster>.ns_`. Unmatched traffic fails closed with HTTP `403` (`gke-default-deny`), and an unmanaged static entry (`10.192.17.99 → manual.ops.jumphost`) is pre-seeded to verify prefix isolation.

| Namespace | Required DAG Tag | Rule Name | Allowed FQDNs |
| :--- | :--- | :--- | :--- |
| `billing` | `k8s.cl_<cluster>.ns_billing` | `gke-billing-egress` | `api.stripe.com`, `*.billing.example.com` |
| `erp` | `k8s.cl_<cluster>.ns_erp` | `gke-erp-egress` | `erp.example.com`, `auth.microsoftonline.com` |
| `payments` | `k8s.cl_<cluster>.ns_payments` | `gke-payments-egress` | `gateway.adyen.com` |

---

## Example 1: Local Dry Run (Zero Cluster Required)

> **Toolchain note:** `go.mod` targets `go 1.23.0`. The [Makefile](Makefile) passes `GOEXPERIMENT=none GOTOOLCHAIN=local`.

### Automated 5-Scenario Demo

```bash
# 1. Run unit and integration tests (with race detector)
make test

# 2. Run the self-contained 5-scenario demo (~1 second)
make demo

# 3. Compile static binaries into ./bin/
make build
```

`make demo` walks through:
1. **Namespace-only tagging & safety:** Registers `billing/billing-api-0` (`10.196.0.15` → `k8s.cl_gke-prod-app-01.ns_billing`), excludes a `hostNetwork: true` Pod (`10.193.3.4`), allows `api.stripe.com`, denies `evil.example.com`, and preserves unmanaged tag `10.192.17.99 → manual.ops.jumphost`.
2. **Job startup race (ungated vs. gated):** With `120ms` simulated XML-API latency, an ungated Job firing at `t=0ms` is denied (`gke-default-deny`), while a `wait-for-fw`-gated Job waits ~`140–170ms` and succeeds on its first packet.
3. **Recycled Pod IP safety:** Reassigning `10.196.0.15` from `billing` → `erp` returns `409 Conflict` pre-eviction, sends `<unregister>` before `<register>`, and verifies zero `api.stripe.com` leak.
4. **HA sync drift & auto-heal:** Injects a silent HA2 sync drop; Active holds `10.196.0.42` while Passive does not; `require_ha_sync=true` returns `503`; the HA audit detects drift, heals Passive directly, and flips the gate to `200 OK`.
5. **Live Active/Passive failover:** Swaps `pan-fw-01a` → `pan-fw-01b`; healed `10.196.0.42` passes immediately on `pan-fw-01b`; the controller detects the failover and sends a new Pod (`10.196.0.99`) straight to `pan-fw-01b`.

### Interactive Multi-Terminal Dry Run (`pair` Mode)

Default local ports use `18441`, `18442`, `18080` (ready/sim), and `19090` (admin/metrics).

```bash
# Terminal 1: Mock PAN-OS HA pair (pan-fw-01a :18441 Active, pan-fw-01b :18442 Passive)
make run-mock

# Terminal 2: Controller in standalone simulator mode (:18080 ready/sim, :19090 admin/metrics)
make run-controller-sim

# Terminal 3: Inject pods, test wait-for-fw, simulate HA sync drift & failover, inspect metrics
curl -s -X POST http://127.0.0.1:18080/_sim/pods \
  -d '{"uid":"1","name":"pay-0","namespace":"payments","podIP":"10.196.0.42","phase":"Running"}'

./bin/wait-for-fw --controller-url=http://127.0.0.1:18080 --pod-ip=10.196.0.42 --namespace=payments
curl -s "http://127.0.0.1:18441/_sim/check-egress?ip=10.196.0.42&fqdn=gateway.adyen.com"

# Inject HA2 sync drop and add another pod
curl -s -X POST "http://127.0.0.1:18441/_sim/ha-sync-drop?enabled=true"
curl -s -X POST http://127.0.0.1:18080/_sim/pods \
  -d '{"uid":"2","name":"bill-0","namespace":"billing","podIP":"10.196.0.55","phase":"Running"}'
curl -s http://127.0.0.1:18441/_sim/status   # pan-fw-01a has .55; pan-fw-01b missing until 5s audit heals it
curl -s -X POST http://127.0.0.1:18080/_sim/audit-ha
curl -s -X POST http://127.0.0.1:18441/_sim/failover
curl -s http://127.0.0.1:19090/metrics | grep -v '^#'
```

---

## Example 2: GKE Run (GCP Sandbox + 2-VM Simulated PAN-OS HA Pair)

The Terraform stack in [deploy/terraform/gcp/](deploy/terraform/gcp/) provisions an org-policy-compliant GCP sandbox environment (Shielded VMs + Secure Boot, OS Login, zero public IPs, zero SA JSON keys, custom VPC, Secret Manager API key):

- **VPC & NAT:** `vpc-pan-dag-poc` (`europe-west1`), `snet-pan-nva` (`10.192.0.0/27`), `snet-gke-nodes` (`10.193.3.0/26`, secondary `pods-default` `10.196.0.0/18`, `services` `10.196.64.0/22`), `crtr-pan-dag-poc` + `nat-pan-dag-poc`.
- **GKE Standard cluster:** `gke-poc-app-01` (`europe-west1-b`), 2× `e2-standard-2` Shielded private nodes, **Dataplane V2**, **`--disable-default-snat`**, Workload Identity.
- **2× Mock PAN-OS HA VMs (`e2-small`, Debian 12, `mock-panos --mode=node` via systemd, `api-latency=120ms`):**
  - `pan-fw-01a` (`europe-west1-b`, `10.192.0.5`, primary UMIG)
  - `pan-fw-01b` (`europe-west1-c`, `10.192.0.6`, failover UMIG)
- **Internal Passthrough NLB (Active/Standby HA):** `hlthc-pan-ilb-01` (HTTP `/_ha/healthz:8081`), `bksvc-pan-ilb-01` (`PER_CONNECTION`, `NEVER_PERSIST`, `failover_ratio=1.0`, `drop_traffic_if_unhealthy=true`, `disable_connection_drain_on_failover=true`), VIP **`10.192.0.10`**.
- **Supporting services:** Artifact Registry (`pan-dag-controller:poc`, `pan-dag-wait-for-fw:poc`), GCS staging bucket for the `mock-panos` binary, Secret Manager secret `pan-sim-xml-api-key`.
- **Kubernetes workloads:** 2-replica `pan-dag-system/pan-dag-controller` with Kubernetes `Lease` leader election (`1/2 READY` expected — only the active, reconciled leader receives `/v1/ready` traffic), split ports (`:8080` workload `/v1/ready` with `RemoteAddr == ip` check; `:9090` internal probes/metrics with `/v1/state` disabled), file-mounted hot-reloaded API key secret, dynamic `pan-dag-egress=enabled` namespace watch (`--ha-audit-interval=10s --ha-audit-min-interval=2s --ha-heal-mode=push-passive`), `PodDisruptionBudget`, `PriorityClass`, ingress/egress `NetworkPolicy`, `ValidatingAdmissionPolicy` (`deny-hostnetwork-in-dag-namespaces` covering `hostNetwork`/`hostPID`/`hostIPC` + `protect-pan-dag-namespace-label` in `Audit`/`Warn`), and namespaces `billing`, `erp`, `payments` labeled `pan-dag-egress=enabled`.

### 1. Deploy, Verify & Tear Down

All scripts require `GCP_ACCOUNT` to be explicitly set (preventing accidental writes against another active `gcloud` profile) and store cluster credentials in an isolated `.kubeconfig-poc` file without modifying `~/.kube/config`.

```bash
# Authenticate your GCP account
export GCP_ACCOUNT="<your-account>@example.com"
gcloud auth login "${GCP_ACCOUNT}"

# Provision project (or pass PROJECT_ID=...), Terraform infra, images, and K8s manifests
./deploy/terraform/gcp/scripts/deploy.sh

# Run live E2E checks (ILB health, leader election, admission & security checks, gated Job, HA drift auto-heal, failover)
./deploy/terraform/gcp/scripts/verify.sh

# Tear down when finished (add DELETE_PROJECT=true to also delete the GCP project)
./deploy/terraform/gcp/scripts/destroy.sh
```

> **Note:** After `verify.sh` finishes, `pan-fw-01b` (`10.192.0.6`) is Active (`HEALTHY` on ILB `10.192.0.10`), `pan-fw-01a` (`10.192.0.5`) is Passive with `drop_ha_sync=true`, and `payments/pay-ha-test` remains running.

### 2. Run an Ad-Hoc Gated Workload (`kubectl`)

Point `kubectl` at the sandbox cluster (`export KUBECONFIG=deploy/terraform/gcp/.kubeconfig-poc` or `gcloud container clusters get-credentials ...`):

```bash
export PROJECT_ID="<your-gcp-project-id>"

kubectl -n billing delete job demo-billing-job --ignore-not-found

cat <<EOF | kubectl apply -f -
apiVersion: batch/v1
kind: Job
metadata:
  name: demo-billing-job
  namespace: billing
spec:
  backoffLimit: 1
  template:
    spec:
      restartPolicy: Never
      initContainers:
        - name: wait-for-pan-tag
          image: europe-west1-docker.pkg.dev/${PROJECT_ID}/pan-dag-poc/pan-dag-wait-for-fw:poc
          env:
            - name: CONTROLLER_URL
              value: "http://pan-dag-controller.pan-dag-system.svc.cluster.local:8080"
            - name: POD_IP
              valueFrom: { fieldRef: { fieldPath: status.podIP } }
            - name: POD_NAMESPACE
              valueFrom: { fieldRef: { fieldPath: metadata.namespace } }
          args: ["--poll-interval=50ms", "--timeout=20s"]
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            runAsNonRoot: true
            runAsUser: 65532
            capabilities: { drop: ["ALL"] }
      containers:
        - name: app
          image: curlimages/curl:8.10.1
          env:
            - name: POD_IP
              valueFrom: { fieldRef: { fieldPath: status.podIP } }
          command:
            - sh
            - -ec
            - |
              echo "=== Pod IP: \${POD_IP} ==="
              for fqdn in api.stripe.com erp.example.com evil.example.com; do
                echo "--- \${fqdn} ---"
                curl -sS -w "\nHTTP=%{http_code}\n" \
                  "http://10.192.0.10:8441/_sim/check-egress?ip=\${POD_IP}&fqdn=\${fqdn}"
              done
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            runAsNonRoot: true
            runAsUser: 65532
            capabilities: { drop: ["ALL"] }
EOF

kubectl -n billing wait --for=condition=complete job/demo-billing-job --timeout=90s
kubectl -n billing logs job/demo-billing-job -c wait-for-pan-tag
kubectl -n billing logs job/demo-billing-job -c app
```

Expected output: `api.stripe.com` → **HTTP 200** (`gke-billing-egress`), `erp.example.com` → **HTTP 403** (`erp`-only), `evil.example.com` → **HTTP 403** (`gke-default-deny`).

For a standalone Job manifest template targeting real HTTPS egress, see [deploy/k8s/04-sample-gated-job.yaml](deploy/k8s/04-sample-gated-job.yaml):
```bash
kubectl apply -f deploy/k8s/04-sample-gated-job.yaml
kubectl -n billing logs job/billing-invoice-sync -c wait-for-pan-tag
```

### 3. Useful Companion Checks & Cleanup

- **Test `ValidatingAdmissionPolicy` (`hostNetwork: true` denial):**
  ```bash
  kubectl -n billing run bad-hostnet --image=busybox:1.36 --restart=Never \
    --overrides='{"spec":{"hostNetwork":true,"containers":[{"name":"c","image":"busybox:1.36","command":["sleep","5"]}]}}'
  ```
- **Tail controller logs:** `kubectl -n pan-dag-system logs -f deployment/pan-dag-controller`
- **Cleanup:** `kubectl -n billing delete job demo-billing-job`
