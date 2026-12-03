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
  apis = toset([
    "artifactregistry.googleapis.com",
    "cloudbuild.googleapis.com",
    "cloudresourcemanager.googleapis.com",
    "compute.googleapis.com",
    "container.googleapis.com",
    "iam.googleapis.com",
    "iap.googleapis.com",
    "logging.googleapis.com",
    "monitoring.googleapis.com",
    "secretmanager.googleapis.com",
    "serviceusage.googleapis.com",
    "storage.googleapis.com",
  ])

  pa_a_name = "pan-fw-01a"
  pa_b_name = "pan-fw-01b"
  pa_a_ip   = "10.192.0.5"
  pa_b_ip   = "10.192.0.6"
  ilb_ip    = "10.192.0.10"

  tag_pan_vm   = "pan-sim-nva"
  tag_gke_node = "gke-poc-node"

  bucket_name = "${var.project_id}-pan-sim-artifacts"
}

# ------------------------------------------------------------------------------
# 1. Foundational APIs (pre-enabled before provisioning resources)
# ------------------------------------------------------------------------------
resource "google_project_service" "apis" {
  for_each           = local.apis
  project            = var.project_id
  service            = each.value
  disable_on_destroy = false
}

# ------------------------------------------------------------------------------
# 2. Custom VPC, Subnets (RFC 1918 private layout), Cloud Router & Cloud NAT
#    Satisfies constraints/compute.skipDefaultNetworkCreation & vmExternalIpAccess
# ------------------------------------------------------------------------------
resource "google_compute_network" "vpc" {
  name                    = "vpc-pan-dag-poc"
  auto_create_subnetworks = false
  routing_mode            = "REGIONAL"
  depends_on              = [google_project_service.apis]
}

resource "google_compute_subnetwork" "pan_nva" {
  name                     = "snet-pan-nva"
  region                   = var.region
  network                  = google_compute_network.vpc.id
  ip_cidr_range            = "10.192.0.0/27"
  private_ip_google_access = true
}

resource "google_compute_subnetwork" "gke_nodes" {
  name                     = "snet-gke-nodes"
  region                   = var.region
  network                  = google_compute_network.vpc.id
  ip_cidr_range            = "10.193.3.0/26"
  private_ip_google_access = true

  secondary_ip_range {
    range_name    = "pods-default"
    ip_cidr_range = "10.196.0.0/18"
  }
  secondary_ip_range {
    range_name    = "services"
    ip_cidr_range = "10.196.64.0/22"
  }
}

resource "google_compute_router" "nat_router" {
  name    = "crtr-pan-dag-poc"
  region  = var.region
  network = google_compute_network.vpc.id
}

resource "google_compute_router_nat" "nat" {
  name                               = "nat-pan-dag-poc"
  router                             = google_compute_router.nat_router.name
  region                             = var.region
  nat_ip_allocate_option             = "AUTO_ONLY"
  source_subnetwork_ip_ranges_to_nat = "ALL_SUBNETWORKS_ALL_IP_RANGES"
  log_config {
    enable = true
    filter = "ERRORS_ONLY"
  }
}

# ------------------------------------------------------------------------------
# 3. VPC Firewall Rules (Least-Privilege, Explicit Logging)
# ------------------------------------------------------------------------------
resource "google_compute_firewall" "allow_iap_to_pan" {
  name          = "fw-allow-iap-to-pan-sim"
  network       = google_compute_network.vpc.name
  direction     = "INGRESS"
  priority      = 100
  source_ranges = ["35.235.240.0/20"] # IAP TCP forwarding range
  target_tags   = [local.tag_pan_vm]
  allow {
    protocol = "tcp"
    ports    = ["22", "8441", "8081"]
  }
  log_config { metadata = "INCLUDE_ALL_METADATA" }
}

