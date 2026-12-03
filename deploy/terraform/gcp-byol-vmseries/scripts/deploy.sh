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

# Provisions a standalone, private, unlicensed PAN-OS 11.1 BYOL VM-Series instance on GCP
# (zero third-party Marketplace software fee; GCE compute & Cloud NAT only).
# Uses an explicit GCP_ACCOUNT and stores generated SSH keys outside the repository.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TF_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

GCP_ACCOUNT="${GCP_ACCOUNT:-}"
REGION="${REGION:-europe-west1}"
ZONE="${ZONE:-europe-west1-b}"
VM_NAME="${VM_NAME:-pan-byol-01}"
MACHINE_TYPE="${MACHINE_TYPE:-n2-standard-4}"
PANOS_IMAGE="${PANOS_IMAGE:-}"
ENABLE_DATAPLANE_NICS="${ENABLE_DATAPLANE_NICS:-false}"
MANAGE_ORG_POLICIES="${MANAGE_ORG_POLICIES:-true}"
ORG_POLICY_WAIT_SECONDS="${ORG_POLICY_WAIT_SECONDS:-45}"
SSH_KEY_FILE="${SSH_KEY_FILE:-${HOME}/.ssh/pan-byol-poc}"
PROJECT_ID="${PROJECT_ID:-}"
BILLING_ACCOUNT="${BILLING_ACCOUNT:-}"
ORG_ID="${ORG_ID:-}"
FOLDER_ID="${FOLDER_ID:-}"

# Safety guardrail: require explicit GCP_ACCOUNT to avoid targeting the wrong gcloud profile.
if [[ -z "${GCP_ACCOUNT}" ]]; then
  echo "ERROR: Set GCP_ACCOUNT=<your-account>@example.com before running." >&2
  exit 1
fi

case "${ENABLE_DATAPLANE_NICS}" in
  true|false) ;;
  *) echo "ERROR: ENABLE_DATAPLANE_NICS must be 'true' or 'false'." >&2; exit 1 ;;
esac

case "${MANAGE_ORG_POLICIES}" in
  true|false) ;;
  *) echo "ERROR: MANAGE_ORG_POLICIES must be 'true' or 'false'." >&2; exit 1 ;;
esac

echo "==> Checking OAuth token for ${GCP_ACCOUNT}..."
if ! gcloud auth print-access-token --account="${GCP_ACCOUNT}" >/dev/null 2>&1; then
  echo "ERROR: Reauthentication required. Run:" >&2
  echo "  gcloud auth login ${GCP_ACCOUNT}" >&2
  exit 1
fi

# 1. Ensure an RSA SSH keypair exists outside the repository for the PAN-OS 'admin' user.
if [[ ! -f "${SSH_KEY_FILE}.pub" ]]; then
  if [[ -f "${SSH_KEY_FILE}" ]]; then
    echo "ERROR: Private key ${SSH_KEY_FILE} exists without ${SSH_KEY_FILE}.pub." >&2
    exit 1
  fi
  echo "==> Generating RSA-4096 SSH keypair for PAN-OS admin user at ${SSH_KEY_FILE}..."
  mkdir -p "$(dirname "${SSH_KEY_FILE}")"
  chmod 700 "$(dirname "${SSH_KEY_FILE}")"
  ssh-keygen -t rsa -b 4096 -C admin -N "" -f "${SSH_KEY_FILE}" >/dev/null
fi
ADMIN_SSH_PUB_KEY="$(tr -d '\r\n' < "${SSH_KEY_FILE}.pub")"
if [[ -z "${ADMIN_SSH_PUB_KEY}" ]]; then
  echo "ERROR: Public key file ${SSH_KEY_FILE}.pub is empty." >&2
  exit 1
fi

# 2. Create a new dedicated GCP project unless PROJECT_ID already exists.
if [[ -z "${PROJECT_ID}" ]]; then
  SUFFIX="$(date +%m%d%H%M)"
  PROJECT_ID="pan-byol-poc-${SUFFIX}"
fi

if ! gcloud projects describe "${PROJECT_ID}" --account="${GCP_ACCOUNT}" >/dev/null 2>&1; then
  echo "==> Creating dedicated GCP project: ${PROJECT_ID}"
  CREATE_ARGS=(projects create "${PROJECT_ID}" --name="PAN-OS BYOL VM-Series Lab" --account="${GCP_ACCOUNT}")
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

