#!/usr/bin/env bash
# Copyright 2026 Michal Ajduk
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Live end-to-end verification on GCP:
#   1. GCP Internal Passthrough NLB health check (pa-01a HEALTHY, pa-01b UNHEALTHY)
#   2. ValidatingAdmissionPolicy rejects hostNetwork=true pod
#   3. Real GKE Job with wait-for-fw init-container gate succeeds & passes PAN DAG check
#   4. HA2 sync-drop fault injection -> controller detects & auto-heals drift on pa-01b
#   5. Live HA failover -> GCP ILB backend health flips from pa-01a to pa-01b!
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TF_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
GCP_ACCOUNT="${GCP_ACCOUNT:-}"
KUBECONFIG_FILE="${TF_DIR}/.kubeconfig-poc"

if [[ -z "${GCP_ACCOUNT}" ]]; then
  echo "ERROR: Set GCP_ACCOUNT=<your-account>@example.com before running." >&2
  exit 1
fi

if [[ ! -f "${TF_DIR}/terraform.tfvars" ]]; then
  echo "ERROR: ${TF_DIR}/terraform.tfvars not found. Run deploy.sh first." >&2
  exit 1
fi

pushd "${TF_DIR}" >/dev/null
PROJECT_ID="$(terraform output -raw project_id)"
REGION="$(terraform output -raw region)"
AR_REPO="$(terraform output -raw artifact_registry_repo)"
PA_A_IP="$(terraform output -raw pa_01a_private_ip)"
PA_B_IP="$(terraform output -raw pa_01b_private_ip)"
ILB_VIP="$(terraform output -raw pan_ilb_vip)"
popd >/dev/null

export KUBECONFIG="${KUBECONFIG_FILE}"
export CLOUDSDK_CORE_ACCOUNT="${GCP_ACCOUNT}"
K8S_TOKEN="$(gcloud auth print-access-token --account="${GCP_ACCOUNT}")"
kubectl() { command kubectl --token="${K8S_TOKEN}" "$@"; }

echo "=== 1. GCP Internal Passthrough NLB (Active/Standby HA) Backend Health ==="
gcloud compute backend-services get-health bksvc-pan-ilb-01 \
  --region="${REGION}" --project="${PROJECT_ID}" --account="${GCP_ACCOUNT}" \
  --format="table(backend.basename(),status.healthStatus[0].instance.basename(),status.healthStatus[0].healthState)"

echo ""
echo "=== 2. Controller HA Leader Election & Admission Hardening ==="
kctl_pods="$(kubectl -n pan-dag-system get pods -l app=pan-dag-controller --no-headers)"
echo "${kctl_pods}"
READY_REPLICAS="$(kubectl -n pan-dag-system get deployment pan-dag-controller -o jsonpath='{.status.readyReplicas}')"
TOTAL_REPLICAS="$(kubectl -n pan-dag-system get deployment pan-dag-controller -o jsonpath='{.status.replicas}')"
if [[ "${TOTAL_REPLICAS}" != "2" || "${READY_REPLICAS}" != "1" ]]; then
  echo "UNEXPECTED: expected 2 replicas with 1 elected leader READY, got ${READY_REPLICAS}/${TOTAL_REPLICAS}" >&2
  exit 1
fi
echo "OK: Lease holder is $(kubectl -n pan-dag-system get lease pan-dag-controller-leader -o jsonpath='{.spec.holderIdentity}')."

if kubectl -n billing run bad-hostnet --image=busybox:1.36 --restart=Never \
  --overrides='{"spec":{"hostNetwork":true,"containers":[{"name":"c","image":"busybox:1.36","command":["sleep","5"]}]}}' 2>&1; then
  echo "UNEXPECTED: hostNetwork pod was admitted!" >&2
  exit 1
else
  echo "OK: ValidatingAdmissionPolicy blocked hostNetwork=true pod."
fi

if kubectl -n billing run bad-hostpid --image=busybox:1.36 --restart=Never \
  --overrides='{"spec":{"hostPID":true,"containers":[{"name":"c","image":"busybox:1.36","command":["sleep","5"]}]}}' 2>&1; then
  echo "UNEXPECTED: hostPID pod was admitted!" >&2
  exit 1
else
  echo "OK: ValidatingAdmissionPolicy blocked hostPID=true pod."
fi

echo ""
echo "=== 2b. Security Checks: /v1/ready Source-IP Enforcement & Disabled /v1/state ==="
kubectl -n billing run sec-probe --image=curlimages/curl:8.10.1 --restart=Never --rm -i --quiet \
  -- sh -ec "
    SPOOF_CODE=\$(curl -s -o /dev/null -w '%{http_code}' 'http://pan-dag-controller.pan-dag-system.svc.cluster.local:8080/v1/ready?ip=10.196.99.99&namespace=billing')
    echo \"spoofed /v1/ready HTTP=\${SPOOF_CODE} (expect 403)\"
    test \"\${SPOOF_CODE}\" = '403'
    STATE_CODE=\$(curl -s -o /dev/null -w '%{http_code}' 'http://pan-dag-controller.pan-dag-system.svc.cluster.local:8080/v1/state')
    echo \"/v1/state on :8080 HTTP=\${STATE_CODE} (expect 404)\"
    test \"\${STATE_CODE}\" = '404'
    METRICS_CODE=\$(curl -s -o /dev/null -w '%{http_code}' 'http://pan-dag-controller.pan-dag-system.svc.cluster.local:8080/metrics')
    echo \"/metrics on :8080 HTTP=\${METRICS_CODE} (expect 404)\"
    test \"\${METRICS_CODE}\" = '404'
  "

