# Proof of Concept Examples

This guide covers three ways to try the controller and `wait-for-fw` init-container gate:

1. [Example 1: Local Dry Run (Zero Cluster Required)](#example-1-local-dry-run-zero-cluster-required) — run the in-memory mock PAN-OS HA pair and controller locally.
2. [Example 2: GKE Run (GCP Sandbox + 2-VM Simulated PAN-OS HA Pair)](#example-2-gke-run-gcp-sandbox--2-vm-simulated-pan-os-ha-pair) — deploy a real GKE Standard cluster, two simulated PAN-OS HA VMs, and an Active/Standby Internal Passthrough NLB via Terraform.
3. [Example 3: Real PAN-OS 11.1 VM-Series (Single Unlicensed BYOL VM on GCP)](#example-3-real-pan-os-111-vm-series-single-unlicensed-byol-vm-on-gcp) — deploy a single private, unlicensed Palo Alto Networks VM-Series BYOL firewall (zero third-party Marketplace software fee) to test real PAN-OS XML-API integration over IAP tunnels.

> To deploy against an existing GKE cluster and licensed production PAN-OS VM-Series firewalls, see [README.md](README.md#quick-start).

### Default Sample DAG Egress Rules (`mock-panos`)

Examples 1 and 2 use the prefix `k8s.cl_<cluster>.ns_`. Unmatched traffic fails closed with HTTP `403` (`gke-default-deny`), and an unmanaged static entry (`10.192.17.99 → manual.ops.jumphost`) is pre-seeded to verify prefix isolation.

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

---

## Example 3: Real PAN-OS 11.1 VM-Series (Single Unlicensed BYOL VM on GCP)

The standalone Terraform stack in [deploy/terraform/gcp-byol-vmseries/](deploy/terraform/gcp-byol-vmseries/) deploys a single private Palo Alto Networks **VM-Series BYOL** instance from the official public image project (`paloaltonetworksgcp-public`, `vmseries-flex-byol` license). Because it uses the BYOL image without a Marketplace PAYG bundle, there is **zero third-party software license charge** — only standard Compute Engine and Cloud NAT costs apply.

- **Network & access:** Dedicated private management VPC `vpc-pan-byol-mgmt` (`10.200.0.0/28`), Cloud Router + Cloud NAT (outbound-only), **zero public IPs**, and an ingress firewall rule permitting `TCP/22` and `TCP/443` **strictly from IAP (`35.235.240.0/20`)**. `nic0` remains the PAN-OS management interface (`10.200.0.5`) so `gcloud compute start-iap-tunnel` works directly.
- **Optional dataplane NICs:** Set `ENABLE_DATAPLANE_NICS=true` to also provision `vpc-pan-byol-untrust` (`10.200.1.0/28` + Cloud NAT) and `vpc-pan-byol-trust` (`10.200.2.0/24`), attach `nic1`/`nic2`, and enable IP forwarding for L3/L4 egress tests.
- **Optional project-scoped org-policy overrides (`MANAGE_ORG_POLICIES=true`, default):** Designed for restricted GCP sandbox/enterprise organizations (`roles/orgpolicy.policyAdmin` required). Narrowly overrides only this project:
  - `compute.trustedImageProjects`: merges `projects/paloaltonetworksgcp-public` with inherited parent values (`inherit_from_parent = true`).
  - `compute.requireShieldedVm`: `false` (avoids Secure Boot rejections on BYOL images).
  - `compute.requireOsLogin`: `false` (PAN-OS bootstraps the `admin` SSH key via instance metadata `ssh-keys`, not OS Login).
  - `compute.vmCanIpForward`: allowed only when `ENABLE_DATAPLANE_NICS=true`.
  - `compute.vmExternalIpAccess`: left untouched (no external IPs are created).
  - Pass `MANAGE_ORG_POLICIES=false` if your organization does not enforce these constraints or you prefer managing them outside Terraform.
- **SSH key hygiene:** `deploy.sh` generates an RSA-4096 keypair **outside the repository** (`~/.ssh/pan-byol-poc` by default, override via `SSH_KEY_FILE`) and writes local deployment parameters to the gitignored `deploy/terraform/gcp-byol-vmseries/terraform.tfvars` (`0600`).

### Unlicensed BYOL Capabilities & Limitations

| Feature | Unlicensed BYOL | Notes |
| :--- | :--- | :--- |
| WebUI / CLI / XML API (`type=op`, config) | Yes | Full management plane is reachable after first boot (~5–10 min). |
| Basic L3/L4 forwarding, NAT, Security Policy | Yes | Requires `ENABLE_DATAPLANE_NICS=true`; subject to low unlicensed capacity limits. |
| Custom URL Categories (SNI/CN lists) | Yes | Static custom URL lists do not require a PAN-DB license. |
| Dynamic Address Groups (`type=user-id`) | Yes | Verified on PAN-OS 11.1.15: `<register>`/`<unregister>` immediately populate/remove DAG members with no commit. Note that PAN-OS displays `members: (not in use)` until a DAG is referenced by at least one committed security policy rule. |
| Traffic / Threat / URL Logs | No | Local Monitor logs stay empty; use `show session all` and rule hit counts instead. |
| Active/Passive HA | No | Requires licensed unique serial numbers/UUIDs; omit `--peer-b-url` so the controller runs in standalone mode. |

> To unlock traffic logs, full DAG/App-ID features, or an Active/Passive HA pair later, apply a temporary evaluation or Software NGFW Flex auth code in the firewall WebUI under **Device → Licenses**.

### 1. Deploy the Standalone BYOL Firewall

Optional — list current PAN-OS 11.1 BYOL images before deploying (default in Terraform is `projects/paloaltonetworksgcp-public/global/images/vmseries-flex-byol-11115`):
```bash
export GCP_ACCOUNT="<your-account>@example.com"
gcloud auth login "${GCP_ACCOUNT}"

gcloud compute images list \
  --project=paloaltonetworksgcp-public \
  --filter="name~vmseries-flex-byol-111" \
  --format="table(name,family,status)" \
  --account="${GCP_ACCOUNT}"
```

Provision a dedicated project (or reuse an existing one by exporting `PROJECT_ID="<your-gcp-project-id>"`):
```bash
# Optional overrides: PROJECT_ID, REGION, ZONE, MACHINE_TYPE, PANOS_IMAGE,
#                     ENABLE_DATAPLANE_NICS=true, MANAGE_ORG_POLICIES=false,
#                     SSH_KEY_FILE, FOLDER_ID, ORG_ID, BILLING_ACCOUNT
./deploy/terraform/gcp-byol-vmseries/scripts/deploy.sh
```

Wait **5–10 minutes** for PAN-OS first-time initialization to finish before opening tunnels.

### 2. Set the `admin` Password & Generate an XML-API Key (via IAP)

```bash
export PROJECT_ID="<your-gcp-project-id>"
export ZONE="europe-west1-b"

# Terminal 1: Open IAP tunnel for SSH (TCP/22 -> 127.0.0.1:2222)
gcloud compute start-iap-tunnel pan-byol-01 22 \
  --local-host-port=127.0.0.1:2222 \
  --zone="${ZONE}" --project="${PROJECT_ID}" --account="${GCP_ACCOUNT}"

# Terminal 2: Open IAP tunnel for HTTPS / XML API (TCP/443 -> 127.0.0.1:8443)
gcloud compute start-iap-tunnel pan-byol-01 443 \
  --local-host-port=127.0.0.1:8443 \
  --zone="${ZONE}" --project="${PROJECT_ID}" --account="${GCP_ACCOUNT}"
```

In **Terminal 3**, SSH in as `admin` (using the RSA key outside the repo) and set a strong password:
```bash
ssh -i "${HOME}/.ssh/pan-byol-poc" -p 2222 admin@127.0.0.1
```
Inside the PAN-OS CLI:
```text
configure
set mgt-config users admin password
commit
exit
```

Then generate a dedicated XML-API key (see Palo Alto Networks [Generate API Key](https://docs.paloaltonetworks.com/ngfw/api/api-authentication-and-security/generate-api-key); for real clusters, create a dedicated least-privilege XML-API admin role per [deploy/panos/scm-dag-policy-example.md](deploy/panos/scm-dag-policy-example.md)):
```bash
# Prompt without echoing so the password is not saved in shell history
read -r -s -p "PAN-OS admin password: " PAN_ADMIN_PASS; echo
curl -sk -X POST "https://127.0.0.1:8443/api/" \
  --data-urlencode "type=keygen" \
  --data-urlencode "user=admin" \
  --data-urlencode "password=${PAN_ADMIN_PASS}"
unset PAN_ADMIN_PASS
```
Copy the `<key>...</key>` value from the XML response into a `0600` local file outside the repo (or `export PAN_API_KEY=...`).

### 3. Test the Controller Against Real PAN-OS 11.1

Build the local binaries (`make build`) and run `pan-dag-controller` in standalone simulator mode (`--peer-b-url` omitted) over the HTTPS IAP tunnel (`-k` / `--tls-insecure` is allowed in `--mode=sim` only for the default self-signed firewall cert):
```bash
# Terminal 3: Start controller against pan-byol-01 via the IAP HTTPS tunnel
make build
PAN_API_KEY="<paste-generated-key>" ./bin/controller \
  --mode=sim \
  --cluster=gke-byol-lab \
  --peer-a-name=pan-byol-01 \
  --peer-a-url=https://127.0.0.1:8443 \
  --tls-insecure \
  --listen-addr=127.0.0.1:18080 \
  --admin-listen-addr=127.0.0.1:19090
```

In **Terminal 4**, inject a test Pod, verify `wait-for-fw`, check metrics, and confirm the XML-API call on the firewall:
```bash
# Register a test Pod IP in namespace app1
curl -s -X POST http://127.0.0.1:18080/_sim/pods \
  -d '{"uid":"1","name":"app1-0","namespace":"app1","podIP":"10.196.0.42","phase":"Running"}'

# Verify the init-container readiness gate returns READY
./bin/wait-for-fw \
  --controller-url=http://127.0.0.1:18080 \
  --pod-ip=10.196.0.42 \
  --namespace=app1

# Inspect Prometheus metrics (expect pan_dag_register_total >= 1, pan_dag_api_errors_total == 0)
curl -s http://127.0.0.1:19090/metrics | grep -E '^pan_dag_(register|unregister|api_errors|desired_pods)'

# Unregister when done testing
curl -s -X DELETE "http://127.0.0.1:18080/_sim/pods?namespace=app1&name=app1-0"
```

On the **PAN-OS CLI** (via SSH), verify the registered IP-to-tag mapping directly:
```text
show high-availability state
show object registered-ip all
show object dynamic-address-group all
```

> **Using `--mode=k8s` with a real GKE cluster:** `--tls-insecure` is intentionally rejected in `--mode=k8s`. To connect an in-cluster controller to `pan-byol-01`, replace the firewall's self-signed management certificate with one signed by your lab CA (including `IP:10.200.0.5` in the SAN) and mount that CA bundle via `--tls-ca-file`, with VPC connectivity allowing `TCP/443` from `pan-dag-system` Pods to `10.200.0.5`.

### 4. Full 3-NIC + GKE Scale & 3-Hour Soak Tests (Optional)

To test real GKE egress routed through `pan-byol-01` (with `enable_dataplane_nics = true` and `enable_gke_lab = true`), keep `route_trust_egress_via_pan = false` during initial cluster creation so the 6 private `e2-standard-2` nodes bootstrap in parallel with PAN-OS first boot, then configure PAN-OS via XML API and flip `route_trust_egress_via_pan = true` to route `0.0.0.0/0` (priority `800`) to `10.200.2.5`:

1. **Configure PAN-OS interfaces, routes, static SNAT, lab CA cert (`--tls-ca-file`), DAGs (`dag-app1`, `dag-scale`), Custom URL Category (`custom-allow-app1`), and fail-closed Security Policy rules (`reset-both` default deny):**
   ```bash
   PAN_API_KEY_FILE="<path-to-0600-key-file>" \
     CERT_DIR="${HOME}/.pan-byol-lab-certs" \
     ./deploy/terraform/gcp-byol-vmseries/scripts/configure-panos-lab.sh
   ```
2. **Deploy `pan-dag-controller` (`--mode=k8s`)** targeting `https://10.200.2.5` (the `trust` NIC Interface Management Profile) with ConfigMap `panos-ca-bundle` mounted at `--tls-ca-file=/etc/panos-ca/ca.crt`, then apply `route_trust_egress_via_pan = true`.
3. **Test 1 — 500-Pod performance test** (`0 → 500 → 0` real `gke.gcr.io/pause` Pods in namespace `scale-test`; measures K8s PodIP assignment, `registered-ip`, `dag-scale` member-list convergence, controller metrics, and PAN-OS mgmt CPU/memory):
   ```bash
   GCP_ACCOUNT="<your-account>@example.com" \
     PAN_API_KEY_FILE="<path-to-0600-key-file>" \
     ./deploy/terraform/gcp-byol-vmseries/scripts/test-perf-500-pods.sh
   ```
4. **Test 2 — 3-hour long-running soak test** (`wait-for-fw`-gated Pod in namespace `app1` probing allowlisted `https://example.com/` and denied `https://www.iana.org/` every `15s` across 3 full `3600s` TTL windows):
   ```bash
   # Start soak Pod and verify initial allow/deny probe
   GCP_ACCOUNT="<your-account>@example.com" \
     AR_REPO="<region>-docker.pkg.dev/<your-gcp-project-id>/pan-dag-lab" \
     ./deploy/terraform/gcp-byol-vmseries/scripts/test-soak-3h.sh start

   # Check progress or collect final report (probes, latency percentiles, TTL refreshes, PAN-OS rule hit counts)
   GCP_ACCOUNT="<your-account>@example.com" \
     PAN_API_KEY_FILE="<path-to-0600-key-file>" \
     ./deploy/terraform/gcp-byol-vmseries/scripts/test-soak-3h.sh collect
   ```

### 5. Tear Down

Destroy the VM and networking resources when finished so compute/NAT charges stop immediately (add `DELETE_PROJECT=true` to also delete the dedicated project):
```bash
GCP_ACCOUNT="<your-account>@example.com" \
  ./deploy/terraform/gcp-byol-vmseries/scripts/destroy.sh
```
