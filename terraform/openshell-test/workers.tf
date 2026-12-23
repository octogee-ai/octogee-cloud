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
  present_workers  = { for id, w in local.active_workers : id => w if !w.quarantine_missing && !w.retired_removed }
  live_workers     = { for id, w in local.established : id => w if !w.retired && !w.maintenance && !w.recover_missing }
  boot_disk_ids    = { for id, w in local.active_workers : id => w.boot_generation == null ? google_compute_disk.boot[id].disk_id : google_compute_disk.additional["${id}/${w.boot_generation}"].disk_id }
  attached_workers = { for id, w in local.established : id => w if !w.retired && !w.recover_missing && !w.detach_state }
  promoted_workers = { for id, w in local.active_workers : id => w if w.promotion != null }
  generations      = { for id, w in local.active_workers : id => setunion(w.previous_bootstrap_versions, [w.bootstrap_version]) }
  bootstrap_paths  = { for id, w in local.active_workers : id => "projects/${local.project_id}/secrets/${w.bootstrap_secret_id}-g${w.bootstrap_version}/versions/1" }
  worker_routes = {
    # Promotion follows external qualification of this exact instance and
    # bootstrap version. Withdrawing it leaves all protected resources intact.
    for id, vm in google_compute_instance.worker : id => {
      address = vm.network_interface[0].network_ip
      realm   = vm.metadata["octogee-worker-realm"]
      } if try(alltrue([for observed in [vm, data.google_compute_instance.promoted[id]] :
        observed.instance_id == local.promoted_workers[id].promotion.instance_id &&
        observed.current_status == "RUNNING" &&
        observed.metadata["octogee-worker-id"] == id &&
        observed.metadata["octogee-worker-realm"] == local.promoted_workers[id].realm &&
        observed.metadata["octogee-state-disk-id"] == local.promoted_workers[id].state_disk_id &&
        observed.metadata["octogee-worker-mode"] == "workspace-only" &&
        observed.metadata["octogee-boot-image-id"] == local.boot_images[id] &&
        observed.metadata["octogee-bootstrap-version"] == local.bootstrap_paths[id] &&
        observed.network_interface[0].network_ip == local.promoted_workers[id].expected_address &&
        observed.network_interface[0].network_ip == google_compute_address.worker[id].address
    ]), false)
  }
  boot_images   = { for id, w in local.active_workers : id => w.boot_generation == null ? w.image_id : w.additional_boots[w.boot_generation].image_id }
  extra_boots   = merge({}, [for id, w in local.active_workers : { for generation, b in w.additional_boots : "${id}/${generation}" => merge(b, { worker = id, zone = w.zone, generation = generation }) }]...)
  worker_labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" }
  selected_boot = { for id, w in local.active_workers : id => w.boot_generation == null ? "openshell-test-${id}-boot" : "os-generation-${id}-${w.boot_generation}" }
  worker_rules = {
    ingress = { direction = "INGRESS", range = local.pod_cidr, port = "17670" }
    egress  = { direction = "EGRESS", range = "199.36.153.4/30", port = "443" }
  }
  # One permanent pair per retained identity keeps each rule below the GCE target limit.
  deny_rules = merge({}, [for id in keys(local.active_workers) : {
    for direction in ["ingress", "egress"] : "deny-${direction}-${id}" => {
      direction = upper(direction), range = "0.0.0.0/0", port = null, worker = id
    }
  }]...)
  allow_rules = {
    for name, rule in local.worker_rules : name => merge(rule, { worker = null }) if length(local.live_workers) > 0
  }
}

# Observe the existing VM by name, independently of changes to the managed
# resource. The planned metadata must never stand in for a live bootstrap.
data "google_compute_instance" "promoted" {
  for_each = local.promoted_workers
  project  = local.project_id
  name     = "openshell-test-${each.key}"
  zone     = each.value.zone
  lifecycle {
    postcondition {
      condition = try(self.metadata["octogee-state-disk-id"] == each.value.state_disk_id && self.metadata["octogee-bootstrap-version"] == local.bootstrap_paths[each.key] &&
      self.metadata["octogee-boot-image-id"] == local.boot_images[each.key], false)
      error_message = "Withdraw promotion before changing boot images or rotating credentials. Restart and qualify the live version before promoting again."
    }
  }
}

# GCE starts newly created instances even with desired_status TERMINATED.
# Stop only an observed worker on its current boot and state disks. Retire
# only after the separate maintenance stop. Check the outgoing VM again
# when clearing maintenance to switch generations, including rollback.
# First boot is a separate, unprivileged phase. Once access has been
# established an old initial_boot configuration cannot bypass recovery.
resource "terraform_data" "established" {
  for_each         = local.established
  triggers_replace = each.value.state_disk_id
  lifecycle { prevent_destroy = true }
}