resource "google_compute_firewall" "allow_hc_to_pan" {
  name          = "fw-allow-gcp-hc-to-pan-sim"
  network       = google_compute_network.vpc.name
  direction     = "INGRESS"
  priority      = 200
  source_ranges = ["35.191.0.0/16", "130.211.0.0/22"] # GCP LB health-check probers
  target_tags   = [local.tag_pan_vm]
  allow {
    protocol = "tcp"
    ports    = ["8081"]
  }
}

resource "google_compute_firewall" "allow_pan_ha2_sync" {
  name          = "fw-allow-pan-sim-ha2"
  network       = google_compute_network.vpc.name
  direction     = "INGRESS"
  priority      = 210
  source_ranges = ["${local.pa_a_ip}/32", "${local.pa_b_ip}/32"]
  target_tags   = [local.tag_pan_vm]
  allow {
    protocol = "tcp"
    ports    = ["8441"]
  }
}

resource "google_compute_firewall" "allow_gke_to_pan_api" {
  name          = "fw-allow-gke-to-pan-xmlapi"
  network       = google_compute_network.vpc.name
  direction     = "INGRESS"
  priority      = 300
  source_ranges = ["10.193.3.0/26", "10.196.0.0/18"] # GKE nodes + Pod CIDR
  target_tags   = [local.tag_pan_vm]
  allow {
    protocol = "tcp"
    ports    = ["8441", "8081"]
  }
  log_config { metadata = "INCLUDE_ALL_METADATA" }
}

# ------------------------------------------------------------------------------
# 4. Artifact Registry, GCS Binary Staging Bucket & Secret Manager API Key
# ------------------------------------------------------------------------------
resource "google_artifact_registry_repository" "repo" {
  location      = var.region
  repository_id = "pan-dag-poc"
  description   = "Container images for pan-dag-controller and wait-for-fw"
  format        = "DOCKER"
  depends_on    = [google_project_service.apis]
}

resource "google_storage_bucket" "artifacts" {
  name                        = local.bucket_name
  location                    = var.region
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  force_destroy               = true
  depends_on                  = [google_project_service.apis]
}

resource "random_password" "pan_api_key" {
  length  = 32
  special = false
}

resource "google_secret_manager_secret" "pan_api_key" {
  secret_id = "pan-sim-xml-api-key"
  replication {
    auto {}
  }
  depends_on = [google_project_service.apis]
}

resource "google_secret_manager_secret_version" "pan_api_key" {
  secret      = google_secret_manager_secret.pan_api_key.id
  secret_data = random_password.pan_api_key.result
}

# ------------------------------------------------------------------------------
# 5. Dedicated Least-Privilege Service Accounts (zero downloadable JSON keys)
# ------------------------------------------------------------------------------
resource "google_service_account" "pan_sim" {
  account_id   = "sa-pan-sim"
  display_name = "Simulated PAN-OS HA VM Service Account"
  depends_on   = [google_project_service.apis]
}

resource "google_storage_bucket_iam_member" "pan_sim_bucket_viewer" {
  bucket = google_storage_bucket.artifacts.name
  role   = "roles/storage.objectViewer"
  member = "serviceAccount:${google_service_account.pan_sim.email}"
}

resource "google_secret_manager_secret_iam_member" "pan_sim_secret_accessor" {
  secret_id = google_secret_manager_secret.pan_api_key.id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.pan_sim.email}"
}

resource "google_project_iam_member" "pan_sim_logging" {
  project = var.project_id
  role    = "roles/logging.logWriter"
  member  = "serviceAccount:${google_service_account.pan_sim.email}"
}

resource "google_service_account" "gke_nodes" {
  account_id   = "sa-gke-nodes"
  display_name = "GKE PoC Node Service Account"
  depends_on   = [google_project_service.apis]
}

resource "google_project_iam_member" "gke_node_default" {
  project = var.project_id
  role    = "roles/container.defaultNodeServiceAccount"
  member  = "serviceAccount:${google_service_account.gke_nodes.email}"
}

