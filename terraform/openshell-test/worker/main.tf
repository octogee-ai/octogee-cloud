terraform {
  required_providers {
    external = {
      source  = "hashicorp/external"
      version = "~> 2.3.5"
    }
    google = {
      source  = "hashicorp/google"
      version = "~> 7.40.0"
    }
  }
}

variable "project_id" { type = string }
variable "project_number" {
  type    = string
  default = null
}
variable "region" { type = string }
variable "network" { type = string }
variable "pod_cidr" { type = string }
variable "subnetwork_self_link" { type = string }
variable "disk_reader_role" {
  type    = string
  default = null
}
variable "instance_reader_role" {
  type    = string
  default = null
}
variable "worker_id" { type = string }
variable "worker" { type = any }

locals {
  id = var.worker_id
  w = merge({
    provision                   = false, discarded = false, state_disk_id = null, initial_boot = false,
    recover_missing             = false, detach_state = false, quarantine_missing = false,
    drained_instance_id         = null, maintenance = false, retired_removed = false,
    retired                     = false, boot_generation = null, additional_boots = {}, promotion = null,
    expected_address            = null, retained_boot_disk_id = null, zone = "us-central1-a",
    previous_bootstrap_versions = [], state_gib = 20
  }, var.worker)
  extra_boots    = local.is_active ? { for g, b in local.w.additional_boots : g => merge({ retained_boot_disk_id = null }, b) } : {}
  is_active      = local.w.provision
  is_established = local.is_active && !local.w.initial_boot
  is_present     = local.is_active && !local.w.quarantine_missing && !local.w.retired_removed
  is_live        = local.is_established && !local.w.retired && !local.w.maintenance && !local.w.recover_missing
  is_attached    = local.is_established && !local.w.retired && !local.w.recover_missing && !local.w.detach_state
  is_promoted    = local.is_active && local.w.promotion != null
  generations    = local.is_active ? setunion(local.w.previous_bootstrap_versions, [local.w.bootstrap_version]) : toset([])
  bootstrap_path = "projects/${var.project_id}/secrets/${local.w.bootstrap_secret_id}-g${local.w.bootstrap_version}/versions/1"
  boot_image     = local.w.boot_generation == null ? local.w.image_id : local.w.additional_boots[local.w.boot_generation].image_id
  worker_labels  = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" }
  selected_boot  = local.w.boot_generation == null ? "openshell-test-${local.id}-boot" : "os-generation-${local.id}-${local.w.boot_generation}"
  boot_disk_id   = local.is_active ? tostring(local.w.boot_generation == null ? google_compute_disk.boot[0].disk_id : google_compute_disk.additional[local.w.boot_generation].disk_id) : null
  apply_zone     = local.is_active ? (timestamp() != "" ? local.w.zone : null) : null
  worker_route = try(alltrue([for observed in [google_compute_instance.worker[0], data.google_compute_instance.promoted[0]] :
    observed.instance_id == local.w.promotion.instance_id &&
    observed.current_status == "RUNNING" &&
    observed.metadata["octogee-worker-id"] == local.id &&
    observed.metadata["octogee-worker-realm"] == local.w.realm &&
    observed.metadata["octogee-state-disk-id"] == local.w.state_disk_id &&
    observed.metadata["octogee-worker-mode"] == "workspace-only" &&
    observed.metadata["octogee-boot-image-id"] == local.boot_image &&
    observed.metadata["octogee-bootstrap-version"] == local.bootstrap_path &&
    observed.network_interface[0].network_ip == local.w.expected_address &&
    observed.network_interface[0].network_ip == google_compute_address.worker.address
    ]), false) ? {
    address = google_compute_instance.worker[0].network_interface[0].network_ip
    realm   = google_compute_instance.worker[0].metadata["octogee-worker-realm"]
  } : null
}

data "google_compute_instance" "promoted" {
  count   = local.is_promoted ? 1 : 0
  project = var.project_id
  name    = "openshell-test-${local.id}"
  zone    = local.w.zone
  lifecycle {
    postcondition {
      condition = try(self.metadata["octogee-state-disk-id"] == local.w.state_disk_id && self.metadata["octogee-bootstrap-version"] == local.bootstrap_path &&
      self.metadata["octogee-boot-image-id"] == local.boot_image, false)
      error_message = "Withdraw promotion before changing boot images or rotating credentials. Restart and qualify the live version before promoting again."
    }
  }
}