data "google_compute_instance" "stopping" {
  for_each = { for id, w in local.established : id => w if !w.recover_missing && !w.retired_removed }
  project  = local.project_id
  name     = "openshell-test-${each.key}"
  zone     = each.value.zone
  lifecycle {
    postcondition {
      condition = try(
        (!contains(keys(local.live_workers), each.key) || try(self.metadata["octogee-maintenance"], "") != "true" || self.current_status == "TERMINATED") &&
        (!each.value.detach_state || length(self.attached_disk) == 0) &&
        (!each.value.retired || (self.current_status == "TERMINATED" && length(self.attached_disk) == 0 &&
          try(self.metadata["octogee-route"], "") == "withdrawn" && try(self.metadata["octogee-maintenance"], "") == "true" &&
        (!self.deletion_protection || try(self.metadata["octogee-retired"], "") == "true"))) &&
        (!each.value.maintenance || (try(self.metadata["octogee-route"], "") == "withdrawn" && self.instance_id == each.value.drained_instance_id)) &&
        (try(self.metadata["octogee-bootstrap-version"], "") == local.bootstrap_paths[each.key] ||
          (!each.value.maintenance && !each.value.retired && self.current_status == "TERMINATED" && !self.deletion_protection &&
        try(self.metadata["octogee-maintenance"], "") == "true" && try(self.metadata["octogee-route"], "") == "withdrawn")) &&
        self.metadata["octogee-worker-id"] == each.key &&
        self.metadata["octogee-worker-realm"] == each.value.realm &&
        self.metadata["octogee-boot-image-id"] == local.boot_images[each.key] &&
        endswith(self.boot_disk[0].source, "/disks/${local.selected_boot[each.key]}") &&
        (try(self.metadata["octogee-maintenance"], "") != "true" || try(self.metadata["octogee-route"], "") == "withdrawn") &&
        (length(self.attached_disk) == 0 || (length(self.attached_disk) == 1 &&
      endswith(self.attached_disk[0].source, "/disks/openshell-test-${each.key}-state"))), false)
      error_message = "Stop the existing worker without replacing disks. Confirm termination before retiring it."
    }
  }
}

# Retirement is monotonic. Reverting to an older tfvars file would destroy
# the marker and must fail before IAM, firewall or power state can change.
data "google_compute_disk" "absent" {
  for_each = { for id, w in local.active_workers : id => w if w.retired_removed }
  project  = local.project_id
  name     = local.selected_boot[each.key]
  zone     = each.value.zone
  lifecycle {
    postcondition {
      condition     = length(self.users) == 0 && tostring(self.disk_id) == tostring(local.boot_disk_ids[each.key]) && length(data.google_compute_disk.initialized[each.key].users) == 0
      error_message = "Verify both disks are detached before recording a removed VM."
    }
  }
}

# The account tag is written only after the protected retirement record.
# Read the previous remote state, never the desired account attributes.
data "google_service_account" "retired" {
  for_each   = data.google_compute_disk.absent
  project    = local.project_id
  account_id = "os-test-${each.key}"
  lifecycle {
    postcondition {
      condition     = self.disabled && self.display_name == "Retired OpenShell worker ${each.key}"
      error_message = "Complete retirement before recording a missing VM."
    }
  }
}

resource "terraform_data" "removed" {
  depends_on = [data.google_compute_disk.absent, data.google_service_account.retired]
  for_each   = { for id, w in local.active_workers : id => w if w.retired_removed }
  input      = each.key
  lifecycle { prevent_destroy = true }
}

# Do not persist a one-way retirement decision from stale power evidence.
data "google_compute_instance" "retiring" {
  for_each = { for id, w in local.present_workers : id => w if w.retired }
  project  = local.project_id
  zone     = local.apply_zone[each.key]
  name     = "openshell-test-${each.key}"
  lifecycle {
    postcondition {
      condition = try(self.instance_id == terraform_data.vm_identity[each.key].input &&
        self.current_status == "TERMINATED" && length(self.attached_disk) == 0 &&
      self.metadata["octogee-maintenance"] == "true" && self.metadata["octogee-route"] == "withdrawn", false)
      error_message = "Recheck that retirement is still safe at apply."
    }
  }
}

