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

# Test 1 — 500-Pod Performance & Scale Test against a live PAN-OS VM-Series firewall.
# Scales a real GKE Deployment (gke.gcr.io/pause) 0 -> REPLICAS -> 0 in a labeled namespace
# and measures Kubernetes Pod IP assignment, controller metrics, PAN-OS registered-ip sync,
# PAN-OS Dynamic Address Group member-list convergence, and firewall CPU/memory utilization.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TF_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

KUBECONFIG_FILE="${KUBECONFIG_FILE:-${KUBECONFIG:-${TF_DIR}/.kubeconfig-byol-lab}}"
GCP_ACCOUNT="${GCP_ACCOUNT:-}"
PAN_API_URL="${PAN_API_URL:-https://127.0.0.1:8443}"
PAN_API_KEY="${PAN_API_KEY:-}"
PAN_API_KEY_FILE="${PAN_API_KEY_FILE:-}"
CLUSTER_NAME="${CLUSTER_NAME:-gke-byol-lab}"
NAMESPACE="${NAMESPACE:-scale-test}"
DAG_NAME="${DAG_NAME:-dag-scale}"
DEPLOY_NAME="${DEPLOY_NAME:-perf-500}"
REPLICAS="${REPLICAS:-500}"
PAUSE_IMAGE="${PAUSE_IMAGE:-gke.gcr.io/pause:3.8}"
TIMEOUT_SECONDS="${TIMEOUT_SECONDS:-300}"
METRICS_LOCAL_PORT="${METRICS_LOCAL_PORT:-19091}"
KEEP_DEPLOYMENT="${KEEP_DEPLOYMENT:-false}"

EXPECTED_TAG="k8s.cl_${CLUSTER_NAME}.ns_${NAMESPACE}"

if [[ -z "${PAN_API_KEY}" && -n "${PAN_API_KEY_FILE}" ]]; then
  PAN_API_KEY="$(tr -d '\r\n' < "${PAN_API_KEY_FILE}")"
fi
if [[ -z "${PAN_API_KEY}" ]]; then
  echo "ERROR: Set PAN_API_KEY or PAN_API_KEY_FILE before running." >&2
  exit 1
fi
if [[ ! -f "${KUBECONFIG_FILE}" ]]; then
  echo "ERROR: Kubeconfig not found at ${KUBECONFIG_FILE}." >&2
  exit 1
fi

export KUBECONFIG="${KUBECONFIG_FILE}"
kctl() {
  if [[ -n "${GCP_ACCOUNT}" ]]; then
    local tok
    tok="$(gcloud auth print-access-token --account="${GCP_ACCOUNT}")"
    kubectl --token="${tok}" "$@"
  else
    kubectl "$@"
  fi
}

pan_op() {
  local cmd="$1"
  curl -skS --max-time 30 -X POST "${PAN_API_URL}/api/" \
    -H "X-PAN-KEY: ${PAN_API_KEY}" \
    --data-urlencode "type=op" \
    --data-urlencode "cmd=${cmd}"
}

pan_counts() {
  # Prints: "<registered_ip_count_for_tag> <dag_member_count>"
  local reg_xml dag_xml
  reg_xml="$(pan_op "<show><object><registered-ip><all></all></registered-ip></object></show>")"
  dag_xml="$(pan_op "<show><object><dynamic-address-group><all></all></dynamic-address-group></object></show>")"
  python3 - "${EXPECTED_TAG}" "${DAG_NAME}" "${reg_xml}" "${dag_xml}" <<'PY'
import sys, xml.etree.ElementTree as ET
tag, dag_name, reg_xml, dag_xml = sys.argv[1:5]
reg_count = 0
try:
    r = ET.fromstring(reg_xml)
    for entry in r.findall(".//result/entry"):
        members = [ (m.text or "").strip() for m in entry.findall("./tag/member") ]
        if tag in members:
            reg_count += 1
except Exception:
    reg_count = -1
dag_count = 0
try:
    d = ET.fromstring(dag_xml)
    for entry in d.findall(".//dyn-addr-grp/entry"):
        gn = entry.findtext("group-name", "").strip()
        if gn == dag_name:
            dag_count = len(entry.findall("./member-list/entry"))
            break
except Exception:
    dag_count = -1
print(f"{reg_count} {dag_count}")
PY
}

pan_resources() {
  local label="$1"
  local xml
  xml="$(pan_op "<show><system><resources></resources></system></show>")"
  echo "--- PAN-OS mgmt resources (${label}) ---"
  python3 - "${xml}" <<'PY'
import sys, xml.etree.ElementTree as ET
r = ET.fromstring(sys.argv[1])
txt = (r.findtext(".//result") or "").strip()
for line in txt.splitlines()[:6]:
    print(" ", line)
PY
}