resource "google_artifact_registry_repository_iam_member" "gke_ar_reader" {
  location   = var.region
  repository = google_artifact_registry_repository.repo.name
  role       = "roles/artifactregistry.reader"
  member     = "serviceAccount:${google_service_account.gke_nodes.email}"
}

# Allow operator to open IAP TCP tunnels & OS Login sessions to the private VMs.
resource "google_project_iam_member" "operator_iap" {
  project = var.project_id
  role    = "roles/iap.tunnelResourceAccessor"
  member  = var.operator_member
}

resource "google_project_iam_member" "operator_oslogin" {
  project = var.project_id
  role    = "roles/compute.osAdminLogin"
  member  = var.operator_member
}

# ------------------------------------------------------------------------------
# 6. Two Zonal Shielded GCE VMs Running Distributed mock-panos (NO public IPs,
#    NO can_ip_forward override needed, OS Login enabled, Secret Manager auth)
# ------------------------------------------------------------------------------
locals {
  pan_nodes = {
    a = {
      name         = local.pa_a_name
      zone         = var.zone_a
      ip           = local.pa_a_ip
      peer_name    = local.pa_b_name
      peer_url     = "http://${local.pa_b_ip}:8441"
      initial_role = "active"
    }
    b = {
      name         = local.pa_b_name
      zone         = var.zone_b
      ip           = local.pa_b_ip
      peer_name    = local.pa_a_name
      peer_url     = "http://${local.pa_a_ip}:8441"
      initial_role = "passive"
    }
  }
}

resource "google_compute_address" "pan_ip" {
  for_each     = local.pan_nodes
  name         = "ip-${each.value.name}"
  region       = var.region
  subnetwork   = google_compute_subnetwork.pan_nva.id
  address_type = "INTERNAL"
  address      = each.value.ip
}

resource "google_compute_instance" "pan_vm" {
  for_each     = local.pan_nodes
  name         = each.value.name
  zone         = each.value.zone
  machine_type = var.pan_vm_machine_type
  tags         = [local.tag_pan_vm]
  # Control-plane XML-API + health-check mode: no vmCanIpForward override needed.
  can_ip_forward = false

  boot_disk {
    initialize_params {
      image = "debian-cloud/debian-12"
      size  = 15
      type  = "pd-balanced"
    }
  }

  network_interface {
    subnetwork = google_compute_subnetwork.pan_nva.id
    network_ip = google_compute_address.pan_ip[each.key].address
    # Intentionally omit access_config {} to satisfy constraints/compute.vmExternalIpAccess.
  }

  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }

  metadata = {
    enable-oslogin = "TRUE"
    startup-script = <<-EOT
      #!/usr/bin/env bash
      set -euo pipefail
      id -u panos >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin panos
      install -d -o panos -g panos -m 0750 /opt/mock-panos
      install -d -o root  -g panos -m 0750 /etc/mock-panos

      cat >/usr/local/bin/start-mock-panos.sh <<'SCRIPT'
      #!/usr/bin/env bash
      set -euo pipefail
      if [[ ! -x /opt/mock-panos/mock-panos ]]; then
        gcloud storage cp "gs://${local.bucket_name}/mock-panos" /opt/mock-panos/mock-panos.tmp
        chmod 0755 /opt/mock-panos/mock-panos.tmp
        mv /opt/mock-panos/mock-panos.tmp /opt/mock-panos/mock-panos
      fi
      API_KEY="$(gcloud secrets versions access latest --secret=${google_secret_manager_secret.pan_api_key.secret_id} --project=${var.project_id})"
      export PAN_API_KEY="$${API_KEY}"
      exec /opt/mock-panos/mock-panos \
        --mode=node \
        --name="${each.value.name}" \
        --peer-name="${each.value.peer_name}" \
        --peer-url="${each.value.peer_url}" \
        --initial-role="${each.value.initial_role}" \
        --cluster="${var.cluster_name}" \
        --api-addr="0.0.0.0:8441" \
        --health-addr="0.0.0.0:8081" \
        --api-latency="${var.pan_api_latency}"
      SCRIPT
      chmod 0755 /usr/local/bin/start-mock-panos.sh

      cat >/etc/systemd/system/mock-panos.service <<'UNIT'
      [Unit]
      Description=Simulated PAN-OS VM-Series HA Node (${each.value.name})
      After=network-online.target
      Wants=network-online.target

      [Service]
      Type=simple
      User=panos
      Group=panos
      Environment=HOME=/tmp
      Environment=CLOUDSDK_CONFIG=/tmp/gcloud-panos
      ExecStart=/usr/local/bin/start-mock-panos.sh
      Restart=always
      RestartSec=5
      NoNewPrivileges=true

      [Install]
      WantedBy=multi-user.target
      UNIT

      systemctl daemon-reload
      systemctl enable --now mock-panos.service
    EOT
  }

  service_account {
    email  = google_service_account.pan_sim.email
    scopes = ["https://www.googleapis.com/auth/cloud-platform"]
  }

  depends_on = [
    google_compute_router_nat.nat,
    google_storage_bucket_iam_member.pan_sim_bucket_viewer,
    google_secret_manager_secret_iam_member.pan_sim_secret_accessor,
    google_secret_manager_secret_version.pan_api_key,
  ]
}

