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

# End-to-end GCP deployment script for the PAN-OS K8s DAG PoC.
# Uses an explicit GCP_ACCOUNT and isolated kubeconfig — never alters your default gcloud config or ~/.kube/config.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TF_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
REPO_ROOT="$(cd "${TF_DIR}/../../.." && pwd)"

GCP_ACCOUNT="${GCP_ACCOUNT:-}"
REGION="${REGION:-europe-west1}"
ZONE_A="${ZONE_A:-europe-west1-b}"
ZONE_B="${ZONE_B:-europe-west1-c}"
CLUSTER_NAME="${CLUSTER_NAME:-gke-poc-app-01}"
PROJECT_ID="${PROJECT_ID:-}"
BILLING_ACCOUNT="${BILLING_ACCOUNT:-}"
ORG_ID="${ORG_ID:-}"
FOLDER_ID="${FOLDER_ID:-}"
KUBECONFIG_FILE="${TF_DIR}/.kubeconfig-poc"

# Safety guardrail: require explicit GCP_ACCOUNT to avoid targeting the wrong gcloud profile.
if [[ -z "${GCP_ACCOUNT}" ]]; then
  echo "ERROR: Set GCP_ACCOUNT=<your-account>@example.com before running." >&2
  exit 1
fi

echo "==> Checking OAuth token for ${GCP_ACCOUNT}..."
if ! ACCESS_TOKEN="$(gcloud auth print-access-token --account="${GCP_ACCOUNT}" 2>/dev/null)"; then
  echo "ERROR: Reauthentication required. Run:" >&2
  echo "  gcloud auth login ${GCP_ACCOUNT}" >&2
  exit 1
fi

# 1. Create a new dedicated GCP project unless PROJECT_ID already exists.
if [[ -z "${PROJECT_ID}" ]]; then
  SUFFIX="$(date +%m%d%H%M)"
  PROJECT_ID="pan-dag-poc-${SUFFIX}"
fi

if ! gcloud projects describe "${PROJECT_ID}" --account="${GCP_ACCOUNT}" >/dev/null 2>&1; then
  echo "==> Creating dedicated GCP project: ${PROJECT_ID}"
  CREATE_ARGS=(projects create "${PROJECT_ID}" --name="PAN K8s DAG PoC" --account="${GCP_ACCOUNT}")
  if [[ -n "${FOLDER_ID}" ]]; then
    CREATE_ARGS+=(--folder="${FOLDER_ID}")
  else
    if [[ -z "${ORG_ID}" ]]; then
      ORG_ID="$(gcloud organizations list --account="${GCP_ACCOUNT}" --format="value(ID)" --limit=1)"
    fi
    if [[ -n "${ORG_ID}" ]]; then
      CREATE_ARGS+=(--organization="${ORG_ID}")
    fi
  fi
  gcloud "${CREATE_ARGS[@]}"

  if [[ -z "${BILLING_ACCOUNT}" ]]; then
    BILLING_ACCOUNT="$(gcloud billing accounts list --account="${GCP_ACCOUNT}" --filter="open=true" --format="value(ACCOUNT_ID)" --limit=1)"
  fi
  if [[ -z "${BILLING_ACCOUNT}" ]]; then
    echo "ERROR: No open billing account found for ${GCP_ACCOUNT}. Pass BILLING_ACCOUNT=..." >&2
    exit 1
  fi
  echo "==> Linking billing account ${BILLING_ACCOUNT} -> ${PROJECT_ID}"
  gcloud billing projects link "${PROJECT_ID}" --billing-account="${BILLING_ACCOUNT}" --account="${GCP_ACCOUNT}"
else
  echo "==> Using existing GCP project: ${PROJECT_ID}"
fi

# Persist project_id in terraform.tfvars (gitignored/local) for verify.sh & destroy.sh.
cat >"${TF_DIR}/terraform.tfvars" <<EOF
project_id      = "${PROJECT_ID}"
region          = "${REGION}"
zone_a          = "${ZONE_A}"
zone_b          = "${ZONE_B}"
cluster_name    = "${CLUSTER_NAME}"
operator_member = "user:${GCP_ACCOUNT}"
EOF