k8s_pod_counts() {
  # Prints: "<total> <with_ip> <running>"
  local json
  json="$(kctl -n "${NAMESPACE}" get pods -l "app=${DEPLOY_NAME}" -o json)"
  python3 -c '
import json, sys
items = json.load(sys.stdin).get("items", [])
total = len(items)
with_ip = sum(1 for p in items if p.get("status", {}).get("podIP") and not p.get("metadata", {}).get("deletionTimestamp"))
running = sum(1 for p in items if p.get("status", {}).get("phase") == "Running" and p.get("status", {}).get("podIP") and not p.get("metadata", {}).get("deletionTimestamp"))
print(f"{total} {with_ip} {running}")
' <<<"${json}"
}

controller_metrics() {
  local label="$1"
  local pf_pid=""
  local args=( -n pan-dag-system port-forward svc/pan-dag-controller-metrics "${METRICS_LOCAL_PORT}:9090" )
  if [[ -n "${GCP_ACCOUNT}" ]]; then
    local tok
    tok="$(gcloud auth print-access-token --account="${GCP_ACCOUNT}")"
    kubectl --token="${tok}" "${args[@]}" >/dev/null 2>&1 &
  else
    kubectl "${args[@]}" >/dev/null 2>&1 &
  fi
  pf_pid=$!
  sleep 2
  echo "--- Controller metrics (${label}) ---"
  curl -sf --max-time 5 "http://127.0.0.1:${METRICS_LOCAL_PORT}/metrics" \
    | grep -E '^pan_dag_(desired_pods|register_total|unregister_total|ip_reuse_evictions_total|api_errors_total|delta_retries_total|last_sync_duration_milliseconds|reconcile_runs_total|watched_namespaces|is_leader)' \
    || echo "  (metrics scrape failed)"
  kill "${pf_pid}" 2>/dev/null || true
  wait "${pf_pid}" 2>/dev/null || true
}

now_ms() {
  date +%s%3N
}

fmt_sec() {
  python3 -c "print(f'{($1)/1000.0:.2f}s')"
}

echo "========================================================================"
echo " TEST 1: ${REPLICAS}-Pod Performance Test (tag: ${EXPECTED_TAG}, DAG: ${DAG_NAME})"
echo "========================================================================"

# Ensure labeled namespace exists and clean any leftover scale deployment.
kctl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kctl apply -f - >/dev/null
kctl label namespace "${NAMESPACE}" pan-dag-egress=enabled --overwrite >/dev/null
kctl -n "${NAMESPACE}" delete deployment "${DEPLOY_NAME}" --ignore-not-found >/dev/null

echo "==> Capturing baseline..."
kctl get nodes -o wide
pan_resources "baseline"
read -r base_reg base_dag <<<"$(pan_counts)"
echo "Baseline PAN-OS counts: registered-ip=${base_reg}  dag=${base_dag}"
controller_metrics "baseline"

echo ""
echo "==> Deploying ${DEPLOY_NAME} with replicas=${REPLICAS} (${PAUSE_IMAGE})..."
T0="$(now_ms)"
cat <<EOF | kctl apply -f - >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ${DEPLOY_NAME}
  namespace: ${NAMESPACE}
spec:
  replicas: ${REPLICAS}
  selector:
    matchLabels:
      app: ${DEPLOY_NAME}
  template:
    metadata:
      labels:
        app: ${DEPLOY_NAME}
    spec:
      automountServiceAccountToken: false
      terminationGracePeriodSeconds: 1
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: pause
          image: ${PAUSE_IMAGE}
          resources:
            requests:
              cpu: 1m
              memory: 4Mi
            limits:
              cpu: 10m
              memory: 16Mi
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
EOF

t_ips_ms=""
t_run_ms=""
t_reg_ms=""
t_dag_ms=""
deadline=$(( $(date +%s) + TIMEOUT_SECONDS ))

