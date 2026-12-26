# Private, empty-workspace API only. The dedicated prebuilt image must mask
# sshd, metadata startup scripts and workload creation, enforce mTLS and bind
# port 17670 only after validating its realm and opening its own state disk.
# Bootstrap uses Private Google Access with restricted VIP DNS in the image.
variable "workers" {
  description = "Dedicated TEST worker realms. Pin a reviewed GCE image and a numbered version of a pre-existing, per-worker bootstrap secret. No secret payload enters Terraform."
  type = map(object({
    provision           = optional(bool, false)
    discarded           = optional(bool, false)
    state_disk_id       = optional(string)
    initial_boot        = optional(bool, false)
    recover_missing     = optional(bool, false)
    detach_state        = optional(bool, false)
    quarantine_missing  = optional(bool, false)
    drained_instance_id = optional(string)
    maintenance         = optional(bool, false)
    retired_removed     = optional(bool, false)
    retired             = optional(bool, false)
    boot_generation     = optional(string)
    additional_boots = optional(map(object({
      image_name            = string
      image_id              = string
      retained_boot_disk_id = optional(string)
    })), {})
    promotion = optional(object({
      instance_id       = string
      bootstrap_version = number
    }))
    expected_address            = optional(string)
    retained_boot_disk_id       = optional(string)
    realm                       = string
    zone                        = optional(string, "us-central1-a")
    image_name                  = string
    image_id                    = string
    bootstrap_secret_id         = string
    bootstrap_version           = number
    previous_bootstrap_versions = optional(set(number), [])
    state_gib                   = optional(number, 20)
  }))
  default  = {}
  nullable = false

  validation {
    condition = try(length([for id, w in var.workers : id if !w.retired && !w.discarded]) <= 4 &&
      length(distinct([for w in var.workers : w.realm])) == length(var.workers) &&
      alltrue([for id, w in var.workers :
        can(regex("^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$", id)) &&
        (w.provision ? can(regex("^[1-9][0-9]{0,19}$", w.state_disk_id)) : w.state_disk_id == null) &&
        (!(w.maintenance || w.retired) || (w.provision && w.promotion == null)) &&
        !(w.maintenance && w.retired) &&
        (!w.initial_boot || (w.provision && !w.recover_missing && !w.maintenance && !w.retired && w.promotion == null && length(w.additional_boots) == 0)) &&
        (!w.discarded || (!w.provision && !w.retired && w.promotion == null)) &&
        (!w.retired_removed || w.retired) &&
        (!w.detach_state || w.maintenance) &&
        (!w.quarantine_missing || w.recover_missing) &&
        (!w.maintenance || can(regex("^[1-9][0-9]{0,19}$", w.drained_instance_id))) &&
        (!w.recover_missing || (w.provision && !w.retired && !w.maintenance && w.promotion == null &&
        w.retained_boot_disk_id != null && alltrue([for b in w.additional_boots : b.retained_boot_disk_id != null]))) &&
        (w.boot_generation == null ? true : w.provision && contains(keys(w.additional_boots), w.boot_generation)) &&
        alltrue([for generation, b in w.additional_boots :
          can(regex("^[a-z][a-z0-9]{0,11}$", generation)) &&
          can(regex("^octogee-openshell-worker-[a-z0-9][a-z0-9-]{0,36}[a-z0-9]$", b.image_name)) &&
          can(regex("^[1-9][0-9]{0,19}$", b.image_id)) &&
          (b.retained_boot_disk_id == null || (w.provision && can(regex("^[1-9][0-9]{0,19}$", b.retained_boot_disk_id))))
        ]) &&
        can(regex("^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$", w.realm)) &&
        (w.provision ? can(cidrnetmask("${w.expected_address}/32")) : w.expected_address == null) &&
        (w.promotion == null ? true : w.provision && can(regex("^[1-9][0-9]{0,19}$", w.promotion.instance_id)) && w.promotion.bootstrap_version == w.bootstrap_version) &&
        (w.retained_boot_disk_id == null || (w.provision && can(regex("^[1-9][0-9]{0,19}$", w.retained_boot_disk_id)))) &&
        contains(["us-central1-a", "us-central1-b", "us-central1-c", "us-central1-f"], w.zone) &&
        can(regex("^octogee-openshell-worker-[a-z0-9][a-z0-9-]{0,36}[a-z0-9]$", w.image_name)) &&
        can(regex("^[1-9][0-9]{0,19}$", w.image_id)) &&
        w.bootstrap_secret_id == "openshell-test-${id}-bootstrap" &&
        alltrue([for n in w.previous_bootstrap_versions : n >= 1 && floor(n) == n]) &&
        w.bootstrap_version >= 1 && w.bootstrap_version == floor(w.bootstrap_version) &&
        w.state_gib >= 10 && w.state_gib <= 100 && w.state_gib == floor(w.state_gib)
    ]), false)
    error_message = "Promote only qualified instances at the current bootstrap version. Only existing provisioned disks can have a numeric retained_boot_disk_id. Pin expected_address and state_disk_id for provisioned workers. Withdraw promotion before maintenance or retirement. Use up to four distinct TEST worker realms with canonical IDs, us-central1 zones, pinned worker images, numbered openshell-test-<id>-bootstrap versions and 10–100 GiB state disks."
  }
}