# Persist local inputs in terraform.tfvars (gitignored) for destroy.sh.
umask 077
{
  printf 'project_id            = "%s"\n' "${PROJECT_ID}"
  printf 'region                = "%s"\n' "${REGION}"
  printf 'zone                  = "%s"\n' "${ZONE}"
  printf 'vm_name               = "%s"\n' "${VM_NAME}"
  printf 'machine_type          = "%s"\n' "${MACHINE_TYPE}"
  printf 'operator_member       = "user:%s"\n' "${GCP_ACCOUNT}"
  printf 'admin_ssh_public_key  = "%s"\n' "${ADMIN_SSH_PUB_KEY}"
  printf 'enable_dataplane_nics = %s\n' "${ENABLE_DATAPLANE_NICS}"
  printf 'manage_org_policies   = %s\n' "${MANAGE_ORG_POLICIES}"
  if [[ -n "${PANOS_IMAGE}" ]]; then
    printf 'panos_image           = "%s"\n' "${PANOS_IMAGE}"
  fi
} > "${TF_DIR}/terraform.tfvars"

# 3. Provision APIs, optional project-scoped org-policy overrides, VPC/NAT, IAP rule, and VM.
pushd "${TF_DIR}" >/dev/null
ACCESS_TOKEN="$(gcloud auth print-access-token --account="${GCP_ACCOUNT}")"
tf() {
  env -u GOOGLE_APPLICATION_CREDENTIALS GOOGLE_OAUTH_ACCESS_TOKEN="${ACCESS_TOKEN}" terraform "$@"
}

echo "==> Running Terraform init in ${TF_DIR}..."
tf init

if [[ "${MANAGE_ORG_POLICIES}" == "true" ]]; then
  echo "==> Enabling required APIs and applying project-scoped Organization Policy overrides..."
  TARGETS=(
    -target=google_project_service.apis
    -target=google_org_policy_policy.trusted_image_projects
    -target=google_org_policy_policy.require_shielded_vm
    -target=google_org_policy_policy.require_os_login
  )
  if [[ "${ENABLE_DATAPLANE_NICS}" == "true" ]]; then
    TARGETS+=(-target=google_org_policy_policy.vm_can_ip_forward)
  fi
  tf apply -auto-approve "${TARGETS[@]}"
  echo "==> Waiting ${ORG_POLICY_WAIT_SECONDS}s for Organization Policy propagation..."
  sleep "${ORG_POLICY_WAIT_SECONDS}"
fi

echo "==> Running full Terraform apply..."
for attempt in 1 2 3; do
  ACCESS_TOKEN="$(gcloud auth print-access-token --account="${GCP_ACCOUNT}")"
  if tf apply -auto-approve; then
    break
  fi
  if [[ "${MANAGE_ORG_POLICIES}" != "true" || "${attempt}" == "3" ]]; then
    exit 1
  fi
  echo "==> Retrying Terraform apply in 30s (attempt $((attempt + 1))/3; waiting for Organization Policy propagation)..."
  sleep 30
done

MGMT_IP="$(tf output -raw mgmt_private_ip)"
SSH_TUNNEL_CMD="$(tf output -raw iap_ssh_tunnel_cmd)"
HTTPS_TUNNEL_CMD="$(tf output -raw iap_https_tunnel_cmd)"
popd >/dev/null

echo ""
echo "=================================================================="
echo " DEPLOYMENT COMPLETE (Project: ${PROJECT_ID})"
echo "=================================================================="
echo " Instance:   ${VM_NAME} (${ZONE}, mgmt IP: ${MGMT_IP}, no public IP)"
echo " SSH key:    ${SSH_KEY_FILE}"
echo ""
echo " Wait ~5-10 minutes for PAN-OS first boot to finish, then:"
echo "   1. Open SSH IAP tunnel (Terminal A):"
echo "      ${SSH_TUNNEL_CMD}"
echo "   2. SSH in and set an admin password (Terminal B):"
echo "      ssh -i ${SSH_KEY_FILE} -p 2222 admin@127.0.0.1"
echo "      # configure -> set mgt-config users admin password -> commit -> exit"
echo "   3. Open HTTPS/XML-API IAP tunnel (Terminal C):"
echo "      ${HTTPS_TUNNEL_CMD}"
echo ""
echo " Teardown:"
echo "   GCP_ACCOUNT=${GCP_ACCOUNT} ./deploy/terraform/gcp-byol-vmseries/scripts/destroy.sh"
echo "   (add DELETE_PROJECT=true to also delete project ${PROJECT_ID})"
