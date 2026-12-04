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

# Test 2 — Long-Running 3-Hour Soak Test (allowlisted vs. blocked URL + DAG tag longevity).
# Usage:
#   test-soak-3h.sh start     # Deploy wait-for-fw-gated soak Pod in namespace app1 and verify first probe
#   test-soak-3h.sh status    # Summarize progress, pass/fail counts, latencies, PAN-OS tag & rule hits
#   test-soak-3h.sh collect   # Alias for status (also saves raw logs when LOG_OUT is set)
#   test-soak-3h.sh cleanup   # Delete the soak Pod
set -euo pipefail

ACTION="${1:-status}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TF_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

KUBECONFIG_FILE="${KUBECONFIG_FILE:-${KUBECONFIG:-${TF_DIR}/.kubeconfig-byol-lab}}"
GCP_ACCOUNT="${GCP_ACCOUNT:-}"
AR_REPO="${AR_REPO:-}"
WAIT_IMAGE="${WAIT_IMAGE:-}"
CURL_IMAGE="${CURL_IMAGE:-curlimages/curl:8.10.1}"
NAMESPACE="${NAMESPACE:-app1}"
POD_NAME="${POD_NAME:-soak-3h}"
DAG_NAME="${DAG_NAME:-dag-app1}"
ALLOW_URL="${ALLOW_URL:-https://example.com/}"
DENY_URL="${DENY_URL:-https://www.iana.org/}"
DURATION_SECONDS="${DURATION_SECONDS:-10800}" # 3 hours
INTERVAL_SECONDS="${INTERVAL_SECONDS:-15}"
PAN_API_URL="${PAN_API_URL:-https://127.0.0.1:8443}"
PAN_API_KEY="${PAN_API_KEY:-}"
PAN_API_KEY_FILE="${PAN_API_KEY_FILE:-}"
METRICS_LOCAL_PORT="${METRICS_LOCAL_PORT:-19092}"
LOG_OUT="${LOG_OUT:-}"

if [[ -z "${PAN_API_KEY}" && -n "${PAN_API_KEY_FILE}" && -f "${PAN_API_KEY_FILE}" ]]; then
  PAN_API_KEY="$(tr -d '\r\n' < "${PAN_API_KEY_FILE}")"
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
  curl -skS --max-time 20 -X POST "${PAN_API_URL}/api/" \
    -H "X-PAN-KEY: ${PAN_API_KEY}" \
    --data-urlencode "type=op" \
    --data-urlencode "cmd=${cmd}"
}