resource "terraform_data" "established" {
  count            = local.is_established ? 1 : 0
  triggers_replace = local.w.state_disk_id
  lifecycle { prevent_destroy = true }
}

data "google_compute_instance" "stopping" {
  count   = local.is_established && !local.w.recover_missing && !local.w.retired_removed ? 1 : 0
  project = var.project_id
  name    = "openshell-test-${local.id}"
  zone    = local.w.zone
  lifecycle {
    postcondition {
      condition = try(
        (!local.is_live || try(self.metadata["octogee-maintenance"], "") != "true" || self.current_status == "TERMINATED") &&
        (!local.w.detach_state || length(self.attached_disk) == 0) &&
        (!local.w.retired || (self.current_status == "TERMINATED" && length(self.attached_disk) == 0 &&
          try(self.metadata["octogee-route"], "") == "withdrawn" && try(self.metadata["octogee-maintenance"], "") == "true" &&
        (!self.deletion_protection || try(self.metadata["octogee-retired"], "") == "true"))) &&
        (!local.w.maintenance || (try(self.metadata["octogee-route"], "") == "withdrawn" && self.instance_id == local.w.drained_instance_id)) &&
        (try(self.metadata["octogee-bootstrap-version"], "") == local.bootstrap_path ||
          (!local.w.maintenance && !local.w.retired && self.current_status == "TERMINATED" && !self.deletion_protection &&
        try(self.metadata["octogee-maintenance"], "") == "true" && try(self.metadata["octogee-route"], "") == "withdrawn")) &&
        self.metadata["octogee-worker-id"] == local.id &&
        self.metadata["octogee-worker-realm"] == local.w.realm &&
        self.metadata["octogee-boot-image-id"] == local.boot_image &&
        endswith(self.boot_disk[0].source, "/disks/${local.selected_boot}") &&
        (try(self.metadata["octogee-maintenance"], "") != "true" || try(self.metadata["octogee-route"], "") == "withdrawn") &&
        (length(self.attached_disk) == 0 || (length(self.attached_disk) == 1 &&
      endswith(self.attached_disk[0].source, "/disks/openshell-test-${local.id}-state"))), false)
      error_message = "Stop the existing worker without replacing disks. Confirm termination before retiring it."
    }
  }
}

data "google_compute_disk" "absent" {
  count   = local.is_active && local.w.retired_removed ? 1 : 0
  project = var.project_id
  name    = local.selected_boot
  zone    = local.w.zone
  lifecycle {
    postcondition {
      condition     = length(self.users) == 0 && tostring(self.disk_id) == local.boot_disk_id && length(data.google_compute_disk.initialized[0].users) == 0
      error_message = "Verify both disks are detached before recording a removed VM."
    }
  }
}

data "google_compute_disk" "absent_unselected" {
  for_each = local.is_active && local.w.retired_removed ? merge(
    local.w.boot_generation != null ? { _base = "openshell-test-${local.id}-boot" } : {},
    { for g, _ in local.extra_boots : g => "os-generation-${local.id}-${g}" if local.w.boot_generation != g }
  ) : {}
  project = var.project_id
  name    = each.value
  zone    = local.w.zone
  lifecycle {
    postcondition {
      condition     = length(self.users) == 0 && tostring(self.disk_id) == tostring(each.key == "_base" ? google_compute_disk.boot[0].disk_id : google_compute_disk.additional[each.key].disk_id)
      error_message = "Verify every managed boot disk is detached before recording a removed VM."
    }
  }
}

data "google_service_account" "retired" {
  count      = length(data.google_compute_disk.absent)
  project    = var.project_id
  account_id = "os-test-${local.id}"
  lifecycle {
    postcondition {
      condition     = self.disabled && self.display_name == "Retired OpenShell worker ${local.id}"
      error_message = "Complete retirement before recording a missing VM."
    }
  }
}