# ------------------------------------------------------------------------------
# 7. Real GCP Internal Passthrough NLB for Active/Standby HA Failover
#    • 2 separate zonal UMIGs (pa-01a Primary, pa-01b Failover Backup)
#    • 1s/1s HTTP health check on /_ha/healthz:8081 (200=Active, 503=Passive)
#    • failover_ratio=1.0, drop_traffic_if_unhealthy=true, NEVER_PERSIST, CLIENT_IP_PROTO
# ------------------------------------------------------------------------------
resource "google_compute_instance_group" "pa_a" {
  name      = "uig-${local.pa_a_name}"
  zone      = var.zone_a
  network   = google_compute_network.vpc.id
  instances = [google_compute_instance.pan_vm["a"].self_link]
}

resource "google_compute_instance_group" "pa_b" {
  name      = "uig-${local.pa_b_name}"
  zone      = var.zone_b
  network   = google_compute_network.vpc.id
  instances = [google_compute_instance.pan_vm["b"].self_link]
}

resource "google_compute_region_health_check" "pan_ilb_hc" {
  name                = "hlthc-pan-ilb-01"
  region              = var.region
  check_interval_sec  = 1
  timeout_sec         = 1
  healthy_threshold   = 2
  unhealthy_threshold = 2

  http_health_check {
    port         = 8081
    request_path = "/_ha/healthz"
  }

  depends_on = [google_project_service.apis]
}

resource "google_compute_region_backend_service" "pan_ilb" {
  name                  = "bksvc-pan-ilb-01"
  region                = var.region
  network               = google_compute_network.vpc.id
  load_balancing_scheme = "INTERNAL"
  protocol              = "TCP"
  health_checks         = [google_compute_region_health_check.pan_ilb_hc.id]
  session_affinity      = "CLIENT_IP_PROTO"

  # Note: connection_tracking_policy (tracking_mode=PER_CONNECTION,
  # connection_persistence_on_unhealthy_backends=NEVER_PERSIST) is beta-only in
  # the Terraform Google provider, so deploy.sh applies it via gcloud update
  # immediately after `terraform apply` (keeping this stack on the single GA provider).

  failover_policy {
    failover_ratio                       = 1.0
    drop_traffic_if_unhealthy            = true
    disable_connection_drain_on_failover = true
  }

  backend {
    group          = google_compute_instance_group.pa_a.id
    balancing_mode = "CONNECTION"
    failover       = false
  }

  backend {
    group          = google_compute_instance_group.pa_b.id
    balancing_mode = "CONNECTION"
    failover       = true
  }
}

