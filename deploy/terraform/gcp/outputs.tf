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

output "gke_cluster_name" {
  value = google_container_cluster.gke.name
}

output "gke_zone" {
  value = google_container_cluster.gke.location
}

output "artifact_registry_repo" {
  value = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.repo.repository_id}"
}

output "binary_staging_bucket" {
  value = google_storage_bucket.artifacts.name
}

output "pan_api_key_secret_id" {
  value = google_secret_manager_secret.pan_api_key.secret_id
}

output "pa_01a_private_ip" {
  value = local.pa_a_ip
}

output "pa_01b_private_ip" {
  value = local.pa_b_ip
}

output "pan_ilb_vip" {
  value = local.ilb_ip
}

output "get_credentials_cmd" {
  value = "gcloud container clusters get-credentials ${google_container_cluster.gke.name} --zone=${var.zone_a} --project=${var.project_id} --account=${trimprefix(var.operator_member, "user:")}"
}

output "check_ilb_health_cmd" {
  value = "gcloud compute backend-services get-health bksvc-pan-ilb-01 --region=${var.region} --project=${var.project_id} --account=${trimprefix(var.operator_member, "user:")}"
}

output "iap_tunnel_pa_a_cmd" {
  value = "gcloud compute start-iap-tunnel ${local.pa_a_name} 8441 --local-host-port=127.0.0.1:18441 --zone=${var.zone_a} --project=${var.project_id} --account=${trimprefix(var.operator_member, "user:")}"
}

output "iap_tunnel_pa_b_cmd" {
  value = "gcloud compute start-iap-tunnel ${local.pa_b_name} 8441 --local-host-port=127.0.0.1:18442 --zone=${var.zone_b} --project=${var.project_id} --account=${trimprefix(var.operator_member, "user:")}"
}