resource "terraform_data" "removed" {
  depends_on = [data.google_compute_disk.absent, data.google_compute_disk.absent_unselected, data.google_service_account.retired]
  count      = local.is_active && local.w.retired_removed ? 1 : 0
  input      = local.id
  lifecycle { prevent_destroy = true }
}

data "google_compute_instance" "retiring" {
  count   = local.is_present && local.w.retired ? 1 : 0
  project = var.project_id
  zone    = local.apply_zone
  name    = "openshell-test-${local.id}"
  lifecycle {
    postcondition {
      condition = try(self.instance_id == terraform_data.vm_identity[0].input &&
        self.current_status == "TERMINATED" && length(self.attached_disk) == 0 &&
      self.metadata["octogee-maintenance"] == "true" && self.metadata["octogee-route"] == "withdrawn", false)
      error_message = "Recheck that retirement is still safe at apply."
    }
  }
}

resource "terraform_data" "retirement" {
  count      = local.is_active && local.w.retired ? 1 : 0
  depends_on = [data.google_compute_instance.stopping, data.google_compute_instance.retiring, terraform_data.removed]
  input      = local.id
  lifecycle { prevent_destroy = true }
}

data "google_compute_image" "worker" {
  count   = !local.w.discarded && local.w.retained_boot_disk_id == null ? 1 : 0
  project = var.project_id
  name    = local.w.image_name
  lifecycle {
    postcondition {
      condition     = tostring(self.image_id) == local.w.image_id && alltrue([for k, v in local.worker_labels : try(self.labels[k], null) == v])
      error_message = "Expected the individually pinned TEST OpenShell 0.1.12 workspace-only image."
    }
  }
}

data "google_compute_disk" "retained_boot" {
  count   = local.is_active && local.w.retained_boot_disk_id != null ? 1 : 0
  project = var.project_id
  zone    = local.w.zone
  name    = "openshell-test-${local.id}-boot"
  lifecycle {
    postcondition {
      condition = ((!local.w.recover_missing || length(self.users) == 0 ||
        (local.w.boot_generation == null && !local.w.quarantine_missing && try(endswith(one(self.users), "/projects/${var.project_id}/zones/${local.w.zone}/instances/openshell-test-${local.id}"), false))) &&
        tostring(self.disk_id) == local.w.retained_boot_disk_id &&
        tostring(self.source_image_id) == local.w.image_id &&
      alltrue([for k, v in local.worker_labels : try(self.labels[k], null) == v]))
      error_message = "Check retained boot ID, source and labels. Only the selected recovery disk may already be attached to the expected replacement."
    }
  }
}

resource "terraform_data" "worker_identity" {
  triggers_replace = [local.id, local.w.realm, local.w.zone, local.w.image_name, local.w.image_id, local.w.bootstrap_secret_id]
  lifecycle { prevent_destroy = true }
}

resource "terraform_data" "discarded" {
  count = local.w.discarded ? 1 : 0
  input = local.id
  lifecycle { prevent_destroy = true }
}

resource "google_service_account" "worker" {
  depends_on      = [terraform_data.retirement, terraform_data.recovery_attempt]
  count           = local.is_active ? 1 : 0
  project         = var.project_id
  account_id      = "os-test-${local.id}"
  display_name    = local.w.retired ? "Retired OpenShell worker ${local.id}" : "OpenShell TEST worker ${local.id}"
  disabled        = local.w.retired || local.w.quarantine_missing
  deletion_policy = "PREVENT"
  lifecycle { prevent_destroy = true }
}

data "google_secret_manager_secret_version" "bootstrap" {
  count             = local.is_live ? 1 : 0
  project           = var.project_id
  secret            = "${local.w.bootstrap_secret_id}-g${local.w.bootstrap_version}"
  fetch_secret_data = false
  lifecycle {
    postcondition {
      condition     = self.version == "1" && self.enabled
      error_message = "Use a new generation secret with exactly one enabled first version."
    }
  }
}

resource "terraform_data" "bootstrap_generation" {
  for_each = toset([for n in local.generations : "${local.id}/${n}"])
  input    = each.key
  lifecycle { prevent_destroy = true }
}