printf "%-8s %-10s %-10s %-10s %-12s %-12s\n" "ELAPSED" "K8S_TOTAL" "K8S_IP" "K8S_RUN" "PAN_REG_IP" "PAN_DAG_MEM"
while true; do
  now="$(now_ms)"
  elapsed=$(( now - T0 ))
  read -r k_tot k_ip k_run <<<"$(k8s_pod_counts)"
  read -r p_reg p_dag <<<"$(pan_counts)"
  printf "%-8s %-10s %-10s %-10s %-12s %-12s\n" "$(fmt_sec "${elapsed}")" "${k_tot}" "${k_ip}" "${k_run}" "${p_reg}" "${p_dag}"

  if [[ -z "${t_ips_ms}" && "${k_ip}" -ge "${REPLICAS}" ]]; then t_ips_ms="${elapsed}"; fi
  if [[ -z "${t_run_ms}" && "${k_run}" -ge "${REPLICAS}" ]]; then t_run_ms="${elapsed}"; fi
  if [[ -z "${t_reg_ms}" && "${p_reg}" -ge "${REPLICAS}" ]]; then t_reg_ms="${elapsed}"; fi
  if [[ -z "${t_dag_ms}" && "${p_dag}" -ge "${REPLICAS}" ]]; then t_dag_ms="${elapsed}"; fi

  if [[ "${k_ip}" -ge "${REPLICAS}" && "${p_reg}" -ge "${REPLICAS}" && "${p_dag}" -ge "${REPLICAS}" ]]; then
    break
  fi
  if [[ "$(date +%s)" -ge "${deadline}" ]]; then
    echo "WARNING: Timed out after ${TIMEOUT_SECONDS}s waiting for full ${REPLICAS}-Pod convergence." >&2
    break
  fi
  sleep 2
done

echo ""
echo "==> Peak load snapshot (at ${REPLICAS} Pods)..."
pan_resources "peak-${REPLICAS}-pods"
controller_metrics "peak-${REPLICAS}-pods"
kctl -n pan-dag-system top pods 2>/dev/null || true

t_down_k8s_ms=""
t_down_reg_ms=""
t_down_dag_ms=""

if [[ "${KEEP_DEPLOYMENT}" != "true" ]]; then
  echo ""
  echo "==> Scaling ${DEPLOY_NAME} down ${REPLICAS} -> 0..."
  TD0="$(now_ms)"
  kctl -n "${NAMESPACE}" scale deployment "${DEPLOY_NAME}" --replicas=0 >/dev/null
  deadline=$(( $(date +%s) + TIMEOUT_SECONDS ))

  printf "%-8s %-10s %-10s %-12s %-12s\n" "ELAPSED" "K8S_TOTAL" "K8S_IP" "PAN_REG_IP" "PAN_DAG_MEM"
  while true; do
    now="$(now_ms)"
    elapsed=$(( now - TD0 ))
    read -r k_tot k_ip _ <<<"$(k8s_pod_counts)"
    read -r p_reg p_dag <<<"$(pan_counts)"
    printf "%-8s %-10s %-10s %-12s %-12s\n" "$(fmt_sec "${elapsed}")" "${k_tot}" "${k_ip}" "${p_reg}" "${p_dag}"

    if [[ -z "${t_down_k8s_ms}" && "${k_tot}" -eq 0 ]]; then t_down_k8s_ms="${elapsed}"; fi
    if [[ -z "${t_down_reg_ms}" && "${p_reg}" -eq 0 ]]; then t_down_reg_ms="${elapsed}"; fi
    if [[ -z "${t_down_dag_ms}" && "${p_dag}" -eq 0 ]]; then t_down_dag_ms="${elapsed}"; fi

    if [[ "${k_tot}" -eq 0 && "${p_reg}" -eq 0 && "${p_dag}" -eq 0 ]]; then
      break
    fi
    if [[ "$(date +%s)" -ge "${deadline}" ]]; then
      echo "WARNING: Timed out waiting for scale-down to 0." >&2
      break
    fi
    sleep 2
  done

  kctl -n "${NAMESPACE}" delete deployment "${DEPLOY_NAME}" --ignore-not-found >/dev/null
  echo ""
  pan_resources "post-scale-down"
  controller_metrics "post-scale-down"
fi

show_ms() {
  if [[ -n "${1:-}" ]]; then
    fmt_sec "$1"
  else
    echo "NOT_REACHED"
  fi
}

echo ""
echo "========================================================================"
echo " SUMMARY (${REPLICAS} Pods)"
echo "========================================================================"
echo " Scale-up  K8s all PodIPs assigned : $(show_ms "${t_ips_ms}")"
echo " Scale-up  K8s all Pods Running    : $(show_ms "${t_run_ms}")"
echo " Scale-up  PAN-OS registered-ip    : $(show_ms "${t_reg_ms}")"
echo " Scale-up  PAN-OS DAG member-list  : $(show_ms "${t_dag_ms}")"
if [[ -n "${t_ips_ms}" && -n "${t_dag_ms}" ]]; then
  echo " Scale-up  IP-to-DAG sync lag      : $(fmt_sec "$(( t_dag_ms - t_ips_ms ))")"
fi
if [[ "${KEEP_DEPLOYMENT}" != "true" ]]; then
  echo " Scale-dn  K8s all Pods gone       : $(show_ms "${t_down_k8s_ms}")"
  echo " Scale-dn  PAN-OS registered-ip=0  : $(show_ms "${t_down_reg_ms}")"
  echo " Scale-dn  PAN-OS DAG members=0    : $(show_ms "${t_down_dag_ms}")"
fi
