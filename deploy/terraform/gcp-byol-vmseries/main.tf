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

locals {
  base_apis = toset([
    "cloudresourcemanager.googleapis.com",
    "compute.googleapis.com",
    "iam.googleapis.com",
    "iap.googleapis.com",
    "serviceusage.googleapis.com",
  ])

  apis = var.manage_org_policies ? setunion(local.base_apis, toset(["orgpolicy.googleapis.com"])) : local.base_apis

  mgmt_ip    = "10.200.0.5"
  untrust_ip = "10.200.1.5"
  trust_ip   = "10.200.2.5"

  fw_network_tag = "pan-byol-fw"
  # Strip any accidental leading "admin:" so metadata always formats cleanly as "admin:<pubkey>".
  normalized_ssh_key = trimprefix(trimspace(var.admin_ssh_public_key), "admin:")
}

# ------------------------------------------------------------------------------
# 1. Foundational APIs
# ------------------------------------------------------------------------------
resource "google_project_service" "apis" {
  for_each           = local.apis
  project            = var.project_id
  service            = each.value
  disable_on_destroy = false
}

# ------------------------------------------------------------------------------
# 2. Optional Project-Scoped Organization Policy Overrides
#    Scoped narrowly to this sandbox project for restricted GCP organizations:
#    - Allow the official Palo Alto Networks public BYOL image project only.
#    - Disable Shielded VM enforcement if the BYOL image fails Secure Boot checks.
#    - Disable OS Login enforcement (PAN-OS uses metadata 'ssh-keys' for admin).
#    - Allow IP forwarding only when optional dataplane NICs are enabled.
#    Note: No external IPs are created, so compute.vmExternalIpAccess stays intact.
# ------------------------------------------------------------------------------
resource "google_org_policy_policy" "trusted_image_projects" {
  count  = var.manage_org_policies ? 1 : 0
  name   = "projects/${var.project_id}/policies/compute.trustedImageProjects"
  parent = "projects/${var.project_id}"

  spec {
    inherit_from_parent = true

    rules {
      values {
        allowed_values = var.trusted_image_projects
      }
    }
  }

  depends_on = [google_project_service.apis]
}

resource "google_org_policy_policy" "require_shielded_vm" {
  count  = var.manage_org_policies ? 1 : 0
  name   = "projects/${var.project_id}/policies/compute.requireShieldedVm"
  parent = "projects/${var.project_id}"

  spec {
    rules {
      enforce = "FALSE"
    }
  }

  depends_on = [google_project_service.apis]
}

resource "google_org_policy_policy" "require_os_login" {
  count  = var.manage_org_policies ? 1 : 0
  name   = "projects/${var.project_id}/policies/compute.requireOsLogin"
  parent = "projects/${var.project_id}"

  spec {
    rules {
      enforce = "FALSE"
    }
  }

  depends_on = [google_project_service.apis]
}

resource "google_org_policy_policy" "vm_can_ip_forward" {
  count  = var.manage_org_policies && var.enable_dataplane_nics ? 1 : 0
  name   = "projects/${var.project_id}/policies/compute.vmCanIpForward"
  parent = "projects/${var.project_id}"

  spec {
    rules {
      allow_all = "TRUE"
    }
  }

  depends_on = [google_project_service.apis]
}

# ------------------------------------------------------------------------------
# 3. Management VPC (Private Only — IAP TCP Tunnel Ingress + Cloud NAT Egress)
# ------------------------------------------------------------------------------
resource "google_compute_network" "mgmt" {
  name                    = "vpc-pan-byol-mgmt"
  auto_create_subnetworks = false
  routing_mode            = "REGIONAL"
  depends_on              = [google_project_service.apis]
}

resource "google_compute_subnetwork" "mgmt" {
  name                     = "snet-pan-byol-mgmt"
  region                   = var.region
  network                  = google_compute_network.mgmt.id
  ip_cidr_range            = "10.200.0.0/28"
  private_ip_google_access = true
}

resource "google_compute_router" "mgmt_nat_router" {
  name    = "crtr-pan-byol-mgmt"
  region  = var.region
  network = google_compute_network.mgmt.id
}

resource "google_compute_router_nat" "mgmt_nat" {
  name                               = "nat-pan-byol-mgmt"
  router                             = google_compute_router.mgmt_nat_router.name
  region                             = var.region
  nat_ip_allocate_option             = "AUTO_ONLY"
  source_subnetwork_ip_ranges_to_nat = "ALL_SUBNETWORKS_ALL_IP_RANGES"
}

# Restrict SSH (22) and WebUI/XML-API (443) strictly to GCP Identity-Aware Proxy.
resource "google_compute_firewall" "allow_iap_mgmt" {
  name      = "fw-allow-iap-pan-byol-mgmt"
  network   = google_compute_network.mgmt.name
  direction = "INGRESS"
  priority  = 1000

  source_ranges = ["35.235.240.0/20"]
  target_tags   = [local.fw_network_tag]

  allow {
    protocol = "tcp"
    ports    = ["22", "443"]
  }
}