resource "google_secret_manager_secret_iam_member" "bootstrap" {
  count     = local.is_live ? 1 : 0
  project   = var.project_id
  secret_id = "${local.w.bootstrap_secret_id}-g${local.w.bootstrap_version}"
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.worker[0].email}"
  condition {
    title      = "only-first-version"
    expression = "resource.name == 'projects/${var.project_number}/secrets/${local.w.bootstrap_secret_id}-g${local.w.bootstrap_version}/versions/1'"
  }
  depends_on = [terraform_data.bootstrap_generation, data.google_compute_instance.started, data.google_compute_disk.started, data.google_compute_disk.boot_attached, terraform_data.established, data.google_secret_manager_secret_version.bootstrap, google_compute_address.worker, terraform_data.retirement]
}

resource "google_compute_address" "worker" {
  project      = var.project_id
  name         = "openshell-test-${local.id}"
  region       = var.region
  address_type = "INTERNAL"
  subnetwork   = var.subnetwork_self_link
  lifecycle {
    prevent_destroy = true
    postcondition {
      condition     = try(cidrhost("${self.address}/20", 0) == "10.128.0.0", false) && (!local.w.provision || self.address == local.w.expected_address)
      error_message = "Reserve addresses first and pin the worker certificate IP SAN in expected_address before provisioning."
    }
  }
}

data "google_compute_instance" "started" {
  count      = local.is_live ? 1 : 0
  project    = var.project_id
  zone       = local.apply_zone
  name       = "openshell-test-${local.id}"
  depends_on = [google_compute_instance.worker]
  lifecycle {
    postcondition {
      condition = try(self.instance_id == terraform_data.vm_identity[0].input && self.current_status == "RUNNING" &&
        self.metadata["octogee-maintenance"] == "false" &&
        self.metadata["octogee-state-disk-id"] == local.w.state_disk_id &&
        self.metadata["octogee-offline"] == "${self.instance_id}:${local.w.state_disk_id}" &&
        length(self.tags) == 0 && endswith(one(self.boot_disk).source, "/disks/${local.selected_boot}") &&
        one(self.attached_disk).mode == "READ_WRITE" && one(self.attached_disk).device_name == "openshell-state" &&
      endswith(one(self.attached_disk).source, "/disks/openshell-test-${local.id}-state"), false)
      error_message = "Verify maintenance is cleared and the running instance, offline binding and writable device agree before restoring access."
    }
  }
}

data "google_compute_disk" "started" {
  count      = local.is_live ? 1 : 0
  project    = var.project_id
  zone       = local.apply_zone
  name       = "openshell-test-${local.id}-state"
  depends_on = [google_compute_instance.worker]
  lifecycle {
    postcondition {
      condition     = try(tostring(self.disk_id) == local.w.state_disk_id && endswith(one(self.users), "/projects/${var.project_id}/zones/${local.w.zone}/instances/openshell-test-${local.id}"), false)
      error_message = "Verify the running worker still owns the same disk before granting bootstrap."
    }
  }
}

# Permanent denies must never wait for disk attachment, handoff or activation.
resource "google_compute_firewall" "deny" {
  for_each                = local.is_active ? toset(["ingress", "egress"]) : toset([])
  project                 = var.project_id
  network                 = var.network
  name                    = "openshell-test-worker-deny-${each.key}-${local.id}"
  direction               = upper(each.key)
  priority                = 1
  target_service_accounts = [google_service_account.worker[0].email]
  source_ranges           = each.key == "ingress" ? ["0.0.0.0/0"] : null
  destination_ranges      = each.key == "egress" ? ["0.0.0.0/0"] : null
  deny { protocol = "all" }
}

module "allow" {
  source                = "./allow"
  count                 = local.is_live ? 1 : 0
  project_id            = var.project_id
  network               = var.network
  pod_cidr              = var.pod_cidr
  worker_id             = local.id
  zone                  = local.w.zone
  state_disk_id         = local.w.state_disk_id
  state_disk_name       = google_compute_disk.state.name
  selected_boot         = local.selected_boot
  boot_image_id         = local.boot_image
  boot_disk_id          = local.boot_disk_id
  service_account_email = google_service_account.worker[0].email
  disk_reader_role      = var.disk_reader_role
  vm_identity           = terraform_data.vm_identity[0].input
  stopping_maintenance  = try(data.google_compute_instance.stopping[0].metadata["octogee-maintenance"], "")
  deny_rule_ids         = [for r in google_compute_firewall.deny : r.id]
}

