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

# Configures a 3-NIC standalone PAN-OS 11.1 BYOL VM-Series instance over the XML API for
# live GKE end-to-end testing:
#   - Generates & imports a throwaway lab CA + server cert (SAN: IP:10.200.2.5, IP:10.200.0.5)
#     and binds it via ssl-tls-service-profile so --mode=k8s can enforce TLS 1.2+ (--tls-ca-file).
#   - Configures ethernet1/1 (untrust, 10.200.1.5/28) and ethernet1/2 (trust, 10.200.2.5/24)
#     with an HTTPS-only Interface Management Profile restricted to trust + GKE Pod CIDRs.
#   - Configures Virtual Router default static routes and static source NAT (trust -> untrust).
#   - Configures Dynamic Address Groups (dag-app1, dag-scale), Custom URL Category
#     (custom-allow-app1), and fail-closed Security Policy rules (reset-both default deny).
#
# All certificates/keys are written strictly outside the repository (CERT_DIR).
set -euo pipefail

PAN_API_URL="${PAN_API_URL:-https://127.0.0.1:8443}"
PAN_API_KEY="${PAN_API_KEY:-}"
PAN_API_KEY_FILE="${PAN_API_KEY_FILE:-}"
CLUSTER_NAME="${CLUSTER_NAME:-gke-byol-lab}"
CERT_DIR="${CERT_DIR:-${HOME}/.pan-byol-lab-certs}"
SKIP_TLS_CERT="${SKIP_TLS_CERT:-false}"
ALLOWLIST_DOMAINS="${ALLOWLIST_DOMAINS:-example.com,*.example.com,www.example.com}"

TRUST_CIDR="10.200.2.0/24"
PODS_CIDR="10.204.0.0/18"
SVCS_CIDR="10.204.64.0/22"
UNTRUST_IP="10.200.1.5/28"
UNTRUST_GW="10.200.1.1"
TRUST_IP="10.200.2.5/24"
TRUST_GW="10.200.2.1"

if [[ -z "${PAN_API_KEY}" && -n "${PAN_API_KEY_FILE}" ]]; then
  PAN_API_KEY="$(tr -d '\r\n' < "${PAN_API_KEY_FILE}")"
fi
if [[ -z "${PAN_API_KEY}" ]]; then
  echo "ERROR: Set PAN_API_KEY or PAN_API_KEY_FILE before running." >&2
  exit 1
fi

api_set() {
  local xpath="$1"
  local element="$2"
  local resp
  resp="$(curl -skS --max-time 30 -X POST "${PAN_API_URL}/api/" \
    -H "X-PAN-KEY: ${PAN_API_KEY}" \
    --data-urlencode "type=config" \
    --data-urlencode "action=set" \
    --data-urlencode "xpath=${xpath}" \
    --data-urlencode "element=${element}")"
  if ! grep -q 'status="success"' <<<"${resp}"; then
    echo "ERROR: XML-API set failed for ${xpath}: ${resp}" >&2
    exit 1
  fi
}

api_import() {
  local query="$1"
  local file_path="$2"
  shift 2
  local resp
  resp="$(curl -skS --max-time 30 -X POST "${PAN_API_URL}/api/?${query}" \
    -H "X-PAN-KEY: ${PAN_API_KEY}" \
    -F "file=@${file_path}" "$@")"
  if ! grep -q 'status="success"' <<<"${resp}"; then
    echo "ERROR: XML-API import failed (${query}): ${resp}" >&2
    exit 1
  fi
}

commit_and_wait() {
  echo "==> Enqueuing PAN-OS commit..."
  local cxml job_id jxml
  cxml="$(curl -skS --max-time 30 -X POST "${PAN_API_URL}/api/" \
    -H "X-PAN-KEY: ${PAN_API_KEY}" \
    --data-urlencode "type=commit" \
    --data-urlencode "cmd=<commit></commit>")"
  if grep -q "no changes to commit" <<<"${cxml}"; then
    echo "    No pending changes to commit."
    return 0
  fi
  job_id="$(python3 -c 'import sys, xml.etree.ElementTree as ET; r=ET.fromstring(sys.argv[1]); e=r.find(".//job"); print(e.text.strip() if e is not None and e.text else "")' "${cxml}")"
  if [[ -z "${job_id}" ]]; then
    echo "ERROR: Could not parse commit job ID: ${cxml}" >&2
    exit 1
  fi
  echo "    Waiting for commit job ${job_id}..."
  for _ in $(seq 1 60); do
    # Tolerate a brief TLS reload if ssl-tls-service-profile was updated during this commit.
    jxml="$(curl -sk --max-time 15 -X POST "${PAN_API_URL}/api/" \
      -H "X-PAN-KEY: ${PAN_API_KEY}" \
      --data-urlencode "type=op" \
      --data-urlencode "cmd=<show><jobs><id>${job_id}</id></jobs></show>" 2>/dev/null || true)"
    if grep -q '<status>FIN</status>' <<<"${jxml}"; then
      if grep -q '<result>OK</result>' <<<"${jxml}"; then
        echo "    Commit job ${job_id} completed: OK"
        return 0
      fi
      echo "ERROR: Commit job ${job_id} failed: ${jxml}" >&2
      exit 1
    fi
    sleep 3
  done
  echo "ERROR: Timed out waiting for commit job ${job_id}." >&2
  exit 1
}

