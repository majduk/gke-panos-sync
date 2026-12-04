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
  description = "Dedicated GCP project ID for the standalone unlicensed PAN-OS BYOL VM-Series lab."
  type        = string
}

variable "region" {
  description = "GCP region for VPC subnets, Cloud NAT, and the VM-Series instance."
  type        = string
  default     = "europe-west1"
}

variable "zone" {
  description = "GCP zone for the VM-Series instance."
  type        = string
  default     = "europe-west1-b"
}

variable "vm_name" {
  description = "Compute Engine instance name for the standalone PAN-OS VM-Series firewall."
  type        = string
  default     = "pan-byol-01"
}

variable "machine_type" {
  description = "Machine type for PAN-OS 11.1 VM-Series (n2-standard-4 is the recommended minimum)."
  type        = string
  default     = "n2-standard-4"
}

variable "panos_image" {
  description = "Official public PAN-OS BYOL image URI (zero Marketplace software fee). List available images via: gcloud compute images list --project=paloaltonetworksgcp-public --filter='name~vmseries-flex-byol-111'. You may also use projects/paloaltonetworksgcp-public/global/images/family/vmseries-111."
  type        = string
  default     = "projects/paloaltonetworksgcp-public/global/images/vmseries-flex-byol-11115"
}

variable "admin_ssh_public_key" {
  description = "Single-line OpenSSH public key (RSA recommended for PAN-OS, e.g. generated with 'ssh-keygen -t rsa -b 4096 -C admin') mapped to the PAN-OS 'admin' user via instance metadata. Do not commit private keys."
  type        = string

  validation {
    condition     = length(trimspace(var.admin_ssh_public_key)) > 0 && !strcontains(trimspace(var.admin_ssh_public_key), "\n")
    error_message = "admin_ssh_public_key must be a non-empty, single-line OpenSSH public key."
  }
}

variable "operator_member" {
  description = "GCP IAM principal granted IAP TCP tunnel access to the firewall management interface (e.g., user:admin@example.com)."
  type        = string
}

variable "enable_dataplane_nics" {
  description = "When true, also creates untrust and trust VPCs/subnets (plus Cloud NAT on untrust), attaches nic1/nic2 to the firewall, and enables IP forwarding for L3/L4 egress testing. Leave false for a minimal single-NIC XML-API lab."
  type        = bool
  default     = false
}

variable "manage_org_policies" {
  description = "When true, applies project-scoped Organization Policy overrides commonly required in restricted GCP sandbox/enterprise organizations (trustedImageProjects, requireShieldedVm, requireOsLogin, and vmCanIpForward when dataplane NICs are enabled). Requires roles/orgpolicy.policyAdmin."
  type        = bool
  default     = true
}

variable "trusted_image_projects" {
  description = "Additional trusted image projects allowed when manage_org_policies is true (merged with parent policy via inherit_from_parent = true)."
  type        = list(string)
  default     = ["projects/paloaltonetworksgcp-public"]
}

variable "enable_gke_lab" {
  description = "When true (requires enable_dataplane_nics = true), provisions a VPC-native GKE Standard cluster (Dataplane V2, --disable-default-snat) in the trust VPC and an Artifact Registry repo for live end-to-end controller, scale, and soak tests."
  type        = bool
  default     = false
}

variable "route_trust_egress_via_pan" {
  description = "When true (requires enable_dataplane_nics = true), adds a priority-800 default route (0.0.0.0/0) in the trust VPC pointing to the PAN-OS trust interface (10.200.2.5). Keep false during initial GKE creation until PAN-OS interfaces, NAT, and security policies are committed."
  type        = bool
  default     = false
}

variable "cluster_name" {
  description = "GKE Standard cluster name embedded into PAN-OS namespace DAG tags when enable_gke_lab is true."
  type        = string
  default     = "gke-byol-lab"
}

variable "gke_node_count" {
  description = "Number of worker nodes in the zonal GKE node pool (6 nodes at 110 pods/node fits the 500-Pod performance test)."
  type        = number
  default     = 6
}

variable "gke_machine_type" {
  description = "Machine type for GKE worker nodes."
  type        = string
  default     = "e2-standard-2"
}

variable "gke_max_pods_per_node" {
  description = "Maximum Pods per GKE node."
  type        = number
  default     = 110
}
