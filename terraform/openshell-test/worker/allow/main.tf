terraform {
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 7.40.0"
    }
  }
}

variable "project_id" { type = string }
variable "network" { type = string }
variable "pod_cidr" { type = string }
variable "worker_id" { type = string }
variable "zone" { type = string }
variable "state_disk_id" { type = string }
variable "state_disk_name" { type = string }
variable "selected_boot" { type = string }
variable "boot_image_id" { type = string }
variable "boot_disk_id" { type = string }
variable "service_account_email" { type = string }
variable "disk_reader_role" { type = string }
variable "vm_identity" { type = string }
variable "stopping_maintenance" { type = string }
variable "deny_rule_ids" { type = list(string) }

locals {
  # timestamp() stays unknown until apply so a saved plan cannot reuse its own
  # disk and device observations.
  apply_zone = timestamp() != "" ? var.zone : null
  worker_rules = {
    ingress = { direction = "INGRESS", range = var.pod_cidr, port = "17670" }
    egress  = { direction = "EGRESS", range = "199.36.153.4/30", port = "443" }
  }
}

data "google_compute_disk" "handoff" {
  project = var.project_id
  zone    = local.apply_zone
  name    = "openshell-test-${var.worker_id}-state"
  lifecycle {
    postcondition {
      condition     = try(tostring(self.disk_id) == var.state_disk_id && endswith(one(self.users), "/projects/${var.project_id}/zones/${var.zone}/instances/openshell-test-${var.worker_id}"), false)
      error_message = "State attachment changed after plan."
    }
  }
}

# Check the immutable source and sole attachment before power or IAM.
data "google_compute_disk" "boot_handoff" {
  project = var.project_id
  zone    = local.apply_zone
  name    = var.selected_boot
  lifecycle {
    postcondition {
      condition = try(tostring(self.disk_id) == var.boot_disk_id &&
        tostring(self.source_image_id) == var.boot_image_id &&
      endswith(one(self.users), "/projects/${var.project_id}/zones/${var.zone}/instances/openshell-test-${var.worker_id}"), false)
      error_message = "Recheck the boot disk before starting the worker."
    }
  }
}

data "google_compute_instance" "handoff" {
  project = var.project_id
  zone    = local.apply_zone
  name    = "openshell-test-${var.worker_id}"
  lifecycle {
    postcondition {
      condition = try(self.instance_id == var.vm_identity &&
        self.metadata["octogee-offline"] == "${self.instance_id}:${var.state_disk_id}" &&
        length(self.tags) == 0 &&
        endswith(one(self.boot_disk).source, "/disks/${var.selected_boot}") &&
        (self.current_status == "TERMINATED" || (self.current_status == "RUNNING" &&
          try(self.metadata["octogee-maintenance"], "") == "false" &&
        var.stopping_maintenance == "false")) &&
        one(self.attached_disk).mode == "READ_WRITE" && one(self.attached_disk).device_name == "openshell-state" &&
      endswith(one(self.attached_disk).source, "/disks/openshell-test-${var.worker_id}-state"), false)
      error_message = "Recheck stopped handoff and writable device before restoring access."
    }
  }
}

# Keep each worker's allow exceptions separately revocable from permanent
# denies and independent of peer checks.
resource "google_compute_firewall" "allow" {
  for_each                = local.worker_rules
  project                 = var.project_id
  network                 = var.network
  name                    = "openshell-test-worker-${each.key}-${var.worker_id}"
  direction               = each.value.direction
  priority                = 0
  target_service_accounts = [var.service_account_email]
  source_ranges           = each.value.direction == "INGRESS" ? [each.value.range] : null
  destination_ranges      = each.value.direction == "EGRESS" ? [each.value.range] : null
  allow {
    protocol = "tcp"
    ports    = [each.value.port]
  }
  lifecycle {
    precondition {
      condition     = try(length(var.deny_rule_ids) == 2 && length(distinct(compact([for id in compact(var.deny_rule_ids) : trimspace(id)]))) == 2, false)
      error_message = "Exactly two distinct non-empty permanent deny rules must exist before enabling traffic."
    }
  }
  depends_on = [data.google_compute_disk.boot_handoff, data.google_compute_disk.handoff, data.google_compute_instance.handoff]
}

resource "google_compute_disk_iam_member" "identity" {
  depends_on = [data.google_compute_disk.boot_handoff, data.google_compute_disk.handoff, data.google_compute_instance.handoff]
  project    = var.project_id
  zone       = var.zone
  name       = var.state_disk_name
  role       = var.disk_reader_role
  member     = "serviceAccount:${var.service_account_email}"
  lifecycle {
    precondition {
      condition     = var.state_disk_name == "openshell-test-${var.worker_id}-state"
      error_message = "Disk IAM binding must target the worker's own state disk."
    }
    precondition {
      condition     = var.state_disk_name == data.google_compute_disk.handoff.name
      error_message = "Disk IAM binding must target the verified handoff state disk."
    }
  }
}

output "allow_rules" { value = { for k, r in google_compute_firewall.allow : k => { name = r.name, direction = r.direction, priority = r.priority, target_service_accounts = r.target_service_accounts, source_ranges = r.source_ranges, destination_ranges = r.destination_ranges, allow = r.allow } } }
output "disk_iam" { value = { name = google_compute_disk_iam_member.identity.name, role = google_compute_disk_iam_member.identity.role, member = google_compute_disk_iam_member.identity.member } }