# ------------------------------------------------------------------------------
# 4. Optional Dataplane VPCs (untrust + trust) for L3/L4 Egress Testing
# ------------------------------------------------------------------------------
resource "google_compute_network" "untrust" {
  count                   = var.enable_dataplane_nics ? 1 : 0
  name                    = "vpc-pan-byol-untrust"
  auto_create_subnetworks = false
  routing_mode            = "REGIONAL"
  depends_on              = [google_project_service.apis]
}

resource "google_compute_subnetwork" "untrust" {
  count                    = var.enable_dataplane_nics ? 1 : 0
  name                     = "snet-pan-byol-untrust"
  region                   = var.region
  network                  = google_compute_network.untrust[0].id
  ip_cidr_range            = "10.200.1.0/28"
  private_ip_google_access = true
}

resource "google_compute_router" "untrust_nat_router" {
  count   = var.enable_dataplane_nics ? 1 : 0
  name    = "crtr-pan-byol-untrust"
  region  = var.region
  network = google_compute_network.untrust[0].id
}

resource "google_compute_router_nat" "untrust_nat" {
  count                              = var.enable_dataplane_nics ? 1 : 0
  name                               = "nat-pan-byol-untrust"
  router                             = google_compute_router.untrust_nat_router[0].name
  region                             = var.region
  nat_ip_allocate_option             = "AUTO_ONLY"
  source_subnetwork_ip_ranges_to_nat = "ALL_SUBNETWORKS_ALL_IP_RANGES"
}

resource "google_compute_network" "trust" {
  count                   = var.enable_dataplane_nics ? 1 : 0
  name                    = "vpc-pan-byol-trust"
  auto_create_subnetworks = false
  routing_mode            = "REGIONAL"
  depends_on              = [google_project_service.apis]
}

resource "google_compute_subnetwork" "trust" {
  count                    = var.enable_dataplane_nics ? 1 : 0
  name                     = "snet-pan-byol-trust"
  region                   = var.region
  network                  = google_compute_network.trust[0].id
  ip_cidr_range            = "10.200.2.0/28"
  private_ip_google_access = true
}

resource "google_compute_firewall" "allow_trust_internal" {
  count     = var.enable_dataplane_nics ? 1 : 0
  name      = "fw-allow-trust-to-pan-byol"
  network   = google_compute_network.trust[0].name
  direction = "INGRESS"
  priority  = 1000

  source_ranges = ["10.200.2.0/28"]
  target_tags   = [local.fw_network_tag]

  allow {
    protocol = "all"
  }
}

# ------------------------------------------------------------------------------
# 5. Least-Privilege VM Service Account (No Project-Level Roles Attached)
# ------------------------------------------------------------------------------
resource "google_service_account" "pan_fw" {
  account_id   = "sa-pan-byol-fw"
  display_name = "PAN-OS BYOL VM-Series Lab Firewall"
  depends_on   = [google_project_service.apis]
}

# ------------------------------------------------------------------------------
# 6. Standalone Unlicensed PAN-OS 11.1 BYOL VM-Series Instance
#    - Zero third-party Marketplace software license fee (vmseries-flex-byol).
#    - nic0 stays as the PAN-OS management interface (no mgmt-interface-swap),
#      so IAP TCP tunneling connects directly without extra flags.
# ------------------------------------------------------------------------------
resource "google_compute_instance" "pan_byol" {
  name           = var.vm_name
  machine_type   = var.machine_type
  zone           = var.zone
  can_ip_forward = var.enable_dataplane_nics
  tags           = [local.fw_network_tag]

  boot_disk {
    auto_delete = true
    initialize_params {
      image = var.panos_image
      size  = 60
      type  = "pd-balanced"
    }
  }

  # nic0: PAN-OS management interface (private IP only; access via IAP tunnel)
  network_interface {
    subnetwork = google_compute_subnetwork.mgmt.id
    network_ip = local.mgmt_ip
  }

  # Optional nic1: ethernet1/1 (untrust)
  dynamic "network_interface" {
    for_each = var.enable_dataplane_nics ? [1] : []
    content {
      subnetwork = google_compute_subnetwork.untrust[0].id
      network_ip = local.untrust_ip
    }
  }

  # Optional nic2: ethernet1/2 (trust)
  dynamic "network_interface" {
    for_each = var.enable_dataplane_nics ? [1] : []
    content {
      subnetwork = google_compute_subnetwork.trust[0].id
      network_ip = local.trust_ip
    }
  }

  metadata = {
    enable-oslogin = "FALSE"
    ssh-keys       = "admin:${local.normalized_ssh_key}"
  }

  service_account {
    email  = google_service_account.pan_fw.email
    scopes = ["https://www.googleapis.com/auth/cloud-platform"]
  }

  depends_on = [
    google_org_policy_policy.trusted_image_projects,
    google_org_policy_policy.require_shielded_vm,
    google_org_policy_policy.require_os_login,
    google_org_policy_policy.vm_can_ip_forward,
  ]
}

# Grant IAP TCP tunnel access strictly on the firewall instance.
resource "google_iap_tunnel_instance_iam_member" "operator_iap" {
  project  = var.project_id
  zone     = var.zone
  instance = google_compute_instance.pan_byol.name
  role     = "roles/iap.tunnelResourceAccessor"
  member   = var.operator_member
}