resource "terraform_data" "retirement" {
  for_each   = { for id, w in local.active_workers : id => w if w.retired }
  depends_on = [data.google_compute_instance.stopping, data.google_compute_instance.retiring, terraform_data.removed]
  input      = each.key
  lifecycle { prevent_destroy = true }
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

# New disks always qualify against the image. Rotation can pin an existing
# boot disk instead, even if the original image no longer exists.
data "google_compute_image" "worker" {
  for_each = { for id, w in local.staged_workers : id => w if !w.discarded && w.retained_boot_disk_id == null }
  project  = local.project_id
  name     = each.value.image_name

  lifecycle {
    postcondition {
      condition     = tostring(self.image_id) == each.value.image_id && alltrue([for k, v in local.worker_labels : try(self.labels[k], null) == v])
      error_message = "Expected the individually pinned TEST OpenShell 0.1.12 workspace-only image."
    }
  }
}

data "google_compute_disk" "retained_boot" {
  for_each = { for id, w in local.active_workers : id => w if w.retained_boot_disk_id != null }
  project  = local.project_id
  zone     = each.value.zone
  name     = "openshell-test-${each.key}-boot"
  lifecycle {
    postcondition {
      condition = ((!each.value.recover_missing || length(self.users) == 0 ||
        (each.value.boot_generation == null && !each.value.quarantine_missing && try(endswith(one(self.users), "/projects/${local.project_id}/zones/${each.value.zone}/instances/openshell-test-${each.key}"), false))) &&
        tostring(self.disk_id) == each.value.retained_boot_disk_id &&
        tostring(self.source_image_id) == each.value.image_id &&
      alltrue([for k, v in local.worker_labels : try(self.labels[k], null) == v]))
      error_message = "Check retained boot ID, source and labels. Only the selected recovery disk may already be attached to the expected replacement."
    }
  }
}

output "worker_boot_disk_ids" {
  description = "Record these immutable disk IDs after qualification, before retiring the source images."
  value       = { for id, disk in google_compute_disk.boot : id => tostring(disk.disk_id) }
}

# Realm reassignment must be a new worker, never an in-place metadata edit.
resource "terraform_data" "worker_identity" {
  for_each         = local.staged_workers
  triggers_replace = [each.key, each.value.realm, each.value.zone, each.value.image_name, each.value.image_id, each.value.bootstrap_secret_id]
  lifecycle { prevent_destroy = true }
}

# Preserve reservations and data until separately approved erasure.
# A discarded candidate can never be provisioned under its former name.
resource "terraform_data" "discarded" {
  for_each = { for id, w in local.staged_workers : id => w if w.discarded }
  input    = each.key
  lifecycle { prevent_destroy = true }
}

resource "google_service_account" "worker" {
  depends_on   = [terraform_data.retirement, terraform_data.recovery_attempt]
  for_each     = local.active_workers
  project      = local.project_id
  account_id   = "os-test-${each.key}"
  display_name = each.value.retired ? "Retired OpenShell worker ${each.key}" : "OpenShell TEST worker ${each.key}"
  # Boot-only recovery reenables the identity after an independent
  # quarantine. It remains outside live_workers, including all grants.
  disabled        = each.value.retired || each.value.quarantine_missing
  deletion_policy = "PREVENT"
  lifecycle { prevent_destroy = true }
}

data "google_project" "bootstrap" {
  count      = length(local.live_workers) > 0 ? 1 : 0
  project_id = local.project_id
}

# latest resolves to the highest numeric version. Fetch metadata only.
data "google_secret_manager_secret_version" "bootstrap" {
  for_each          = local.live_workers
  project           = local.project_id
  secret            = "${each.value.bootstrap_secret_id}-g${each.value.bootstrap_version}"
  fetch_secret_data = false
  lifecycle {
    postcondition {
      condition     = self.version == "1" && self.enabled
      error_message = "Use a new generation secret with exactly one enabled first version."
    }
  }
}

# Record every potentially granted generation before IAM changes. A
# rollback cannot omit a generation whose apply failed after the grant.
resource "terraform_data" "bootstrap_generation" {
  for_each = toset(flatten([for id, versions in local.generations : [for n in versions : "${id}/${n}"]]))
  input    = each.key
  lifecycle { prevent_destroy = true }
}

resource "google_secret_manager_secret_iam_member" "bootstrap" {
  for_each  = local.live_workers
  project   = local.project_id
  secret_id = "${each.value.bootstrap_secret_id}-g${each.value.bootstrap_version}"
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.worker[each.key].email}"
  condition {
    title      = "only-first-version"
    expression = "resource.name == 'projects/${data.google_project.bootstrap[0].number}/secrets/${each.value.bootstrap_secret_id}-g${each.value.bootstrap_version}/versions/1'"
  }
  depends_on = [terraform_data.bootstrap_generation, data.google_compute_instance.started, data.google_compute_disk.started, data.google_compute_instance.isolated, data.google_compute_disk.boot_attached, terraform_data.established, data.google_secret_manager_secret_version.bootstrap, google_compute_address.worker, data.google_compute_disk.attached, terraform_data.retirement]
}