resource "google_compute_disk" "boot" {
  count           = local.is_active ? 1 : 0
  project         = var.project_id
  zone            = local.w.zone
  name            = "openshell-test-${local.id}-boot"
  image           = local.w.retained_boot_disk_id == null ? data.google_compute_image.worker[0].self_link : null
  type            = "pd-balanced"
  deletion_policy = "PREVENT"
  labels          = local.worker_labels
  lifecycle {
    prevent_destroy = true
    ignore_changes  = [image]
    postcondition {
      condition     = tostring(self.source_image_id) == local.w.image_id && (local.w.retained_boot_disk_id == null ? true : tostring(self.disk_id) == tostring(data.google_compute_disk.retained_boot[0].disk_id))
      error_message = "Boot disk origin changed. Do not attach this disk to a worker."
    }
  }
}

resource "google_compute_disk" "state" {
  project         = var.project_id
  zone            = local.w.zone
  name            = "openshell-test-${local.id}-state"
  type            = "pd-balanced"
  size            = local.w.state_gib
  labels          = merge(local.worker_labels, { realm = local.w.realm })
  deletion_policy = "PREVENT"
  lifecycle { prevent_destroy = true }
}

data "google_compute_disk" "initialized" {
  count   = local.is_active ? 1 : 0
  project = var.project_id
  zone    = local.w.zone
  name    = "openshell-test-${local.id}-state"
  lifecycle {
    postcondition {
      condition     = tostring(self.disk_id) == local.w.state_disk_id && (!local.w.recover_missing || length(self.users) == 0)
      error_message = "Recovery requires an unattached, offline-verified state disk with the recorded ID."
    }
  }
}

data "google_compute_image" "additional" {
  for_each = { for generation, b in local.extra_boots : generation => b if b.retained_boot_disk_id == null }
  project  = var.project_id
  name     = each.value.image_name
  lifecycle {
    postcondition {
      condition     = tostring(self.image_id) == each.value.image_id && alltrue([for k, v in local.worker_labels : try(self.labels[k], null) == v])
      error_message = "Replacement boot image identity or labels changed."
    }
  }
}

data "google_compute_disk" "retained_additional" {
  for_each = { for generation, b in local.extra_boots : generation => b if b.retained_boot_disk_id != null }
  project  = var.project_id
  zone     = local.w.zone
  name     = "os-generation-${local.id}-${each.key}"
  lifecycle {
    postcondition {
      condition = ((!local.w.recover_missing || length(self.users) == 0 ||
        (local.w.boot_generation == each.key && !local.w.quarantine_missing && try(endswith(one(self.users), "/projects/${var.project_id}/zones/${local.w.zone}/instances/openshell-test-${local.id}"), false))) &&
        tostring(self.disk_id) == each.value.retained_boot_disk_id &&
        tostring(self.source_image_id) == each.value.image_id &&
      alltrue([for k, v in local.worker_labels : try(self.labels[k], null) == v]))
      error_message = "Check retained generation ID, source and labels. Only the selected recovery disk may already be attached to the expected replacement."
    }
  }
}

resource "google_compute_disk" "additional" {
  for_each        = local.extra_boots
  project         = var.project_id
  zone            = local.w.zone
  name            = "os-generation-${local.id}-${each.key}"
  image           = each.value.retained_boot_disk_id == null ? data.google_compute_image.additional[each.key].self_link : null
  type            = "pd-balanced"
  labels          = local.worker_labels
  deletion_policy = "PREVENT"
  lifecycle {
    prevent_destroy = true
    ignore_changes  = [image]
    postcondition {
      condition     = tostring(self.source_image_id) == each.value.image_id && (each.value.retained_boot_disk_id == null ? true : tostring(self.disk_id) == tostring(data.google_compute_disk.retained_additional[each.key].disk_id))
      error_message = "Replacement boot disk origin changed."
    }
  }
}

