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

output "project_id" {
  value = var.project_id
}

output "region" {
  value = var.region
}

output "zone" {
  value = var.zone
}

output "vm_name" {
  value = google_compute_instance.pan_byol.name
}

output "mgmt_private_ip" {
  value = local.mgmt_ip
}

output "untrust_private_ip" {
  value = var.enable_dataplane_nics ? local.untrust_ip : null
}

output "trust_private_ip" {
  value = var.enable_dataplane_nics ? local.trust_ip : null
}

output "iap_ssh_tunnel_cmd" {
  value = "gcloud compute start-iap-tunnel ${google_compute_instance.pan_byol.name} 22 --local-host-port=127.0.0.1:2222 --zone=${var.zone} --project=${var.project_id} --account=${trimprefix(var.operator_member, "user:")}"
}

output "iap_https_tunnel_cmd" {
  value = "gcloud compute start-iap-tunnel ${google_compute_instance.pan_byol.name} 443 --local-host-port=127.0.0.1:8443 --zone=${var.zone} --project=${var.project_id} --account=${trimprefix(var.operator_member, "user:")}"
}

output "gke_cluster_name" {
  value = var.enable_dataplane_nics && var.enable_gke_lab ? google_container_cluster.gke[0].name : null
}

output "artifact_registry_repo" {
  value = var.enable_dataplane_nics && var.enable_gke_lab ? "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.repo[0].repository_id}" : null
}

output "get_credentials_cmd" {
  value = var.enable_dataplane_nics && var.enable_gke_lab ? "gcloud container clusters get-credentials ${google_container_cluster.gke[0].name} --zone=${var.zone} --project=${var.project_id} --account=${trimprefix(var.operator_member, "user:")}" : null
}