# Start with provision=false. Use the reserved address as the server IP SAN.
# Install the pinned bootstrap version before setting provision=true and
# expected_address. The identity and reservation survive this stage change.
resource "google_compute_address" "worker" {
  for_each     = local.staged_workers
  project      = local.project_id
  name         = "openshell-test-${each.key}"
  region       = local.region
  address_type = "INTERNAL"
  subnetwork   = data.google_compute_subnetwork.worker[0].self_link
  lifecycle {
    prevent_destroy = true
    postcondition {
      condition     = try(cidrhost("${self.address}/20", 0) == "10.128.0.0", false) && (!each.value.provision || self.address == each.value.expected_address)
      error_message = "Reserve addresses first and pin the worker certificate IP SAN in expected_address before provisioning."
    }
  }
}

output "worker_instance_ids" {
  description = "Candidates for independent bootstrap qualification, never automatic admission."
  value       = { for id, vm in google_compute_instance.worker : id => vm.instance_id }
}

output "worker_addresses" {
  description = "Private TEST IPv4 reservations for bootstrap certificate issuance. An address alone does not activate a worker."
  value       = { for id, addr in google_compute_address.worker : id => addr.address }
}

# Keep the plan-time checks above. timestamp() stays unknown until apply,
# so a saved plan cannot reuse its own disk and device observations.
locals {
  apply_zone = { for id, w in local.active_workers : id => timestamp() != "" ? w.zone : null }
}

data "google_compute_disk" "handoff" {
  for_each = local.live_workers
  project  = local.project_id
  zone     = local.apply_zone[each.key]
  name     = "openshell-test-${each.key}-state"
  lifecycle {
    postcondition {
      condition     = try(tostring(self.disk_id) == each.value.state_disk_id && endswith(one(self.users), "/projects/${local.project_id}/zones/${each.value.zone}/instances/openshell-test-${each.key}"), false)
      error_message = "State attachment changed after plan."
    }
  }
}

# Check the immutable source and sole attachment before power or IAM.
data "google_compute_disk" "boot_handoff" {
  for_each = local.live_workers
  project  = local.project_id
  zone     = local.apply_zone[each.key]
  name     = local.selected_boot[each.key]
  lifecycle {
    postcondition {
      condition = try(tostring(self.disk_id) == tostring(local.boot_disk_ids[each.key]) &&
        tostring(self.source_image_id) == local.boot_images[each.key] &&
      endswith(one(self.users), "/projects/${local.project_id}/zones/${each.value.zone}/instances/openshell-test-${each.key}"), false)
      error_message = "Recheck the boot disk before starting the worker."
    }
  }
}

data "google_compute_instance" "handoff" {
  for_each = local.live_workers
  project  = local.project_id
  zone     = local.apply_zone[each.key]
  name     = "openshell-test-${each.key}"
  lifecycle {
    postcondition {
      condition = try(self.instance_id == terraform_data.vm_identity[each.key].input &&
        self.metadata["octogee-offline"] == "${self.instance_id}:${each.value.state_disk_id}" &&
        length(self.tags) == 0 &&
        endswith(one(self.boot_disk).source, "/disks/${local.selected_boot[each.key]}") &&
        (self.current_status == "TERMINATED" || (try(self.metadata["octogee-maintenance"], "") != "true" &&
          try(data.google_compute_instance.stopping[each.key].metadata["octogee-maintenance"], "") != "true" &&
        try(data.google_compute_instance.before_activation[each.key].metadata["octogee-maintenance"], "") != "true")) &&
        one(self.attached_disk).mode == "READ_WRITE" && one(self.attached_disk).device_name == "openshell-state" &&
      endswith(one(self.attached_disk).source, "/disks/openshell-test-${each.key}-state"), false)
      error_message = "Recheck stopped handoff and writable device before restoring access."
    }
  }
}