# 2. Provision VPC, Cloud NAT, Artifact Registry, Secret Manager, 2 Shielded PAN-sim VMs,
#    Internal Passthrough NLB (Active/Standby HA), and GKE Standard cluster.
echo "==> Running Terraform init & apply in ${TF_DIR}..."
pushd "${TF_DIR}" >/dev/null
ACCESS_TOKEN="$(gcloud auth print-access-token --account="${GCP_ACCOUNT}")"
env -u GOOGLE_APPLICATION_CREDENTIALS GOOGLE_OAUTH_ACCESS_TOKEN="${ACCESS_TOKEN}" terraform init -upgrade=false
env -u GOOGLE_APPLICATION_CREDENTIALS GOOGLE_OAUTH_ACCESS_TOKEN="${ACCESS_TOKEN}" terraform apply -auto-approve
AR_REPO="$(terraform output -raw artifact_registry_repo)"
BUCKET="$(terraform output -raw binary_staging_bucket)"
SECRET_ID="$(terraform output -raw pan_api_key_secret_id)"
PA_A_IP="$(terraform output -raw pa_01a_private_ip)"
PA_B_IP="$(terraform output -raw pa_01b_private_ip)"
popd >/dev/null

# Apply Active/Standby connection tracking policy (NEVER_PERSIST) via gcloud (beta-only in TF provider).
echo "==> Applying NEVER_PERSIST connection-tracking policy on bksvc-pan-ilb-01..."
gcloud compute backend-services update bksvc-pan-ilb-01 \
  --region="${REGION}" \
  --project="${PROJECT_ID}" \
  --account="${GCP_ACCOUNT}" \
  --tracking-mode=PER_CONNECTION \
  --connection-persistence-on-unhealthy-backends=NEVER_PERSIST

# 3. Cross-compile mock-panos static Linux binary and upload to the private GCS bucket.
echo "==> Building static Linux mock-panos binary & uploading to gs://${BUCKET}/mock-panos..."
pushd "${REPO_ROOT}" >/dev/null
mkdir -p bin
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOEXPERIMENT=none GOTOOLCHAIN=local \
  go build -trimpath -ldflags="-s -w" -o bin/mock-panos-linux ./cmd/mock-panos
gcloud storage cp bin/mock-panos-linux "gs://${BUCKET}/mock-panos" \
  --account="${GCP_ACCOUNT}" --project="${PROJECT_ID}"

# 4. Build and push controller & wait-for-fw distroless images to Artifact Registry.
echo "==> Building and pushing container images to ${AR_REPO}..."
ACCESS_TOKEN="$(gcloud auth print-access-token --account="${GCP_ACCOUNT}")"
printf '%s' "${ACCESS_TOKEN}" | docker login -u oauth2accesstoken --password-stdin "https://${REGION}-docker.pkg.dev"
docker build --target controller   -t "${AR_REPO}/pan-dag-controller:poc" .
docker build --target wait-for-fw -t "${AR_REPO}/pan-dag-wait-for-fw:poc" .
docker push "${AR_REPO}/pan-dag-controller:poc"
docker push "${AR_REPO}/pan-dag-wait-for-fw:poc"
popd >/dev/null

# 5. Fetch isolated kubeconfig (never modifies ~/.kube/config) and deploy K8s manifests.
echo "==> Fetching GKE credentials into ${KUBECONFIG_FILE}..."
KUBECONFIG="${KUBECONFIG_FILE}" CLOUDSDK_CORE_ACCOUNT="${GCP_ACCOUNT}" \
  gcloud container clusters get-credentials "${CLUSTER_NAME}" \
  --zone="${ZONE_A}" --project="${PROJECT_ID}" --account="${GCP_ACCOUNT}"