if [[ "${SKIP_TLS_CERT}" != "true" ]]; then
  echo "==> Generating throwaway lab CA + PAN-OS management TLS cert in ${CERT_DIR}..."
  umask 077
  mkdir -p "${CERT_DIR}"
  chmod 700 "${CERT_DIR}"

  # PAN-OS private-key import caps passphrase at 31 chars (12 random bytes = 24 hex chars).
  KEY_PASS="$(openssl rand -hex 12)"

  openssl req -x509 -newkey rsa:2048 -nodes -days 30 \
    -keyout "${CERT_DIR}/ca.key" \
    -out "${CERT_DIR}/ca.crt" \
    -subj "/CN=pan-byol-lab-ca" \
    -addext "basicConstraints=critical,CA:TRUE" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" 2>/dev/null

  cat > "${CERT_DIR}/server.ext" <<'EOF'
basicConstraints=CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=IP:10.200.2.5,IP:10.200.0.5,IP:127.0.0.1,DNS:pan-byol-01
EOF

  openssl req -newkey rsa:2048 -nodes \
    -keyout "${CERT_DIR}/server.key" \
    -out "${CERT_DIR}/server.csr" \
    -subj "/CN=pan-byol-01" 2>/dev/null

  openssl x509 -req -in "${CERT_DIR}/server.csr" \
    -CA "${CERT_DIR}/ca.crt" -CAkey "${CERT_DIR}/ca.key" -CAcreateserial \
    -out "${CERT_DIR}/server.crt" -days 30 -sha256 \
    -extfile "${CERT_DIR}/server.ext" 2>/dev/null

  # Encrypt private key with throwaway passphrase for PAN-OS XML-API import compatibility.
  openssl pkey -in "${CERT_DIR}/server.key" -aes256 -passout "pass:${KEY_PASS}" \
    -out "${CERT_DIR}/server-enc.key" 2>/dev/null

  echo "==> Importing lab CA and server cert/key into PAN-OS..."
  api_import "type=import&category=certificate&certificate-name=pan-byol-lab-ca&format=pem" "${CERT_DIR}/ca.crt"
  api_import "type=import&category=certificate&certificate-name=pan-byol-mgmt-cert&format=pem" "${CERT_DIR}/server.crt"
  api_import "type=import&category=private-key&certificate-name=pan-byol-mgmt-cert&format=pem" "${CERT_DIR}/server-enc.key" -F "passphrase=${KEY_PASS}"
  rm -f "${CERT_DIR}/server-enc.key" "${CERT_DIR}/server.csr" "${CERT_DIR}/server.ext"
  unset KEY_PASS

  api_set "/config/shared/ssl-tls-service-profile/entry[@name='lab-mgmt-tls']" \
    "<certificate>pan-byol-mgmt-cert</certificate><protocol-settings><min-version>tls1-2</min-version></protocol-settings>"
  api_set "/config/devices/entry[@name='localhost.localdomain']/deviceconfig/system" \
    "<ssl-tls-service-profile>lab-mgmt-tls</ssl-tls-service-profile>"
fi

echo "==> Configuring interface management profile (HTTPS + ping from trust/Pod CIDRs only)..."
api_set "/config/devices/entry[@name='localhost.localdomain']/network/profiles/interface-management-profile/entry[@name='mgmt-xmlapi-only']" \
  "<https>yes</https><ping>yes</ping><permitted-ip><entry name=\"${TRUST_CIDR}\"/><entry name=\"${PODS_CIDR}\"/></permitted-ip>"

echo "==> Configuring ethernet1/1 (untrust: ${UNTRUST_IP}) and ethernet1/2 (trust: ${TRUST_IP})..."
api_set "/config/devices/entry[@name='localhost.localdomain']/network/interface/ethernet/entry[@name='ethernet1/1']/layer3" \
  "<ip><entry name=\"${UNTRUST_IP}\"/></ip><mtu>1460</mtu>"
api_set "/config/devices/entry[@name='localhost.localdomain']/network/interface/ethernet/entry[@name='ethernet1/2']/layer3" \
  "<ip><entry name=\"${TRUST_IP}\"/></ip><interface-management-profile>mgmt-xmlapi-only</interface-management-profile><mtu>1460</mtu>"

api_set "/config/devices/entry[@name='localhost.localdomain']/vsys/entry[@name='vsys1']/import/network/interface" \
  "<member>ethernet1/1</member><member>ethernet1/2</member>"

echo "==> Configuring zones (untrust, trust) and Virtual Router default static routes..."
api_set "/config/devices/entry[@name='localhost.localdomain']/vsys/entry[@name='vsys1']/zone/entry[@name='untrust']/network/layer3" \
  "<member>ethernet1/1</member>"
api_set "/config/devices/entry[@name='localhost.localdomain']/vsys/entry[@name='vsys1']/zone/entry[@name='trust']/network/layer3" \
  "<member>ethernet1/2</member>"