data "google_compute_instance" "started" {
  for_each   = local.live_workers
  project    = local.project_id
  zone       = local.apply_zone[each.key]
  name       = "openshell-test-${each.key}"
  depends_on = [google_compute_instance.worker]
  lifecycle {
    postcondition {
      condition = try(self.instance_id == terraform_data.vm_identity[each.key].input && self.current_status == "RUNNING" &&
        self.metadata["octogee-maintenance"] == "false" &&
        self.metadata["octogee-state-disk-id"] == each.value.state_disk_id &&
        self.metadata["octogee-offline"] == "${self.instance_id}:${each.value.state_disk_id}" &&
        length(self.tags) == 0 && endswith(one(self.boot_disk).source, "/disks/${local.selected_boot[each.key]}") &&
        one(self.attached_disk).mode == "READ_WRITE" && one(self.attached_disk).device_name == "openshell-state" &&
      endswith(one(self.attached_disk).source, "/disks/openshell-test-${each.key}-state"), false)
      error_message = "Verify maintenance is cleared and the running instance, offline binding and writable device agree before restoring access."
    }
  }
}

data "google_compute_disk" "started" {
  for_each   = local.live_workers
  project    = local.project_id
  zone       = local.apply_zone[each.key]
  name       = "openshell-test-${each.key}-state"
  depends_on = [google_compute_instance.worker]
  lifecycle {
    postcondition {
      condition     = try(tostring(self.disk_id) == each.value.state_disk_id && endswith(one(self.users), "/projects/${local.project_id}/zones/${each.value.zone}/instances/openshell-test-${each.key}"), false)
      error_message = "Verify the running worker still owns the same disk before granting bootstrap."
    }
  }
}

# Dedicated accounts scope these priorities to worker traffic. The VPC rules
# do not filter local GCE metadata traffic. Keep the image credential surface
# limited to its own bootstrap secret and never put user workloads here.
resource "google_compute_firewall" "worker" {
  for_each                = merge(local.allow_rules, local.deny_rules)
  project                 = local.project_id
  network                 = local.network
  name                    = "openshell-test-worker-${each.key}"
  direction               = each.value.direction
  priority                = each.value.port == null ? 1 : 0
  target_service_accounts = each.value.worker == null ? [for id in keys(local.live_workers) : google_service_account.worker[id].email] : [google_service_account.worker[each.value.worker].email]
  source_ranges           = each.value.direction == "INGRESS" ? [each.value.range] : null
  destination_ranges      = each.value.direction == "EGRESS" ? [each.value.range] : null
  dynamic "allow" {
    for_each = each.value.port == null ? [] : [each.value.port]
    content {
      protocol = "tcp"
      ports    = [allow.value]
    }
  }
  dynamic "deny" {
    for_each = each.value.port == null ? [true] : []
    content { protocol = "all" }
  }
  depends_on = [data.google_compute_disk.boot_handoff, data.google_compute_disk.handoff, data.google_compute_instance.handoff, terraform_data.vm_identity, data.google_compute_instance.before_activation, data.google_compute_disk.attached, terraform_data.retirement]
}

# Check the actual boot disk's immutable source before attaching it. The image
# name alone can be reused between data-source lookup and disk creation.
resource "google_compute_disk" "boot" {
  for_each        = local.active_workers
  project         = local.project_id
  zone            = each.value.zone
  name            = "openshell-test-${each.key}-boot"
  image           = each.value.retained_boot_disk_id == null ? data.google_compute_image.worker[each.key].self_link : null
  type            = "pd-balanced"
  deletion_policy = "PREVENT"
  labels          = local.worker_labels
  lifecycle {
    prevent_destroy = true
    # Image is a create-only input. A missing source image must never
    # cause a disk replacement. The stored numeric origin remains mandatory.
    ignore_changes = [image]
    postcondition {
      condition     = tostring(self.source_image_id) == each.value.image_id && (each.value.retained_boot_disk_id == null ? true : tostring(self.disk_id) == tostring(data.google_compute_disk.retained_boot[each.key].disk_id))
      error_message = "Boot disk origin changed. Do not attach this disk to a worker."
    }
  }
}

# Stage state separately so the operator can bind a new, verified volume
# before first boot. A worker must never format a disk on its own.
output "worker_state_disks" {
  description = "Dedicated volumes for offline initialization, before provision=true."
  value       = { for id, disk in google_compute_disk.state : id => { name = disk.name, zone = disk.zone, disk_id = tostring(disk.disk_id) } }
}

resource "google_compute_disk" "state" {
  for_each        = local.staged_workers
  project         = local.project_id
  zone            = each.value.zone
  name            = "openshell-test-${each.key}-state"
  type            = "pd-balanced"
  size            = each.value.state_gib
  labels          = merge(local.worker_labels, { realm = each.value.realm })
  deletion_policy = "PREVENT"
  lifecycle { prevent_destroy = true }
}