resource "terraform_data" "boot_identity" {
  for_each         = merge(local.is_active ? { (local.id) = google_compute_disk.boot[0] } : {}, { for g, d in google_compute_disk.additional : "${local.id}/${g}" => d })
  triggers_replace = tostring(each.value.disk_id)
  lifecycle { prevent_destroy = true }
}

resource "google_compute_instance_iam_member" "identity" {
  depends_on    = [data.google_compute_instance.started, data.google_compute_disk.started]
  count         = local.is_live ? 1 : 0
  project       = var.project_id
  zone          = local.w.zone
  instance_name = google_compute_instance.worker[0].name
  role          = var.instance_reader_role
  member        = "serviceAccount:${google_service_account.worker[0].email}"
  lifecycle {
    replace_triggered_by = [google_compute_instance.worker[0].instance_id]
  }
}

data "google_compute_disk" "boot_attached" {
  count      = local.is_present ? 1 : 0
  project    = var.project_id
  zone       = local.w.zone
  name       = local.selected_boot
  depends_on = [google_compute_instance.worker]
  lifecycle {
    postcondition {
      condition = try(tostring(self.disk_id) == local.boot_disk_id &&
        tostring(self.source_image_id) == local.boot_image &&
      endswith(one(self.users), "/projects/${var.project_id}/zones/${local.w.zone}/instances/openshell-test-${local.id}"), false)
      error_message = "Verify the attached boot generation, numeric disk ID, source image and sole VM before granting access."
    }
  }
}

data "google_compute_instance" "before_activation" {
  count   = local.is_attached ? 1 : 0
  project = var.project_id
  name    = "openshell-test-${local.id}"
  zone    = local.w.zone
  lifecycle {
    postcondition {
      condition = try(self.metadata["octogee-state-disk-id"] == local.w.state_disk_id &&
        (try(self.metadata["octogee-offline"], "") == "${self.instance_id}:${local.w.state_disk_id}" ||
        (local.w.maintenance && self.instance_id == local.w.drained_instance_id && self.current_status == "TERMINATED" && self.metadata["octogee-maintenance"] == "true" && self.metadata["octogee-route"] == "withdrawn")) &&
        (local.w.maintenance || try(self.metadata["octogee-maintenance"], "") != "true" || self.current_status == "TERMINATED") &&
        one(self.attached_disk).mode == "READ_WRITE" &&
        one(self.attached_disk).device_name == "openshell-state" &&
      endswith(one(self.attached_disk).source, "/disks/openshell-test-${local.id}-state"), false)
      error_message = "Verify attachment in stopped, isolated maintenance before activation."
    }
  }
}

resource "terraform_data" "vm_identity" {
  count = length(data.google_compute_instance.stopping)
  input = data.google_compute_instance.stopping[0].instance_id
  lifecycle {
    ignore_changes = [input]
    postcondition {
      condition     = self.input == data.google_compute_instance.stopping[0].instance_id
      error_message = "Worker instance changed. Quarantine and recover first."
    }
  }
}

data "google_compute_instance" "detached" {
  count      = local.is_present && (local.w.retired || local.w.detach_state) ? 1 : 0
  project    = var.project_id
  zone       = local.apply_zone
  name       = "openshell-test-${local.id}"
  depends_on = [google_compute_instance.worker]
  lifecycle {
    postcondition {
      condition     = self.current_status == "TERMINATED" && length(self.attached_disk) == 0 && self.instance_id == terraform_data.vm_identity[0].input
      error_message = "Confirm termination and detachment after the VM update."
    }
  }
}

data "google_compute_instance" "isolated" {
  count      = local.is_attached && local.w.maintenance ? 1 : 0
  project    = var.project_id
  zone       = local.w.zone
  name       = "openshell-test-${local.id}"
  depends_on = [google_compute_instance.worker]
  lifecycle {
    postcondition {
      condition = try(self.current_status == "TERMINATED" && self.instance_id == local.w.drained_instance_id &&
        one(self.attached_disk).device_name == "openshell-state" && one(self.attached_disk).mode == "READ_WRITE" &&
      endswith(one(self.attached_disk).source, "/disks/openshell-test-${local.id}-state"), false)
      error_message = "Verify independent offline attachment while the isolated instance is stopped."
    }
  }
}

