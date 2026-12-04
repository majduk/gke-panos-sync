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

  org_apis = var.manage_org_policies ? toset(["orgpolicy.googleapis.com"]) : toset([])
  gke_apis = var.enable_gke_lab ? toset([
    "artifactregistry.googleapis.com",
    "container.googleapis.com",
    "logging.googleapis.com",
    "monitoring.googleapis.com",
  ]) : toset([])

  apis = setunion(local.base_apis, local.org_apis, local.gke_apis)

  mgmt_ip         = "10.200.0.5"
  untrust_ip      = "10.200.1.5"
  trust_ip        = "10.200.2.5"
  trust_cidr      = "10.200.2.0/24"
  gke_pods_cidr   = "10.204.0.0/18"
  gke_svcs_cidr   = "10.204.64.0/22"
  gke_master_cidr = "172.16.0.0/28"

  fw_network_tag = "pan-byol-fw"
  gke_node_tag   = "gke-byol-node"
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
  ip_cidr_range            = local.trust_cidr
  private_ip_google_access = true

  secondary_ip_range {
    range_name    = "pods-default"
    ip_cidr_range = local.gke_pods_cidr
  }

  secondary_ip_range {
    range_name    = "services"
    ip_cidr_range = local.gke_svcs_cidr
  }
}

# Temporary bootstrap egress for private GKE nodes before route_trust_egress_via_pan is flipped true.
resource "google_compute_router" "trust_nat_router" {
  count   = var.enable_dataplane_nics && var.enable_gke_lab ? 1 : 0
  name    = "crtr-pan-byol-trust"
  region  = var.region
  network = google_compute_network.trust[0].id
}

resource "google_compute_router_nat" "trust_nat" {
  count                              = var.enable_dataplane_nics && var.enable_gke_lab ? 1 : 0
  name                               = "nat-pan-byol-trust"
  router                             = google_compute_router.trust_nat_router[0].name
  region                             = var.region
  nat_ip_allocate_option             = "AUTO_ONLY"
  source_subnetwork_ip_ranges_to_nat = "ALL_SUBNETWORKS_ALL_IP_RANGES"
}

resource "google_compute_firewall" "allow_trust_internal" {
  count     = var.enable_dataplane_nics ? 1 : 0
  name      = "fw-allow-trust-to-pan-byol"
  network   = google_compute_network.trust[0].name
  direction = "INGRESS"
  priority  = 1000

  source_ranges = [local.trust_cidr, local.gke_pods_cidr]
  target_tags   = [local.fw_network_tag]

  allow {
    protocol = "all"
  }
}

# Keep Private Google Access VIP routed via default-internet-gateway when egress shifts to PAN-OS.
resource "google_compute_route" "trust_pga_bypass" {
  count            = var.enable_dataplane_nics && var.route_trust_egress_via_pan ? 1 : 0
  name             = "rt-pan-byol-trust-pga"
  network          = google_compute_network.trust[0].name
  dest_range       = "199.36.153.8/30"
  next_hop_gateway = "default-internet-gateway"
  priority         = 500
}

# Route all trust-VPC internet egress through PAN-OS ethernet1/2 (10.200.2.5) with raw Pod source IPs.
resource "google_compute_route" "trust_default_via_pan" {
  count       = var.enable_dataplane_nics && var.route_trust_egress_via_pan ? 1 : 0
  name        = "rt-pan-byol-trust-default-via-pan"
  network     = google_compute_network.trust[0].name
  dest_range  = "0.0.0.0/0"
  next_hop_ip = local.trust_ip
  priority    = 800
  depends_on  = [google_compute_instance.pan_byol]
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

# ------------------------------------------------------------------------------
# 7. Optional GKE Standard Lab Cluster + Artifact Registry (in trust VPC)
#    VPC-native, Dataplane V2, default SNAT disabled so raw Pod IPs reach PAN-OS.
# ------------------------------------------------------------------------------
resource "google_artifact_registry_repository" "repo" {
  count         = var.enable_dataplane_nics && var.enable_gke_lab ? 1 : 0
  location      = var.region
  repository_id = "pan-dag-lab"
  format        = "DOCKER"
  description   = "Container images for pan-dag-controller and wait-for-fw (BYOL VM-Series lab)."
  depends_on    = [google_project_service.apis]
}

resource "google_service_account" "gke_nodes" {
  count        = var.enable_dataplane_nics && var.enable_gke_lab ? 1 : 0
  account_id   = "sa-gke-byol-nodes"
  display_name = "GKE Worker Nodes (PAN-OS BYOL Lab)"
  depends_on   = [google_project_service.apis]
}

resource "google_project_iam_member" "gke_node_roles" {
  for_each = var.enable_dataplane_nics && var.enable_gke_lab ? toset([
    "roles/artifactregistry.reader",
    "roles/logging.logWriter",
    "roles/monitoring.metricWriter",
    "roles/stackdriver.resourceMetadata.writer",
  ]) : toset([])
  project = var.project_id
  role    = each.value
  member  = "serviceAccount:${google_service_account.gke_nodes[0].email}"
}

resource "google_container_cluster" "gke" {
  count    = var.enable_dataplane_nics && var.enable_gke_lab ? 1 : 0
  name     = var.cluster_name
  location = var.zone

  network    = google_compute_network.trust[0].id
  subnetwork = google_compute_subnetwork.trust[0].id

  remove_default_node_pool = true
  initial_node_count       = 1
  deletion_protection      = false

  datapath_provider = "ADVANCED_DATAPATH" # Dataplane V2 (Cilium/eBPF)

  default_snat_status {
    disabled = true # Preserve raw Pod source IPs outbound to PAN-OS trust interface
  }

  ip_allocation_policy {
    cluster_secondary_range_name  = "pods-default"
    services_secondary_range_name = "services"
  }

  private_cluster_config {
    enable_private_nodes    = true
    enable_private_endpoint = false
    master_ipv4_cidr_block  = local.gke_master_cidr
  }

  workload_identity_config {
    workload_pool = "${var.project_id}.svc.id.goog"
  }

  enable_shielded_nodes = true

  release_channel {
    channel = "REGULAR"
  }

  depends_on = [
    google_project_service.apis,
    google_compute_router_nat.trust_nat,
    google_org_policy_policy.trusted_image_projects,
    google_project_iam_member.gke_node_roles,
  ]
}

resource "google_container_node_pool" "primary" {
  count      = var.enable_dataplane_nics && var.enable_gke_lab ? 1 : 0
  name       = "np-default"
  location   = var.zone
  cluster    = google_container_cluster.gke[0].name
  node_count = var.gke_node_count

  max_pods_per_node = var.gke_max_pods_per_node

  node_config {
    machine_type    = var.gke_machine_type
    disk_size_gb    = 50
    disk_type       = "pd-balanced"
    image_type      = "COS_CONTAINERD"
    service_account = google_service_account.gke_nodes[0].email
    oauth_scopes    = ["https://www.googleapis.com/auth/cloud-platform"]
    tags            = [local.gke_node_tag]

    shielded_instance_config {
      enable_secure_boot          = true
      enable_integrity_monitoring = true
    }

    workload_metadata_config {
      mode = "GKE_METADATA"
    }
  }
}
