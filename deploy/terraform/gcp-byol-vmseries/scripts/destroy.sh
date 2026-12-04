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

# Teardown script for the standalone PAN-OS 11.1 BYOL VM-Series GCP lab.
# Pass DELETE_PROJECT=true to also delete the dedicated GCP project.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TF_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
GCP_ACCOUNT="${GCP_ACCOUNT:-}"
DELETE_PROJECT="${DELETE_PROJECT:-false}"

if [[ -z "${GCP_ACCOUNT}" ]]; then
  echo "ERROR: Set GCP_ACCOUNT=<your-account>@example.com before running." >&2
  exit 1
fi

pushd "${TF_DIR}" >/dev/null
PROJECT_ID="$(terraform output -raw project_id 2>/dev/null || true)"
if [[ -z "${PROJECT_ID}" && -f terraform.tfvars ]]; then
  PROJECT_ID="$(awk -F'"' '/^project_id/{print $2}' terraform.tfvars)"
fi
if [[ -z "${PROJECT_ID}" ]]; then
  echo "ERROR: Could not determine project_id." >&2
  exit 1
fi

echo "==> Destroying Terraform resources in GCP project: ${PROJECT_ID} (${GCP_ACCOUNT})"
ACCESS_TOKEN="$(gcloud auth print-access-token --account="${GCP_ACCOUNT}")"
env -u GOOGLE_APPLICATION_CREDENTIALS GOOGLE_OAUTH_ACCESS_TOKEN="${ACCESS_TOKEN}" \
  terraform destroy -auto-approve

if [[ "${DELETE_PROJECT}" == "true" ]]; then
  echo "==> Deleting GCP project: ${PROJECT_ID}"
  gcloud projects delete "${PROJECT_ID}" --account="${GCP_ACCOUNT}" --quiet
fi

rm -f "${TF_DIR}/.kubeconfig-byol-lab"
popd >/dev/null
echo "==> Teardown complete."