resource "google_compute_address" "ilb_ip" {
  name         = "ip-lb-pan-ilb-01"
  region       = var.region
  subnetwork   = google_compute_subnetwork.pan_nva.id
  address_type = "INTERNAL"
  address      = local.ilb_ip
}

resource "google_compute_forwarding_rule" "pan_ilb" {
  name                  = "fwdr-pan-ilb-01"
  region                = var.region
  network               = google_compute_network.vpc.id
  subnetwork            = google_compute_subnetwork.pan_nva.id
  load_balancing_scheme = "INTERNAL"
  ip_protocol           = "TCP"
  all_ports             = true
  ip_address            = google_compute_address.ilb_ip.address
  backend_service       = google_compute_region_backend_service.pan_ilb.id
  allow_global_access   = true
}

# ------------------------------------------------------------------------------
# 8. Zonal GKE Standard Cluster (Dataplane V2, --disable-default-snat, Private
#    Shielded Nodes, Workload Identity, 2x e2-standard-2)
# ------------------------------------------------------------------------------
resource "google_container_cluster" "gke" {
  name     = var.cluster_name
  location = var.zone_a

  network    = google_compute_network.vpc.id
  subnetwork = google_compute_subnetwork.gke_nodes.id

  deletion_protection      = false
  remove_default_node_pool = true
  initial_node_count       = 1

  # Org policies may enforce constraints/compute.requireShieldedVm even on the temporary
  # default-pool VM created before remove_default_node_pool deletes it.
  node_config {
    machine_type    = var.gke_machine_type
    disk_type       = "pd-standard"
    disk_size_gb    = 40
    service_account = google_service_account.gke_nodes.email
    oauth_scopes    = ["https://www.googleapis.com/auth/cloud-platform"]
    shielded_instance_config {
      enable_secure_boot          = true
      enable_integrity_monitoring = true
    }
  }

  # Dataplane V2 (Cilium/eBPF) — Pod IPs preserved outbound.
  datapath_provider = "ADVANCED_DATAPATH"
  default_snat_status {
    disabled = true
  }

  release_channel {
    channel = "REGULAR"
  }

  ip_allocation_policy {
    cluster_secondary_range_name  = "pods-default"
    services_secondary_range_name = "services"
  }

  private_cluster_config {
    enable_private_nodes    = true
    enable_private_endpoint = false
    master_ipv4_cidr_block  = "172.16.0.0/28"
  }

  workload_identity_config {
    workload_pool = "${var.project_id}.svc.id.goog"
  }

  enable_shielded_nodes = true

  logging_config {
    enable_components = ["SYSTEM_COMPONENTS", "WORKLOADS"]
  }
  monitoring_config {
    enable_components = ["SYSTEM_COMPONENTS"]
  }

  lifecycle {
    ignore_changes = [node_config]
  }

  depends_on = [
    google_project_service.apis,
    google_compute_router_nat.nat,
    google_project_iam_member.gke_node_default,
  ]
}

resource "google_container_node_pool" "primary" {
  name       = "np-system-01"
  location   = var.zone_a
  cluster    = google_container_cluster.gke.name
  node_count = var.gke_node_count

  node_config {
    machine_type    = var.gke_machine_type
    disk_type       = "pd-standard"
    disk_size_gb    = 40
    service_account = google_service_account.gke_nodes.email
    oauth_scopes    = ["https://www.googleapis.com/auth/cloud-platform"]
    tags            = [local.tag_gke_node]

    shielded_instance_config {
      enable_secure_boot          = true
      enable_integrity_monitoring = true
    }

    workload_metadata_config {
      mode = "GKE_METADATA"
    }

    metadata = {
      disable-legacy-endpoints = "true"
    }
  }

  depends_on = [google_artifact_registry_repository_iam_member.gke_ar_reader]
}