cmd_start() {
  if [[ -z "${WAIT_IMAGE}" ]]; then
    if [[ -z "${AR_REPO}" ]]; then
      echo "ERROR: Set WAIT_IMAGE or AR_REPO before running 'start'." >&2
      exit 1
    fi
    WAIT_IMAGE="${AR_REPO}/pan-dag-wait-for-fw:poc"
  fi

  kctl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kctl apply -f - >/dev/null
  kctl label namespace "${NAMESPACE}" pan-dag-egress=enabled --overwrite >/dev/null
  kctl -n "${NAMESPACE}" delete pod "${POD_NAME}" --ignore-not-found >/dev/null

  echo "==> Launching ${NAMESPACE}/${POD_NAME} (duration=${DURATION_SECONDS}s, interval=${INTERVAL_SECONDS}s)"
  echo "    allowlisted URL: ${ALLOW_URL}"
  echo "    denied URL     : ${DENY_URL}"

  cat <<EOF | kctl apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: ${POD_NAME}
  namespace: ${NAMESPACE}
  labels:
    app: ${POD_NAME}
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    runAsUser: 65532
    runAsGroup: 65532
    seccompProfile:
      type: RuntimeDefault
  initContainers:
    - name: wait-for-pan-tag
      image: ${WAIT_IMAGE}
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
        capabilities: { drop: ["ALL"] }
  containers:
    - name: soak
      image: ${CURL_IMAGE}
      env:
        - name: POD_IP
          valueFrom:
            fieldRef:
              fieldPath: status.podIP
        - name: ALLOW_URL
          value: "${ALLOW_URL}"
        - name: DENY_URL
          value: "${DENY_URL}"
        - name: DURATION_SECONDS
          value: "${DURATION_SECONDS}"
        - name: INTERVAL_SECONDS
          value: "${INTERVAL_SECONDS}"
      command:
        - sh
        - -u
        - -c
        - |
          start_epoch=\$(date +%s)
          end_epoch=\$(( start_epoch + DURATION_SECONDS ))
          iter=0
          echo "ts_utc,iter,elapsed_s,pod_ip,allow_rc,allow_http,allow_s,deny_rc,deny_http,deny_s"
          while true; do
            now_epoch=\$(date +%s)
            if [ "\${now_epoch}" -ge "\${end_epoch}" ]; then
              break
            fi
            iter=\$(( iter + 1 ))
            elapsed=\$(( now_epoch - start_epoch ))
            ts=\$(date -u +%Y-%m-%dT%H:%M:%SZ)

            allow_out=\$(curl -sS -o /dev/null --max-time 8 -w '%{http_code},%{time_total}' "\${ALLOW_URL}" 2>/dev/null)
            allow_rc=\$?
            [ -z "\${allow_out}" ] && allow_out="000,0"

            deny_out=\$(curl -sS -o /dev/null --max-time 5 -w '%{http_code},%{time_total}' "\${DENY_URL}" 2>/dev/null)
            deny_rc=\$?
            [ -z "\${deny_out}" ] && deny_out="000,0"

            echo "\${ts},\${iter},\${elapsed},\${POD_IP},\${allow_rc},\${allow_out},\${deny_rc},\${deny_out}"

            next_epoch=\$(( start_epoch + iter * INTERVAL_SECONDS ))
            sleep_for=\$(( next_epoch - \$(date +%s) ))
            if [ "\${sleep_for}" -gt 0 ]; then
              sleep "\${sleep_for}"
            fi
          done
          echo "# SOAK_COMPLETE iterations=\${iter} total_s=\$(( \$(date +%s) - start_epoch ))"
      resources:
        requests: { cpu: 10m, memory: 24Mi }
        limits: { cpu: 100m, memory: 64Mi }
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities: { drop: ["ALL"] }
EOF

  echo "==> Waiting for ${NAMESPACE}/${POD_NAME} container to start..."
  for i in $(seq 1 60); do
    phase="$(kctl -n "${NAMESPACE}" get pod "${POD_NAME}" -o jsonpath='{.status.phase}' 2>/dev/null || true)"
    if [[ "${phase}" == "Running" || "${phase}" == "Succeeded" ]]; then
      break
    fi
    if [[ "${phase}" == "Failed" ]]; then
      echo "ERROR: Pod entered Failed state." >&2
      kctl -n "${NAMESPACE}" describe pod "${POD_NAME}" >&2
      exit 1
    fi
    sleep 2
  done

  echo "--- initContainer (wait-for-pan-tag) ---"
  kctl -n "${NAMESPACE}" logs "${POD_NAME}" -c wait-for-pan-tag || true
  echo "--- waiting for first probe line ---"
  sleep 8
  kctl -n "${NAMESPACE}" logs "${POD_NAME}" -c soak --tail=5 || true
}