data "google_compute_disk" "attached" {
  count   = local.is_attached ? 1 : 0
  project = var.project_id
  zone    = local.w.zone
  name    = "openshell-test-${local.id}-state"
  lifecycle {
    postcondition {
      condition = try(tostring(self.disk_id) == local.w.state_disk_id && length(self.users) == 1 &&
      endswith(one(self.users), "/projects/${var.project_id}/zones/${local.w.zone}/instances/openshell-test-${local.id}"), false)
      error_message = "Attached TEST disk was replaced after planning."
    }
  }
}

data "google_service_account" "quarantined" {
  count      = local.is_present && local.w.recover_missing ? 1 : 0
  project    = var.project_id
  account_id = "os-test-${local.id}"
}

data "external" "revocations" {
  count   = length(data.google_service_account.quarantined)
  program = ["python3", "-I", "${path.module}/../recovery.py"]
  query   = { project = var.project_id, worker = local.id, zone = local.w.zone, generations = jsonencode(local.generations), tags = jsonencode([]) }
  lifecycle {
    postcondition {
      condition     = try(self.result.isolated == "true", false)
      error_message = "Recovery requires both firewall denies and no remaining worker grants or allowances."
    }
  }
}

data "external" "apply_revocations" {
  count   = length(data.external.revocations)
  program = data.external.revocations[0].program
  query   = merge(data.external.revocations[0].query, { checked_at = timestamp() })
  lifecycle {
    postcondition {
      condition     = try(self.result.isolated == "true", false)
      error_message = "Recovery isolation changed after planning."
    }
  }
}

resource "terraform_data" "recovery_attempt" {
  depends_on = [data.external.revocations, data.external.apply_revocations]
  count      = length(data.google_service_account.quarantined)
  input = {
    disabled = data.google_service_account.quarantined[0].disabled
    boot     = local.selected_boot
    state    = local.w.state_disk_id
  }
  lifecycle {
    ignore_changes = [input]
    postcondition {
      condition     = self.input.disabled && self.input.boot == local.selected_boot && self.input.state == local.w.state_disk_id
      error_message = "Complete a separate missing-worker quarantine and confirm grant revocation first."
    }
  }
}

resource "google_compute_instance" "worker" {
  count               = local.is_present ? 1 : 0
  project             = var.project_id
  zone                = local.w.zone
  name                = "openshell-test-${local.id}"
  machine_type        = "e2-medium"
  tags                = []
  labels              = merge(local.worker_labels, { realm = local.w.realm })
  deletion_policy     = "PREVENT"
  deletion_protection = !local.w.maintenance
  desired_status      = local.w.maintenance || local.w.retired ? "TERMINATED" : "RUNNING"
  can_ip_forward      = false

  boot_disk {
    source      = local.w.boot_generation == null ? google_compute_disk.boot[0].self_link : google_compute_disk.additional[local.w.boot_generation].self_link
    auto_delete = false
  }
  network_interface {
    subnetwork = var.subnetwork_self_link
    network_ip = google_compute_address.worker.address
    stack_type = "IPV4_ONLY"
  }
  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }
  service_account {
    email  = google_service_account.worker[0].email
    scopes = ["https://www.googleapis.com/auth/cloud-platform"]
  }
  metadata = {
    block-project-ssh-keys    = "true"
    enable_oslogin            = "true"
    serial-port-enable        = "false"
    disable_legacy_endpoints  = "true"
    octogee-offline           = try("${data.google_compute_instance.before_activation[0].instance_id}:${local.w.state_disk_id}", "")
    octogee-worker-id         = local.id
    octogee-worker-realm      = local.w.realm
    octogee-maintenance       = tostring(local.w.maintenance || local.w.retired)
    octogee-retired           = tostring(local.w.retired)
    octogee-route             = local.w.promotion == null ? "withdrawn" : "published"
    octogee-worker-mode       = "workspace-only"
    octogee-state-device      = "openshell-state"
    octogee-state-disk-id     = local.w.state_disk_id
    octogee-boot-image-id     = local.boot_image
    octogee-bootstrap-version = local.bootstrap_path
  }
  lifecycle {
    ignore_changes = [attached_disk]
    precondition {
      condition     = tostring(google_compute_disk.state.disk_id) == tostring(data.google_compute_disk.initialized[0].disk_id)
      error_message = "State disk no longer matches the managed volume."
    }
    replace_triggered_by = [terraform_data.worker_identity]
  }
  depends_on = [data.google_compute_disk.attached, terraform_data.vm_identity, data.google_compute_instance.before_activation, terraform_data.boot_identity, data.google_compute_instance.stopping, google_compute_firewall.deny, module.allow, terraform_data.retirement]
}