# A fresh read catches a missing or replaced disk before the VM can attach it.
data "google_compute_disk" "initialized" {
  for_each = local.active_workers
  project  = local.project_id
  zone     = each.value.zone
  name     = "openshell-test-${each.key}-state"
  lifecycle {
    postcondition {
      condition     = tostring(self.disk_id) == each.value.state_disk_id && (!each.value.recover_missing || length(self.users) == 0)
      error_message = "Recovery requires an unattached, offline-verified state disk with the recorded ID."
    }
  }
}

# Preserve both the initial disk and each later qualified boot generation.
data "google_compute_image" "additional" {
  for_each = { for id, b in local.extra_boots : id => b if b.retained_boot_disk_id == null }
  project  = local.project_id
  name     = each.value.image_name
  lifecycle {
    postcondition {
      condition     = tostring(self.image_id) == each.value.image_id && alltrue([for k, v in local.worker_labels : try(self.labels[k], null) == v])
      error_message = "Replacement boot image identity or labels changed."
    }
  }
}

data "google_compute_disk" "retained_additional" {
  for_each = { for id, w in local.extra_boots : id => w if w.retained_boot_disk_id != null }
  project  = local.project_id
  zone     = each.value.zone
  name     = "os-generation-${each.value.worker}-${each.value.generation}"
  lifecycle {
    postcondition {
      condition = ((!local.active_workers[each.value.worker].recover_missing || length(self.users) == 0 ||
        (local.active_workers[each.value.worker].boot_generation == each.value.generation && !local.active_workers[each.value.worker].quarantine_missing && try(endswith(one(self.users), "/projects/${local.project_id}/zones/${each.value.zone}/instances/openshell-test-${each.value.worker}"), false))) &&
        tostring(self.disk_id) == each.value.retained_boot_disk_id &&
        tostring(self.source_image_id) == each.value.image_id &&
      alltrue([for k, v in local.worker_labels : try(self.labels[k], null) == v]))
      error_message = "Check retained generation ID, source and labels. Only the selected recovery disk may already be attached to the expected replacement."
    }
  }
}

output "worker_additional_boot_disk_ids" {
  description = "Verified additional boot disk IDs keyed by worker/generation."
  value       = { for id, disk in google_compute_disk.additional : id => tostring(disk.disk_id) }
}