locals {
  staged_workers   = var.enabled ? var.workers : {}
  capacity_workers = { for id, w in local.staged_workers : id => w if !w.retired && !w.discarded }
  active_workers   = { for id, w in local.staged_workers : id => w if w.provision }
  established      = { for id, w in local.active_workers : id => w if !w.initial_boot }
  live_workers     = { for id, w in local.established : id => w if !w.retired && !w.maintenance && !w.recover_missing }
  worker_routes    = { for id, m in module.worker : id => m.route if m.route != null }
}

data "google_compute_subnetwork" "worker" {
  count   = length(local.staged_workers) > 0 ? 1 : 0
  name    = "default"
  project = local.project_id
  region  = local.region

  lifecycle {
    postcondition {
      condition     = self.private_ip_google_access && endswith(self.network, local.network) && self.ip_cidr_range == "10.128.0.0/20"
      error_message = "TEST workers require Private Google Access in the TEST default subnet 10.128.0.0/20."
    }
  }
}

data "google_project" "bootstrap" {
  count      = length(local.live_workers) > 0 ? 1 : 0
  project_id = local.project_id
}

# Allow the bootstrap to check its own attached numeric ID before accessing state.
resource "google_project_iam_custom_role" "disk_reader" {
  count       = length(local.active_workers) > 0 ? 1 : 0
  project     = local.project_id
  role_id     = "openshellTestDiskReader"
  title       = "OpenShell TEST attached disk identity"
  permissions = ["compute.disks.get"]
}

# The disk's users field identifies the VM, not its device slot. Permit
# only this VM's service account to check its own attachment inventory.
resource "google_project_iam_custom_role" "instance_reader" {
  count       = length(local.active_workers) > 0 ? 1 : 0
  project     = local.project_id
  role_id     = "openshellTestInstanceReader"
  title       = "OpenShell TEST device mapping"
  permissions = ["compute.instances.get"]
}

# Isolate each worker into its own module instance so revoking or rotating one
# worker's grants cannot be blocked by an unrelated peer's failed checks.
module "worker" {
  source               = "./worker"
  for_each             = local.staged_workers
  project_id           = local.project_id
  project_number       = try(data.google_project.bootstrap[0].number, null)
  region               = local.region
  network              = local.network
  pod_cidr             = local.pod_cidr
  subnetwork_self_link = data.google_compute_subnetwork.worker[0].self_link
  disk_reader_role     = try(google_project_iam_custom_role.disk_reader[0].name, null)
  instance_reader_role = try(google_project_iam_custom_role.instance_reader[0].name, null)
  worker_id            = each.key
  worker               = each.value
}

output "worker_boot_disk_ids" {
  description = "Record these immutable disk IDs after qualification, before retiring the source images."
  value       = { for id, m in module.worker : id => m.boot_disk.disk_id if m.boot_disk != null }
}

output "worker_additional_boot_disk_ids" {
  description = "Verified additional boot disk IDs keyed by worker/generation."
  value       = merge({}, [for m in module.worker : m.additional_boot_disk_ids]...)
}

output "worker_instance_ids" {
  description = "Candidates for independent bootstrap qualification, never automatic admission."
  value       = { for id, m in module.worker : id => m.instance.instance_id if m.instance != null }
}

output "worker_addresses" {
  description = "Private TEST IPv4 reservations for bootstrap certificate issuance. An address alone does not activate a worker."
  value       = { for id, m in module.worker : id => m.address }
}

output "worker_state_disks" {
  description = "Dedicated volumes for offline initialization, before provision=true."
  value       = { for id, m in module.worker : id => { name = m.state_disk.name, zone = m.state_disk.zone, disk_id = m.state_disk.disk_id } }
}
