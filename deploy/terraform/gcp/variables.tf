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

variable "project_id" {
  description = "Dedicated GCP project ID for the PAN-OS K8s DAG PoC."
  type        = string
}

variable "region" {
  description = "GCP region (europe-west1 Belgium for lower cost/better quota)."
  type        = string
  default     = "europe-west1"
}

variable "zone_a" {
  description = "Primary zone (hosts GKE zonal cluster and Active mock PAN VM pa-01a)."
  type        = string
  default     = "europe-west1-b"
}

variable "zone_b" {
  description = "Secondary zone (hosts Passive mock PAN VM pa-01b for cross-zone HA failover)."
  type        = string
  default     = "europe-west1-c"
}

variable "cluster_name" {
  description = "GKE Standard cluster name embedded into PAN-OS namespace DAG tags."
  type        = string
  default     = "gke-poc-app-01"
}

variable "gke_node_count" {
  description = "Number of worker nodes in the zonal GKE node pool."
  type        = number
  default     = 2
}

variable "gke_machine_type" {
  description = "Machine type for GKE worker nodes."
  type        = string
  default     = "e2-standard-2"
}

variable "pan_vm_machine_type" {
  description = "Machine type for the two simulated PAN-OS HA VMs."
  type        = string
  default     = "e2-small"
}

variable "pan_api_latency" {
  description = "Simulated PAN-OS XML-API write latency (exposes Job startup race when ungated)."
  type        = string
  default     = "120ms"
}

variable "operator_member" {
  description = "GCP IAM principal granted IAP tunnel & OS Login admin access (e.g., user:admin@example.com)."
  type        = string
}