cmd_status() {
  local phase pod_ip start_time
  phase="$(kctl -n "${NAMESPACE}" get pod "${POD_NAME}" -o jsonpath='{.status.phase}')"
  pod_ip="$(kctl -n "${NAMESPACE}" get pod "${POD_NAME}" -o jsonpath='{.status.podIP}')"
  start_time="$(kctl -n "${NAMESPACE}" get pod "${POD_NAME}" -o jsonpath='{.status.startTime}')"

  echo "========================================================================"
  echo " TEST 2: Long-Running Soak Report (${NAMESPACE}/${POD_NAME})"
  echo "========================================================================"
  echo " Phase      : ${phase}"
  echo " Pod IP     : ${pod_ip}"
  echo " Start time : ${start_time}"
  echo "--- initContainer (wait-for-pan-tag) ---"
  kctl -n "${NAMESPACE}" logs "${POD_NAME}" -c wait-for-pan-tag || true

  local raw_logs
  raw_logs="$(kctl -n "${NAMESPACE}" logs "${POD_NAME}" -c soak)"
  if [[ -n "${LOG_OUT}" ]]; then
    printf '%s\n' "${raw_logs}" > "${LOG_OUT}"
    echo " Saved raw probe CSV to: ${LOG_OUT}"
  fi

  echo "--- Probe summary ---"
  printf '%s\n' "${raw_logs}" | python3 -c '
import csv, sys
lines = [l for l in sys.stdin.read().splitlines() if l.strip()]
footer = [l for l in lines if l.startswith("#")]
data_lines = [l for l in lines if not l.startswith("#")]
if len(data_lines) <= 1:
    print("  No probe rows recorded yet.")
    sys.exit(0)
rows = list(csv.DictReader(data_lines))
total = len(rows)
allow_ok = [r for r in rows if r["allow_rc"] == "0" and r["allow_http"] == "200"]
allow_fail = [r for r in rows if not (r["allow_rc"] == "0" and r["allow_http"] == "200")]
deny_ok = [r for r in rows if r["deny_http"] == "000" or r["deny_http"] in ("403", "451")]
deny_fail = [r for r in rows if r not in deny_ok]
lats = sorted(float(r["allow_s"]) * 1000.0 for r in allow_ok)
def pct(arr, p):
    if not arr: return 0.0
    idx = min(len(arr)-1, int(round((p/100.0)*(len(arr)-1))))
    return arr[idx]
first_ts, last_ts, last_el = rows[0]["ts_utc"], rows[-1]["ts_utc"], rows[-1]["elapsed_s"]
print(f"  Window          : {first_ts} -> {last_ts} (elapsed {last_el}s)")
print(f"  Total probes    : {total}")
print(f"  Allowlisted URL : {len(allow_ok)}/{total} OK (HTTP 200), {len(allow_fail)} failed")
if lats:
    print(f"  Allow latency   : p50={pct(lats,50):.0f}ms  p95={pct(lats,95):.0f}ms  max={lats[-1]:.0f}ms")
print(f"  Denied URL      : {len(deny_ok)}/{total} blocked, {len(deny_fail)} unexpectedly allowed")
if allow_fail:
    print("  First 10 allowlisted failures:")
    for r in allow_fail[:10]:
        print("    {ts_utc} iter={iter} rc={allow_rc} http={allow_http} t={allow_s}s".format(**r))
if deny_fail:
    print("  First 10 denied-URL leaks:")
    for r in deny_fail[:10]:
        print("    {ts_utc} iter={iter} rc={deny_rc} http={deny_http} t={deny_s}s".format(**r))
for f in footer:
    print(f"  {f}")
'

  echo "--- Controller metrics & TTL refresh logs ---"
  local pf_pid=""
  if [[ -n "${GCP_ACCOUNT}" ]]; then
    local tok
    tok="$(gcloud auth print-access-token --account="${GCP_ACCOUNT}")"
    kubectl --token="${tok}" -n pan-dag-system port-forward svc/pan-dag-controller-metrics "${METRICS_LOCAL_PORT}:9090" >/dev/null 2>&1 &
  else
    kubectl -n pan-dag-system port-forward svc/pan-dag-controller-metrics "${METRICS_LOCAL_PORT}:9090" >/dev/null 2>&1 &
  fi
  pf_pid=$!
  sleep 2
  curl -sf --max-time 5 "http://127.0.0.1:${METRICS_LOCAL_PORT}/metrics" \
    | grep -E '^pan_dag_(desired_pods|register_total|unregister_total|reconcile_runs_total|api_errors_total|delta_retries_total|last_sync_duration_milliseconds)' \
    || echo "  (metrics scrape failed)"
  kill "${pf_pid}" 2>/dev/null || true
  wait "${pf_pid}" 2>/dev/null || true

  echo "Controller ttl_refreshed log entries:"
  kctl -n pan-dag-system logs -l app=pan-dag-controller --tail=500 2>/dev/null | grep 'ttl_refreshed' || echo "  (none yet)"

  if [[ -n "${PAN_API_KEY}" ]]; then
    echo "--- PAN-OS live registered-ip (${pod_ip}) ---"
    pan_op "<show><object><registered-ip><ip>${pod_ip}</ip></registered-ip></object></show>" || true
    echo ""
    echo "--- PAN-OS DAG (${DAG_NAME}) ---"
    pan_op "<show><object><dynamic-address-group><all></all></dynamic-address-group></object></show>" \
      | python3 -c "import sys, xml.etree.ElementTree as ET
r = ET.fromstring(sys.stdin.read())
for e in r.findall('.//dyn-addr-grp/entry'):
    if e.findtext('group-name','').strip() == '${DAG_NAME}':
        ms = [m.attrib.get('name') for m in e.findall('./member-list/entry')]
        print('  members:', ms)" || true
    echo "--- PAN-OS security rule hit counts ---"
    pan_op "<show><rule-hit-count><vsys><vsys-name><entry name='vsys1'><rule-base><entry name='security'><rules><all/></rules></entry></rule-base></entry></vsys-name></vsys></rule-hit-count></show>" \
      | python3 -c 'import sys, xml.etree.ElementTree as ET
r = ET.fromstring(sys.stdin.read())
for e in r.findall(".//rules/entry"):
    name = e.attrib.get("name", "")
    hits = e.findtext("hit-count", "0")
    print(f"  {name:24s} hits={hits}")' || true
  fi
}

cmd_cleanup() {
  kctl -n "${NAMESPACE}" delete pod "${POD_NAME}" --ignore-not-found
}

case "${ACTION}" in
  start)   cmd_start ;;
  status|collect) cmd_status ;;
  cleanup) cmd_cleanup ;;
  *) echo "Usage: $0 {start|status|collect|cleanup}" >&2; exit 1 ;;
esac