export KUBECONFIG="${KUBECONFIG_FILE}"
export CLOUDSDK_CORE_ACCOUNT="${GCP_ACCOUNT}"
K8S_TOKEN="$(gcloud auth print-access-token --account="${GCP_ACCOUNT}")"
kctl() { kubectl --token="${K8S_TOKEN}" "$@"; }

echo "==> Applying RBAC, ValidatingAdmissionPolicy, Secret, and workload namespaces..."
kctl apply -f "${REPO_ROOT}/deploy/k8s/00-namespace-rbac.yaml"
kctl apply -f "${REPO_ROOT}/deploy/k8s/03-validating-admission.yaml"

for ns in billing erp payments; do
  kctl create namespace "${ns}" --dry-run=client -o yaml | kctl apply -f -
  kctl label namespace "${ns}" pan-dag-egress=enabled --overwrite
done

PAN_API_KEY="$(gcloud secrets versions access latest --secret="${SECRET_ID}" --project="${PROJECT_ID}" --account="${GCP_ACCOUNT}")"
kctl -n pan-dag-system create secret generic panos-xml-api-key \
  --from-literal="api-key=${PAN_API_KEY}" \
  --dry-run=client -o yaml | kctl apply -f -

echo "==> Deploying pan-dag-controller (2 replicas, leader election, split ports) -> ${PA_A_IP} & ${PA_B_IP}..."
sed \
  -e "s|REGION-docker.pkg.dev/REPLACE_PROJECT/platform/pan-dag-controller:poc|${AR_REPO}/pan-dag-controller:poc|g" \
  -e "s|--cluster=gke-prod-app-01|--cluster=${CLUSTER_NAME}|g" \
  -e "s|--peer-a-url=https://10.0.255.5|--peer-a-url=http://${PA_A_IP}:8441|g" \
  -e "s|--peer-b-url=https://10.0.255.6|--peer-b-url=http://${PA_B_IP}:8441|g" \
  -e "s|--ha-audit-interval=30s|--ha-audit-interval=10s|g" \
  "${REPO_ROOT}/deploy/k8s/02-controller-deploy.yaml" | kctl apply -f -

# Allow mock PAN-OS XML-API port (TCP/8441) strictly to snet-pan-nva (10.192.0.0/27).
cat <<'EOF' | kctl apply -f -
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: allow-mock-panos-egress
  namespace: pan-dag-system
spec:
  podSelector:
    matchLabels:
      app: pan-dag-controller
  policyTypes: ["Egress"]
  egress:
    - to:
        - ipBlock:
            cidr: 10.192.0.0/27
      ports:
        - protocol: TCP
          port: 8441
EOF

echo "==> Waiting for 2 controller replicas running and 1 elected leader READY..."
for i in $(seq 1 60); do
  UPDATED="$(kctl -n pan-dag-system get deployment pan-dag-controller -o jsonpath='{.status.updatedReplicas}' 2>/dev/null || echo 0)"
  READY="$(kctl -n pan-dag-system get deployment pan-dag-controller -o jsonpath='{.status.readyReplicas}' 2>/dev/null || echo 0)"
  if [[ "${UPDATED:-0}" == "2" && "${READY:-0}" == "1" ]]; then
    echo "OK: pan-dag-controller has 2/2 updated replicas and 1 elected leader READY."
    break
  fi
  if [[ "$i" == "60" ]]; then
    echo "ERROR: timed out waiting for pan-dag-controller (updated=${UPDATED:-0}, ready=${READY:-0})" >&2
    kctl -n pan-dag-system get pods -o wide >&2
    exit 1
  fi
  sleep 3
done

echo ""
echo "=================================================================="
echo " DEPLOYMENT COMPLETE (Project: ${PROJECT_ID})"
echo "=================================================================="
echo " Next: run GCP_ACCOUNT=${GCP_ACCOUNT} ./deploy/terraform/gcp/scripts/verify.sh"
echo " Teardown: GCP_ACCOUNT=${GCP_ACCOUNT} ./deploy/terraform/gcp/scripts/destroy.sh"