resource "google_compute_disk" "additional" {
  for_each        = local.extra_boots
  project         = local.project_id
  zone            = each.value.zone
  name            = "os-generation-${each.value.worker}-${each.value.generation}"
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

# Bind every generation at creation, even while its source image exists.
# Refresh of a same-name disk cannot update the historical numeric ID.
resource "terraform_data" "boot_identity" {
  for_each         = merge(google_compute_disk.boot, google_compute_disk.additional)
  triggers_replace = tostring(each.value.disk_id)
  lifecycle { prevent_destroy = true }
}

# Allow the bootstrap to check its own attached numeric ID before accessing state.
resource "google_project_iam_custom_role" "disk_reader" {
  count       = length(local.active_workers) > 0 ? 1 : 0
  project     = local.project_id
  role_id     = "openshellTestDiskReader"
  title       = "OpenShell TEST attached disk identity"
  permissions = ["compute.disks.get"]
}

resource "google_compute_disk_iam_member" "identity" {
  depends_on = [data.google_compute_disk.boot_handoff, data.google_compute_disk.handoff, data.google_compute_instance.handoff, terraform_data.vm_identity, data.google_compute_instance.before_activation, data.google_compute_disk.attached]
  for_each   = local.live_workers
  project    = local.project_id
  zone       = each.value.zone
  name       = google_compute_disk.state[each.key].name
  role       = google_project_iam_custom_role.disk_reader[0].name
  member     = "serviceAccount:${google_service_account.worker[each.key].email}"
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

resource "google_compute_instance_iam_member" "identity" {
  depends_on    = [data.google_compute_instance.started, data.google_compute_disk.started]
  for_each      = local.live_workers
  project       = local.project_id
  zone          = each.value.zone
  instance_name = google_compute_instance.worker[each.key].name
  role          = google_project_iam_custom_role.instance_reader[0].name
  member        = "serviceAccount:${google_service_account.worker[each.key].email}"
  lifecycle {
    replace_triggered_by = [google_compute_instance.worker[each.key].instance_id]
  }
}

# Start with boot storage alone. Verify the numeric ID and sole user
# again after VM creation, before attaching state or granting bootstrap.
data "google_compute_disk" "boot_attached" {
  for_each   = local.present_workers
  project    = local.project_id
  zone       = each.value.zone
  name       = local.selected_boot[each.key]
  depends_on = [google_compute_instance.worker]
  lifecycle {
    postcondition {
      condition = try(tostring(self.disk_id) == tostring(local.boot_disk_ids[each.key]) &&
        tostring(self.source_image_id) == local.boot_images[each.key] &&
      endswith(one(self.users), "/projects/${local.project_id}/zones/${each.value.zone}/instances/openshell-test-${each.key}"), false)
      error_message = "Verify the attached boot generation, numeric disk ID, source image and sole VM before granting access."
    }
  }
}

# Live workers may keep an existing verified attachment only. The sole
# path that may establish a missing attachment is stopped maintenance,
# with no bootstrap grant or firewall allowances. No guest runs against
# the disk until its post-attach ID and sole user have been verified.
data "google_compute_instance" "before_activation" {
  for_each = local.attached_workers
  project  = local.project_id
  name     = "openshell-test-${each.key}"
  zone     = each.value.zone
  lifecycle {
    postcondition {
      condition = try(self.metadata["octogee-state-disk-id"] == each.value.state_disk_id &&
        (try(self.metadata["octogee-offline"], "") == "${self.instance_id}:${each.value.state_disk_id}" ||
        (each.value.maintenance && self.instance_id == each.value.drained_instance_id && self.current_status == "TERMINATED" && self.metadata["octogee-maintenance"] == "true" && self.metadata["octogee-route"] == "withdrawn")) &&
        (each.value.maintenance || try(self.metadata["octogee-maintenance"], "") != "true" || self.current_status == "TERMINATED") &&
        one(self.attached_disk).mode == "READ_WRITE" &&
        one(self.attached_disk).device_name == "openshell-state" &&
      endswith(one(self.attached_disk).source, "/disks/openshell-test-${each.key}-state"), false)
      error_message = "Verify attachment in stopped, isolated maintenance before activation."
    }
  }
}

# A refresh must not adopt a same-name replacement, even if its
# metadata was rewritten. Only recovery can reset the established ID.
resource "terraform_data" "vm_identity" {
  for_each = data.google_compute_instance.stopping
  input    = each.value.instance_id
  lifecycle {
    ignore_changes = [input]
    postcondition {
      condition     = self.input == each.value.instance_id
      error_message = "Worker instance changed. Quarantine and recover first."
    }
  }
}

data "google_compute_instance" "detached" {
  for_each   = { for id, w in local.present_workers : id => w if w.retired || w.detach_state }
  project    = local.project_id
  zone       = local.apply_zone[each.key]
  name       = "openshell-test-${each.key}"
  depends_on = [google_compute_instance.worker]
  lifecycle {
    postcondition {
      condition     = self.current_status == "TERMINATED" && length(self.attached_disk) == 0 && self.instance_id == terraform_data.vm_identity[each.key].input
      error_message = "Confirm termination and detachment after the VM update."
    }
  }
}

data "google_compute_instance" "isolated" {
  for_each   = { for id, w in local.attached_workers : id => w if w.maintenance }
  project    = local.project_id
  zone       = each.value.zone
  name       = "openshell-test-${each.key}"
  depends_on = [google_compute_instance.worker]
  lifecycle {
    postcondition {
      condition = try(self.current_status == "TERMINATED" && self.instance_id == each.value.drained_instance_id &&
        one(self.attached_disk).device_name == "openshell-state" && one(self.attached_disk).mode == "READ_WRITE" &&
      endswith(one(self.attached_disk).source, "/disks/openshell-test-${each.key}-state"), false)
      error_message = "Verify independent offline attachment while the isolated instance is stopped."
    }
  }
}

# No provider action can attach or detach writable state, including
# after a concurrent restart between planning and applying.
data "google_compute_disk" "attached" {
  for_each = local.attached_workers
  project  = local.project_id
  zone     = each.value.zone
  name     = "openshell-test-${each.key}-state"
  lifecycle {
    postcondition {
      condition = try(tostring(self.disk_id) == each.value.state_disk_id && length(self.users) == 1 &&
      endswith(one(self.users), "/projects/${local.project_id}/zones/${each.value.zone}/instances/openshell-test-${each.key}"), false)
      error_message = "Attached TEST disk was replaced after planning."
    }
  }
}

# Read independently of planned IAM changes. The preceding quarantine
# apply must have disabled the account before recreating a missing VM.
data "google_service_account" "quarantined" {
  for_each   = { for id, w in local.present_workers : id => w if w.recover_missing }
  project    = local.project_id
  account_id = "os-test-${each.key}"
}

# Query effective worker targets and outstanding grants independently
# of the intended graph, including on a retry with a recorded attempt.
data "external" "revocations" {
  for_each = data.google_service_account.quarantined
  program  = ["python3", "-I", "${path.module}/recovery.py"]
  query    = { project = local.project_id, worker = each.key, zone = local.active_workers[each.key].zone, generations = jsonencode(local.generations[each.key]), tags = jsonencode([]) }
  lifecycle {
    postcondition {
      condition     = try(self.result.isolated == "true", false)
      error_message = "Recovery requires both firewall denies and no remaining worker grants or allowances."
    }
  }
}

# Preserve the plan check, then independently repeat it with an
# apply-time input. Retries must refresh revocations too.
data "external" "apply_revocations" {
  for_each = data.external.revocations
  program  = each.value.program
  query    = merge(each.value.query, { checked_at = timestamp() })
  lifecycle {
    postcondition {
      condition     = try(self.result.isolated == "true", false)
      error_message = "Recovery isolation changed after planning."
    }
  }
}

# Remember only this recovery attempt. A retry after account enablement
# must match the same generation. Leaving recovery or re-quarantining
# removes the observation so it cannot authorize a later incident.
resource "terraform_data" "recovery_attempt" {
  depends_on = [data.external.revocations, data.external.apply_revocations]
  for_each   = data.google_service_account.quarantined
  input = {
    disabled = each.value.disabled
    boot     = local.selected_boot[each.key]
    state    = local.active_workers[each.key].state_disk_id
  }
  lifecycle {
    ignore_changes = [input]
    postcondition {
      condition     = self.input.disabled && self.input.boot == local.selected_boot[each.key] && self.input.state == local.active_workers[each.key].state_disk_id
      error_message = "Complete a separate missing-worker quarantine and confirm grant revocation first."
    }
  }
}

resource "google_compute_instance" "worker" {
  for_each     = local.present_workers
  project      = local.project_id
  zone         = each.value.zone
  name         = "openshell-test-${each.key}"
  machine_type = "e2-medium"
  tags         = []
  labels       = merge(local.worker_labels, { realm = each.value.realm })
  # No saved plan can delete or replace a restarted guest. Even a
  # withdrawn generation requires independent stopped-VM removal.
  deletion_policy     = "PREVENT"
  deletion_protection = !each.value.maintenance
  desired_status      = each.value.maintenance || each.value.retired ? "TERMINATED" : "RUNNING"
  can_ip_forward      = false

  boot_disk {
    source      = each.value.boot_generation == null ? google_compute_disk.boot[each.key].self_link : google_compute_disk.additional["${each.key}/${each.value.boot_generation}"].self_link
    auto_delete = false
  }
  network_interface {
    subnetwork = data.google_compute_subnetwork.worker[0].self_link
    network_ip = google_compute_address.worker[each.key].address
    stack_type = "IPV4_ONLY"
  }
  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }
  service_account {
    email  = google_service_account.worker[each.key].email
    scopes = ["https://www.googleapis.com/auth/cloud-platform"]
  }
  metadata = {
    block-project-ssh-keys    = "true"
    enable-oslogin            = "true"
    serial-port-enable        = "false"
    disable-legacy-endpoints  = "true"
    octogee-offline           = try("${data.google_compute_instance.before_activation[each.key].instance_id}:${each.value.state_disk_id}", "")
    octogee-worker-id         = each.key
    octogee-worker-realm      = each.value.realm
    octogee-maintenance       = tostring(each.value.maintenance || each.value.retired)
    octogee-retired           = tostring(each.value.retired)
    octogee-route             = each.value.promotion == null ? "withdrawn" : "published"
    octogee-worker-mode       = "workspace-only"
    octogee-state-device      = "openshell-state"
    octogee-state-disk-id     = each.value.state_disk_id
    octogee-boot-image-id     = local.boot_images[each.key]
    octogee-bootstrap-version = local.bootstrap_paths[each.key]
  }
  lifecycle {
    ignore_changes = [attached_disk] # All state attachment changes are offline operations.
    # GCE deletion protection must first be withdrawn in a separate
    # drained maintenance apply. All durable resources remain protected.
    precondition {
      condition     = tostring(google_compute_disk.state[each.key].disk_id) == tostring(data.google_compute_disk.initialized[each.key].disk_id)
      error_message = "State disk no longer matches the managed volume."
    }
    replace_triggered_by = [terraform_data.worker_identity[each.key]]
  }
  depends_on = [data.google_compute_disk.attached, terraform_data.vm_identity, data.google_compute_instance.before_activation, terraform_data.boot_identity, google_compute_disk_iam_member.identity, data.google_compute_instance.stopping, google_compute_firewall.worker, terraform_data.retirement]
}