api_set "/config/devices/entry[@name='localhost.localdomain']/network/virtual-router/entry[@name='default']/interface" \
  "<member>ethernet1/1</member><member>ethernet1/2</member>"

VR_RT="/config/devices/entry[@name='localhost.localdomain']/network/virtual-router/entry[@name='default']/routing-table/ip/static-route"
api_set "${VR_RT}/entry[@name='default-egress']" \
  "<destination>0.0.0.0/0</destination><interface>ethernet1/1</interface><nexthop><ip-address>${UNTRUST_GW}</ip-address></nexthop><metric>10</metric>"
api_set "${VR_RT}/entry[@name='gke-pods-return']" \
  "<destination>${PODS_CIDR}</destination><interface>ethernet1/2</interface><nexthop><ip-address>${TRUST_GW}</ip-address></nexthop><metric>10</metric>"
api_set "${VR_RT}/entry[@name='gke-services-return']" \
  "<destination>${SVCS_CIDR}</destination><interface>ethernet1/2</interface><nexthop><ip-address>${TRUST_GW}</ip-address></nexthop><metric>10</metric>"

echo "==> Configuring static outbound Source NAT (trust -> untrust via ethernet1/1)..."
api_set "/config/devices/entry[@name='localhost.localdomain']/vsys/entry[@name='vsys1']/rulebase/nat/rules/entry[@name='snat-trust-to-untrust']" \
  "<from><member>trust</member></from><to><member>untrust</member></to><source><member>${TRUST_CIDR}</member><member>${PODS_CIDR}</member></source><destination><member>any</member></destination><service>any</service><source-translation><dynamic-ip-and-port><interface-address><interface>ethernet1/1</interface><ip>${UNTRUST_IP}</ip></interface-address></dynamic-ip-and-port></source-translation>"

echo "==> Configuring Dynamic Address Groups for cluster=${CLUSTER_NAME} (dag-app1, dag-scale)..."
VSYS="/config/devices/entry[@name='localhost.localdomain']/vsys/entry[@name='vsys1']"
api_set "${VSYS}/address-group/entry[@name='dag-app1']" \
  "<dynamic><filter>'k8s.cl_${CLUSTER_NAME}.ns_app1'</filter></dynamic>"
api_set "${VSYS}/address-group/entry[@name='dag-scale']" \
  "<dynamic><filter>'k8s.cl_${CLUSTER_NAME}.ns_scale-test'</filter></dynamic>"

echo "==> Configuring Custom URL Category custom-allow-app1 (${ALLOWLIST_DOMAINS})..."
URL_MEMBERS=""
IFS=',' read -r -a DOM_ARR <<<"${ALLOWLIST_DOMAINS}"
for d in "${DOM_ARR[@]}"; do
  d="$(echo "${d}" | tr -d '[:space:]')"
  [[ -n "${d}" ]] && URL_MEMBERS+="<member>${d}</member>"
done
api_set "${VSYS}/profiles/custom-url-category/entry[@name='custom-allow-app1']" \
  "<type>URL List</type><list>${URL_MEMBERS}</list>"

echo "==> Configuring Security Policy rules (allow-gke-nodes-infra, allow-app1-https, deny-scale-dag, deny-pods-default)..."
SEC="${VSYS}/rulebase/security/rules"
api_set "${SEC}/entry[@name='allow-gke-nodes-infra']" \
  "<from><member>trust</member></from><to><member>untrust</member></to><source><member>${TRUST_CIDR}</member></source><destination><member>any</member></destination><application><member>any</member></application><service><member>any</member></service><action>allow</action>"
api_set "${SEC}/entry[@name='allow-app1-https']" \
  "<from><member>trust</member></from><to><member>untrust</member></to><source><member>dag-app1</member></source><destination><member>any</member></destination><application><member>any</member></application><service><member>service-https</member></service><category><member>custom-allow-app1</member></category><action>allow</action>"
# Referencing dag-scale ensures PAN-OS actively populates its member-list during the 500-Pod scale test.
api_set "${SEC}/entry[@name='deny-scale-dag']" \
  "<from><member>trust</member></from><to><member>untrust</member></to><source><member>dag-scale</member></source><destination><member>any</member></destination><application><member>any</member></application><service><member>any</member></service><action>reset-both</action>"
api_set "${SEC}/entry[@name='deny-pods-default']" \
  "<from><member>trust</member></from><to><member>untrust</member></to><source><member>${PODS_CIDR}</member></source><destination><member>any</member></destination><application><member>any</member></application><service><member>any</member></service><action>reset-both</action>"

commit_and_wait

echo ""
echo "==> PAN-OS 11.1 lab configuration complete."
if [[ "${SKIP_TLS_CERT}" != "true" ]]; then
  echo "    Lab CA bundle: ${CERT_DIR}/ca.crt (load into ConfigMap panos-ca-bundle for --tls-ca-file)"
fi
echo "    XML-API on trust NIC: https://10.200.2.5/api/ (permitted: ${TRUST_CIDR}, ${PODS_CIDR})"