output "address" { value = google_compute_address.worker.address }
output "state_disk" { value = { name = google_compute_disk.state.name, zone = google_compute_disk.state.zone, disk_id = tostring(google_compute_disk.state.disk_id), deletion_policy = google_compute_disk.state.deletion_policy } }
output "boot_disk" { value = local.is_active ? { disk_id = tostring(google_compute_disk.boot[0].disk_id), deletion_policy = google_compute_disk.boot[0].deletion_policy } : null }
output "additional_boot_disk_ids" { value = { for g, d in google_compute_disk.additional : "${local.id}/${g}" => tostring(d.disk_id) } }
output "instance" { value = local.is_present ? { instance_id = google_compute_instance.worker[0].instance_id, project = google_compute_instance.worker[0].project, zone = google_compute_instance.worker[0].zone, deletion_policy = google_compute_instance.worker[0].deletion_policy, deletion_protection = google_compute_instance.worker[0].deletion_protection, desired_status = google_compute_instance.worker[0].desired_status, can_ip_forward = google_compute_instance.worker[0].can_ip_forward, network_interface = [for n in google_compute_instance.worker[0].network_interface : { access_config = n.access_config, stack_type = n.stack_type, network_ip = n.network_ip }], shielded_instance_config = google_compute_instance.worker[0].shielded_instance_config, metadata = google_compute_instance.worker[0].metadata, boot_disk = [for b in google_compute_instance.worker[0].boot_disk : { source = b.source, auto_delete = b.auto_delete }] } : null }
output "route" { value = local.worker_route }
output "service_account" { value = local.is_active ? { email = google_service_account.worker[0].email, disabled = google_service_account.worker[0].disabled } : null }
output "deny_rules" { value = { for k, r in google_compute_firewall.deny : k => { name = r.name, direction = r.direction, priority = r.priority, target_service_accounts = r.target_service_accounts, source_ranges = r.source_ranges, destination_ranges = r.destination_ranges, deny = r.deny } } }
output "allow_rules" { value = length(module.allow) > 0 ? module.allow[0].allow_rules : {} }
output "disk_iam" { value = length(module.allow) > 0 ? module.allow[0].disk_iam : null }
output "instance_iam" { value = length(google_compute_instance_iam_member.identity) > 0 ? { instance_name = google_compute_instance_iam_member.identity[0].instance_name, role = google_compute_instance_iam_member.identity[0].role, member = google_compute_instance_iam_member.identity[0].member } : null }
output "bootstrap" { value = length(google_secret_manager_secret_iam_member.bootstrap) > 0 ? { secret_id = google_secret_manager_secret_iam_member.bootstrap[0].secret_id, role = google_secret_manager_secret_iam_member.bootstrap[0].role, member = google_secret_manager_secret_iam_member.bootstrap[0].member, condition = google_secret_manager_secret_iam_member.bootstrap[0].condition } : null }
output "bootstrap_secret_fetch" { value = length(data.google_secret_manager_secret_version.bootstrap) > 0 ? data.google_secret_manager_secret_version.bootstrap[0].fetch_secret_data : null }
output "attached_disk_id" { value = length(data.google_compute_disk.attached) > 0 ? tostring(data.google_compute_disk.attached[0].disk_id) : null }
output "before_activation_device" { value = length(data.google_compute_instance.before_activation) > 0 ? try(one(data.google_compute_instance.before_activation[0].attached_disk).device_name, null) : null }
output "retired" { value = length(terraform_data.retirement) > 0 }
output "discarded" { value = length(terraform_data.discarded) > 0 }
output "stopping_present" { value = length(data.google_compute_instance.stopping) > 0 }
output "image_lookup_present" { value = length(data.google_compute_image.worker) > 0 }