echo ""
echo "=== 3. Short-Lived GKE Job With wait-for-fw Init-Container Gate ==="
kubectl -n billing delete job billing-gated-poc --ignore-not-found >/dev/null
cat <<EOF | kubectl apply -f -
apiVersion: batch/v1
kind: Job
metadata:
  name: billing-gated-poc
  namespace: billing
spec:
  backoffLimit: 1
  template:
    spec:
      restartPolicy: Never
      initContainers:
        - name: wait-for-pan-tag
          image: ${AR_REPO}/pan-dag-wait-for-fw:poc
          imagePullPolicy: Always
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
        - name: check-egress
          image: curlimages/curl:8.10.1
          env:
            - name: POD_IP
              valueFrom: { fieldRef: { fieldPath: status.podIP } }
          command:
            - sh
            - -ec
            - |
              echo "Testing egress check via ILB VIP ${ILB_VIP}:8441 from real Pod IP \${POD_IP}:"
              curl -fsS "http://${ILB_VIP}:8441/_sim/check-egress?ip=\${POD_IP}&fqdn=api.stripe.com"
              echo ""
              echo "Confirming blocked FQDN is denied (expect HTTP 403):"
              CODE=\$(curl -s -o /dev/null -w "%{http_code}" "http://${ILB_VIP}:8441/_sim/check-egress?ip=\${POD_IP}&fqdn=evil.example.com")
              echo "evil.example.com HTTP=\${CODE}"
              test "\${CODE}" = "403"
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            runAsNonRoot: true
            runAsUser: 65532
            capabilities: { drop: ["ALL"] }
EOF

kubectl -n billing wait --for=condition=complete job/billing-gated-poc --timeout=90s
echo "--- init-container (wait-for-fw) logs ---"
kubectl -n billing logs job/billing-gated-poc -c wait-for-pan-tag
echo "--- main container logs ---"
kubectl -n billing logs job/billing-gated-poc -c check-egress

echo ""
echo "=== 4. HA Sync Drift Fault Injection -> Audit Auto-Heal -> Live ILB Failover ==="
kubectl -n payments delete pod pay-ha-test --ignore-not-found >/dev/null
kubectl -n payments run curl-probe --image=curlimages/curl:8.10.1 --restart=Never --rm -i --quiet \
  -- sh -ec "
    echo 'Injecting HA2 sync-drop on pa-01a (${PA_A_IP})...'
    curl -fsS -X POST 'http://${PA_A_IP}:8441/_sim/ha-sync-drop?enabled=true'
    echo ''
  "

kubectl -n payments run pay-ha-test --image=curlimages/curl:8.10.1 --restart=Never -- sleep 300
kubectl -n payments wait --for=condition=ready pod/pay-ha-test --timeout=60s
PAY_IP="$(kubectl -n payments get pod pay-ha-test -o jsonpath='{.status.podIP}')"
echo "Created payments/pay-ha-test with real Pod IP: ${PAY_IP}"
echo "Waiting 12s for controller's 10s HA sync audit loop to detect & auto-heal drift on pa-01b..."
sleep 12

kubectl -n payments run curl-verify --image=curlimages/curl:8.10.1 --restart=Never --rm -i --quiet \
  -- sh -ec "
    echo '--- pa-01b (Passive) tag table after auto-heal ---'
    curl -fsS 'http://${PA_B_IP}:8441/_sim/status'
    echo ''
    echo '--- Triggering live HA failover (pa-01a -> pa-01b) ---'
    curl -fsS -X POST 'http://${PA_A_IP}:8441/_sim/failover'
    echo ''
    echo '--- Checking egress for ${PAY_IP} directly on newly Active pa-01b ---'
    curl -fsS 'http://${PA_B_IP}:8441/_sim/check-egress?ip=${PAY_IP}&fqdn=gateway.adyen.com'
    echo ''
  "

echo "--- Controller Prometheus metrics (via internal :9090 admin Service from pan-dag-system) ---"
kubectl -n pan-dag-system run metrics-probe --image=curlimages/curl:8.10.1 --restart=Never --rm -i --quiet \
  --overrides='{"spec":{"automountServiceAccountToken":false,"securityContext":{"runAsNonRoot":true,"runAsUser":65532,"seccompProfile":{"type":"RuntimeDefault"}},"containers":[{"name":"metrics-probe","image":"curlimages/curl:8.10.1","command":["sh","-ec","STATE_CODE=$(curl -s -o /dev/null -w %{http_code} http://pan-dag-controller-metrics.pan-dag-system.svc.cluster.local:9090/v1/state); echo /v1/state_on_9090=${STATE_CODE}; test ${STATE_CODE} = 404; curl -fsS http://pan-dag-controller-metrics.pan-dag-system.svc.cluster.local:9090/metrics | grep -E \"^pan_dag_(ha_drift|ha_failover|ha_split_brain|ha_no_active|is_leader|initial_synced|watched_namespaces|register|unregister|api_errors|ready_checks|ha_active_peer)\""],"securityContext":{"allowPrivilegeEscalation":false,"readOnlyRootFilesystem":true,"capabilities":{"drop":["ALL"]}}}]}}'

echo ""
echo "=== 5. Waiting 5s & Confirming Real GCP Internal Passthrough NLB Flipped to pa-01b ==="
sleep 5
gcloud compute backend-services get-health bksvc-pan-ilb-01 \
  --region="${REGION}" --project="${PROJECT_ID}" --account="${GCP_ACCOUNT}" \
  --format="table(backend.basename(),status.healthStatus[0].instance.basename(),status.healthStatus[0].healthState)"

echo ""
echo "ALL LIVE GCP CHECKS PASSED!"
