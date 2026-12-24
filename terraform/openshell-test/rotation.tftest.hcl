mock_provider "google" {
  source = "./fixtures"
}

mock_provider "google" {
  alias  = "beta_worker"
  source = "./fixtures"
  override_resource {
    target = google_compute_disk.state
    values = { disk_id = "654323", self_link = "projects/example-test/zones/us-central1-a/disks/openshell-test-beta-state" }
  }
  override_resource {
    target = google_compute_disk.boot[0]
    values = { disk_id = "654322", source_image_id = "2234567890123456789" }
  }
  override_resource {
    target = google_compute_address.worker
    values = { address = "10.128.0.45" }
  }
  override_data {
    target = data.google_compute_image.worker[0]
    values = { image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", openshell = "0-1-12", mode = "workspace-only" } }
  }
  override_data {
    target = data.google_compute_disk.initialized[0]
    values = { disk_id = "654323" }
  }
  override_data {
    target = data.google_compute_disk.attached[0]
    values = { disk_id = "654323", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-beta"] }
  }
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = { instance_id = "456789012346", boot_disk = [{ source = "/disks/openshell-test-beta-boot" }], metadata = { octogee-maintenance = "false", octogee-route = "withdrawn", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-beta-bootstrap-g1/versions/1", octogee-worker-id = "beta", octogee-worker-realm = "test-beta", octogee-boot-image-id = "2234567890123456789" } }
  }
  override_data {
    target = data.google_compute_instance.before_activation[0]
    values = { instance_id = "456789012346", metadata = { octogee-offline = "456789012346:654323", octogee-state-disk-id = "654323" }, attached_disk = [{ source = "/disks/openshell-test-beta-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
}

variables {
  project_id           = "example-test"
  project_number       = "123456789012"
  region               = "us-central1"
  network              = "projects/example-test/global/networks/default"
  pod_cidr             = "10.117.0.0/17"
  subnetwork_self_link = "projects/example-test/regions/us-central1/subnetworks/default"
  disk_reader_role     = "projects/example-test/roles/openshellTestDiskReader"
  instance_reader_role = "projects/example-test/roles/openshellTestInstanceReader"
  enabled              = true
  worker_id            = "alpha"
  alpha_live = {
    provision           = true, state_disk_id = "654321", expected_address = "10.128.0.44", realm = "test-alpha"
    image_name          = "octogee-openshell-worker-abc123", image_id = "1234567890123456789"
    bootstrap_secret_id = "openshell-test-alpha-bootstrap", bootstrap_version = 7
  }
  alpha_maint = {
    provision           = true, maintenance = true, drained_instance_id = "456789012345", state_disk_id = "654321", expected_address = "10.128.0.44", realm = "test-alpha"
    image_name          = "octogee-openshell-worker-abc123", image_id = "1234567890123456789"
    bootstrap_secret_id = "openshell-test-alpha-bootstrap", bootstrap_version = 7
  }
  beta_maint = {
    provision           = true, maintenance = true, drained_instance_id = "456789012346", state_disk_id = "654323", expected_address = "10.128.0.45", realm = "test-beta"
    image_name          = "octogee-openshell-worker-def456", image_id = "2234567890123456789"
    bootstrap_secret_id = "openshell-test-beta-bootstrap", bootstrap_version = 1
  }
  candidate = {
    realm               = "test-beta", image_name = "octogee-openshell-worker-def456", image_id = "2234567890123456789"
    bootstrap_secret_id = "openshell-test-beta-bootstrap", bootstrap_version = 1
  }
  beta_live = {
    provision           = true, state_disk_id = "654323", expected_address = "10.128.0.45", realm = "test-beta"
    image_name          = "octogee-openshell-worker-def456", image_id = "2234567890123456789"
    bootstrap_secret_id = "openshell-test-beta-bootstrap", bootstrap_version = 1
  }
  workers = {
    alpha = {
      provision           = true, state_disk_id = "654321", expected_address = "10.128.0.44", realm = "test-alpha"
      promotion           = { instance_id = "456789012345", bootstrap_version = 7 }
      image_name          = "octogee-openshell-worker-abc123", image_id = "1234567890123456789"
      bootstrap_secret_id = "openshell-test-alpha-bootstrap", bootstrap_version = 7
    }
  }
}

override_resource {
  target = module.worker["beta"].google_compute_disk.state
  values = { disk_id = "654323", self_link = "/disks/openshell-test-beta-state" }
}
override_data {
  target = module.worker["beta"].data.google_compute_disk.attached[0]
  values = { disk_id = "654323", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-beta"] }
}
override_data {
  target = module.worker["beta"].data.google_compute_disk.initialized[0]
  values = { disk_id = "654323" }
}
override_data {
  target = module.worker["beta"].data.google_compute_image.worker[0]
  values = { image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", openshell = "0-1-12", mode = "workspace-only" } }
}
override_resource {
  target = module.worker["beta"].google_compute_address.worker
  values = { address = "10.128.0.45" }
}
override_resource {
  target = module.worker["beta"].google_compute_instance.worker[0]
  values = { instance_id = "456789012346", current_status = "RUNNING" }
}
override_resource {
  target = module.worker["beta"].google_compute_disk.boot[0]
  values = { source_image_id = "2234567890123456789", disk_id = "654322" }
}
override_data {
  target = module.worker["beta"].data.google_compute_instance.promoted[0]
  values = { instance_id = "456789012346", current_status = "RUNNING", network_interface = [{ network_ip = "10.128.0.45" }], metadata = { octogee-worker-id = "beta", octogee-boot-image-id = "2234567890123456789", octogee-worker-realm = "test-beta", octogee-worker-mode = "workspace-only", octogee-state-disk-id = "654323", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-beta-bootstrap-g1/versions/1" } }
}
override_resource {
  target = module.worker["beta"].google_service_account.worker[0]
  values = { email = "os-test-beta@example.iam.gserviceaccount.com", name = "projects/example-test/serviceAccounts/os-test-beta@example.iam.gserviceaccount.com" }
}
override_data {
  target = module.worker["beta"].data.google_compute_disk.boot_attached[0]
  values = { disk_id = "654322", source_image_id = "2234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-beta"] }
}
override_data {
  target = module.worker["beta"].module.allow[0].data.google_compute_disk.boot_handoff
  values = { disk_id = "654322", source_image_id = "2234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-beta"] }
}
override_data {
  target = module.worker["beta"].data.google_compute_instance.stopping[0]
  values = { instance_id = "456789012346", boot_disk = [{ source = "/disks/openshell-test-beta-boot" }], metadata = { octogee-maintenance = "false", octogee-route = "withdrawn", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-beta-bootstrap-g1/versions/1", octogee-worker-id = "beta", octogee-worker-realm = "test-beta", octogee-boot-image-id = "2234567890123456789" } }
}
override_resource {
  target = module.worker["alpha"].google_compute_disk.boot[0]
  values = { disk_id = "654320", source_image_id = "1234567890123456789", self_link = "original" }
}
override_data {
  target = module.worker["alpha"].data.google_compute_disk.boot_attached[0]
  values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
}
override_data {
  target = module.worker["alpha"].module.allow[0].data.google_compute_disk.boot_handoff
  values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
}
override_data {
  target = module.worker["alpha"].data.google_compute_disk.retained_boot[0]
  values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"], labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
}
override_data {
  target = module.worker["alpha"].data.google_compute_instance.isolated[0]
  values = { current_status = "TERMINATED", instance_id = "456789012345", attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
}
override_data {
  target = module.worker["beta"].data.google_compute_instance.before_activation[0]
  values = { instance_id = "456789012346", metadata = { octogee-offline = "456789012346:654323", octogee-state-disk-id = "654323" }, attached_disk = [{ source = "/disks/openshell-test-beta-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
}
override_data {
  target = module.worker["beta"].module.allow[0].data.google_compute_disk.handoff
  values = { disk_id = "654323", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-beta"] }
}
override_data {
  target = module.worker["beta"].data.google_compute_disk.started[0]
  values = { disk_id = "654323", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-beta"] }
}
override_data {
  target = module.worker["beta"].module.allow[0].data.google_compute_instance.handoff
  values = { tags = [], boot_disk = [{ source = "/disks/openshell-test-beta-boot" }], current_status = "RUNNING", instance_id = "456789012346", metadata = { octogee-maintenance = "false", octogee-offline = "456789012346:654323", octogee-state-disk-id = "654323" }, attached_disk = [{ source = "/disks/openshell-test-beta-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
}
override_data {
  target = module.worker["beta"].data.google_compute_instance.started[0]
  values = { tags = [], boot_disk = [{ source = "/disks/openshell-test-beta-boot" }], current_status = "RUNNING", instance_id = "456789012346", metadata = { octogee-maintenance = "false", octogee-offline = "456789012346:654323", octogee-state-disk-id = "654323" }, attached_disk = [{ source = "/disks/openshell-test-beta-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
}
override_data {
  target = module.worker["beta"].data.google_compute_instance.isolated[0]
  values = { current_status = "TERMINATED", instance_id = "456789012346", attached_disk = [{ source = "/disks/openshell-test-beta-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
}

run "provision_without_bootstrap_proof" {
  command = apply
  variables { workers = { alpha = var.alpha_live } }
  assert {
    condition     = output.worker_instance_ids.alpha == "456789012345" && length(output.helm_values.workers) == 0
    error_message = "A running instance with no independently confirmed bootstrap must stay out of Helm."
  }
}

run "promote_qualified_worker" {
  command = apply
  assert {
    condition     = output.helm_values.workers.alpha.address == "10.128.0.44"
    error_message = "Publish a confirmed live worker."
  }
}

run "stage_replacement_without_changing_active_identity" {
  command = apply
  variables { workers = { alpha = merge(var.workers.alpha, { retained_boot_disk_id = "654320" }), beta = var.candidate } }
  assert {
    condition     = !module.worker["alpha"].image_lookup_present && module.worker["beta"].image_lookup_present && output.worker_boot_disk_ids.alpha == "654320" && length(output.helm_values.workers) == 1 && output.helm_values.workers.alpha.address == "10.128.0.44" && output.worker_addresses.beta == "10.128.0.45" && module.worker["beta"].state_disk.name != module.worker["alpha"].state_disk.name && module.worker["beta"].instance == null && module.worker["beta"].bootstrap == null
    error_message = "The replacement must have its own disk and address while only the current worker is active."
  }
}

run "provision_replacement_before_qualification" {
  command = apply
  variables { workers = { alpha = merge(var.workers.alpha, { retained_boot_disk_id = "654320" }), beta = var.beta_live } }
  assert {
    condition     = length(output.helm_values.workers) == 1 && !contains(keys(output.helm_values.workers), "beta")
    error_message = "Only the original worker should be discoverable before promotion."
  }
}

run "promote_replacement" {
  command = apply
  variables { workers = { alpha = merge(var.workers.alpha, { retained_boot_disk_id = "654320" }), beta = merge(var.beta_live, { promotion = { instance_id = "456789012346", bootstrap_version = 1 } }) } }
  assert {
    condition     = length(output.helm_values.workers) == 2 && alltrue([for id, version in { alpha = 7, beta = 1 } : module.worker[id].bootstrap.member == "serviceAccount:os-test-${id}@example.iam.gserviceaccount.com" && module.worker[id].bootstrap.secret_id == "openshell-test-${id}-bootstrap-g${version}"]) && output.worker_state_disks.beta.disk_id == "654323" && module.worker["beta"].attached_disk_id == module.worker["beta"].state_disk.disk_id
    error_message = "Both qualified workers must be available for handoff."
  }
}

run "withdraw_retired_worker" {
  command = plan
  variables { workers = { alpha = merge(var.workers.alpha, { promotion = null, retained_boot_disk_id = "654320" }), beta = merge(var.beta_live, { promotion = { instance_id = "456789012346", bootstrap_version = 1 } }) } }
  assert {
    condition     = length(output.helm_values.workers) == 1 && contains(keys(output.helm_values.workers), "beta") && module.worker["alpha"].instance != null && module.worker["beta"].instance != null && module.worker["alpha"].boot_disk != null && module.worker["beta"].boot_disk != null && module.worker["alpha"].service_account != null && module.worker["beta"].service_account != null
    error_message = "Withdrawing a route must preserve both workers' identities and disks."
  }
}

run "reject_original_state_disk_for_beta" {
  module { source = "./worker" }
  providers = { google = google.beta_worker }
  state_key = "substituted"
  command   = plan
  variables {
    worker_id = "beta"
    worker    = merge(var.beta_live, { state_disk_id = "654321" })
  }
  override_data {
    target = data.google_compute_instance.before_activation[0]
    values = { instance_id = "456789012346", metadata = { octogee-offline = "456789012346:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-beta-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  expect_failures = [data.google_compute_disk.initialized[0], data.google_compute_disk.attached[0]]
}

run "reject_replaced_disk_after_attachment" {
  module { source = "./worker" }
  command   = plan
  state_key = "attach"
  variables { worker = var.workers.alpha }
  override_data {
    target = data.google_compute_disk.attached[0]
    values = { disk_id = "99999" }
  }
  expect_failures = [data.google_compute_disk.attached[0]]
}

run "reject_missing_attachment" {
  module { source = "./worker" }
  command   = plan
  state_key = "missing"
  variables { worker = var.workers.alpha }
  override_data {
    target = data.google_compute_disk.attached[0]
    values = { disk_id = "654321", users = [] }
  }
  expect_failures = [data.google_compute_disk.attached[0]]
}

run "reject_incorrect_attachment" {
  module { source = "./worker" }
  command   = plan
  state_key = "incorrect"
  variables { worker = var.workers.alpha }
  override_data {
    target = data.google_compute_disk.attached[0]
    values = { disk_id = "654321", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-beta"] }
  }
  expect_failures = [data.google_compute_disk.attached[0]]
}

run "reserve_before_discard" {
  state_key = "discard"
  command   = apply
  variables { workers = { alpha = var.workers.alpha, beta = var.candidate } }
  assert {
    condition     = length(local.capacity_workers) == 2 && output.worker_addresses.beta == "10.128.0.45" && output.worker_state_disks.beta.disk_id == "654323"
    error_message = "Candidate must first reserve capacity and storage."
  }
}

run "retired_missing_beside_live" {
  override_data {
    target = module.worker["beta"].data.google_service_account.retired[0]
    values = { disabled = true, display_name = "Retired OpenShell worker beta" }
  }
  override_data {
    target = module.worker["beta"].data.google_compute_disk.absent[0]
    values = { disk_id = "654322", users = [] }
  }
  override_data {
    target = module.worker["beta"].data.google_compute_disk.initialized[0]
    values = { disk_id = "654323", users = [] }
  }
  state_key = "gone"
  command   = apply
  variables { workers = { alpha = var.workers.alpha, beta = merge(var.beta_live, { retired = true, retired_removed = true }) } }
  assert {
    condition     = module.worker["beta"].retired && module.worker["beta"].service_account.disabled && !module.worker["beta"].stopping_present && module.worker["beta"].instance == null && output.worker_state_disks.beta.disk_id == "654323" && output.helm_values.workers.alpha.address == "10.128.0.44"
    error_message = "Removed retired VM must not block the live route."
  }
}

run "discard_unprovisioned" {
  state_key = "discard"
  command   = apply
  variables { workers = { alpha = var.workers.alpha, beta = merge(var.candidate, { discarded = true }) } }
  assert {
    condition     = length(local.capacity_workers) == 1 && output.worker_addresses.beta == run.reserve_before_discard.worker_addresses.beta && output.worker_state_disks.beta.disk_id == run.reserve_before_discard.worker_state_disks.beta.disk_id && module.worker["beta"].discarded && module.worker["beta"].instance == null && !module.worker["beta"].image_lookup_present && length(output.helm_values.workers) == 1 && output.helm_values.workers.alpha.address == "10.128.0.44"
    error_message = "Unused candidates must release capacity without activating or disturbing the current route."
  }
}

run "reject_provisioned_discard" {
  command = plan
  variables { workers = { alpha = merge(var.workers.alpha, { discarded = true }) } }
  expect_failures = [var.workers]
}

# Deny rules still apply when activation and attachment checks fail.
run "deny_applies_despite_activation_and_attachment_failure" {
  module { source = "./worker" }
  state_key = "deny_only"
  command   = apply
  variables { worker = var.alpha_live }
  plan_options { target = [google_compute_firewall.deny] }
  override_data {
    target = data.google_compute_disk.attached[0]
    values = { disk_id = "999999", users = [] }
  }
  override_data {
    target = data.google_compute_instance.before_activation[0]
    values = { instance_id = "456789012345", metadata = {}, attached_disk = [] }
  }
  override_data {
    target = data.google_compute_instance.started[0]
    values = { current_status = "TERMINATED" }
  }
  assert {
    condition     = length(google_compute_firewall.deny) == 2 && alltrue([for r in google_compute_firewall.deny : one(r.deny).protocol == "all" && r.priority == 1])
    error_message = "Permanent deny rules must still apply when activation or attachment checks fail."
  }
}

run "seed_allow_for_self_failure_revocation" {
  module { source = "./worker" }
  state_key = "revoke_allow_only"
  command   = apply
  variables { worker = var.alpha_live }
  assert {
    condition     = length(google_compute_firewall.deny) == 2 && length(module.allow) == 1 && length(module.allow[0].allow_rules) == 2 && module.allow[0].disk_iam != null
    error_message = "Live worker must start with deny rules, allow rules, and disk IAM."
  }
}

run "revoke_allow_despite_own_attachment_failure" {
  module { source = "./worker" }
  state_key = "revoke_allow_only"
  command   = apply
  variables { worker = var.alpha_maint }
  plan_options { target = [google_compute_firewall.deny, module.allow[0]] }
  override_data {
    target = data.google_compute_disk.attached[0]
    values = { disk_id = "999999", users = [] }
  }
  override_data {
    target = data.google_compute_instance.isolated[0]
    values = { current_status = "RUNNING" }
  }
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = { instance_id = "456789012345", boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], attached_disk = [], metadata = { octogee-maintenance = "false", octogee-route = "withdrawn", octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" } }
  }
  assert {
    condition     = length(google_compute_firewall.deny) == 2 && length(module.allow) == 0
    error_message = "Targeted deny+allow apply must retain denies and destroy module.allow even when attached and isolated checks fail."
  }
}

override_data {
  target = module.worker["alpha"].data.google_compute_instance.stopping[0]
  values = { instance_id = "456789012345", boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], attached_disk = [], metadata = { octogee-maintenance = "false", octogee-route = "withdrawn", octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" } }
}

# Revoke alpha's allow rules (even when alpha's own attachment fails) and bootstrap/IAM grants despite peer failure.
run "both_have_access" {
  state_key = "isolate"
  command   = apply
  variables { workers = { alpha = var.alpha_live, beta = var.beta_live } }
  assert {
    condition     = length(module.worker["alpha"].deny_rules) == 2 && length(module.worker["beta"].deny_rules) == 2 && length(module.worker["alpha"].allow_rules) == 2 && length(module.worker["beta"].allow_rules) == 2 && module.worker["alpha"].bootstrap != null && module.worker["beta"].bootstrap != null && module.worker["alpha"].disk_iam != null && module.worker["alpha"].instance_iam != null
    error_message = "Both identities should initially have scoped grants."
  }
}

run "revoke_alpha_allow_despite_own_and_peer_attachment_failure" {
  state_key = "isolate"
  command   = apply
  variables { workers = { alpha = var.alpha_maint, beta = var.beta_live } }
  # Sub-resource -target defers child-module outputs; the next run verifies the resulting state before broader isolation.
  plan_options { target = [module.worker["alpha"].google_compute_firewall.deny, module.worker["alpha"].module.allow[0]] }
  override_data {
    target = module.worker["alpha"].data.google_compute_disk.attached[0]
    values = { disk_id = "999999", users = [] }
  }
  override_data {
    target = module.worker["alpha"].data.google_compute_instance.isolated[0]
    values = { current_status = "RUNNING" }
  }
  override_data {
    target = module.worker["beta"].data.google_compute_disk.attached[0]
    values = { disk_id = "999999", users = [] }
  }
  override_data {
    target = module.worker["beta"].data.google_compute_instance.started[0]
    values = { current_status = "TERMINATED" }
  }
}

run "confirm_alpha_allow_revoked_after_targeted_apply" {
  state_key = "isolate"
  command   = plan
  plan_options { refresh = false }
  variables { workers = { alpha = var.alpha_maint, beta = var.beta_live } }
  assert {
    condition     = length(module.worker["alpha"].deny_rules) == 2 && length(module.worker["alpha"].allow_rules) == 0 && module.worker["alpha"].disk_iam == null && length(module.worker["beta"].allow_rules) == 2 && module.worker["beta"].bootstrap != null
    error_message = "Targeted deny+allow apply must retain alpha denies, destroy alpha allow rules and disk IAM, and leave beta untouched."
  }
}

run "isolate_despite_peer_failure" {
  state_key = "isolate"
  command   = apply
  variables { workers = { alpha = var.alpha_maint, beta = var.beta_live } }
  plan_options { target = [module.worker["alpha"]] }
  override_data {
    target = module.worker["beta"].data.google_compute_instance.started[0]
    values = { current_status = "TERMINATED" }
  }
  override_data {
    target = module.worker["beta"].data.google_compute_disk.attached[0]
    values = { disk_id = "999999", users = [] }
  }
  override_data {
    target = module.worker["beta"].module.allow[0].data.google_compute_disk.handoff
    values = { disk_id = "999999", users = [] }
  }
  assert {
    condition     = length(module.worker["alpha"].deny_rules) == 2 && length(module.worker["alpha"].allow_rules) == 0 && module.worker["alpha"].bootstrap == null && module.worker["alpha"].disk_iam == null && module.worker["alpha"].instance_iam == null && module.worker["alpha"].instance.desired_status == "TERMINATED"
    error_message = "Revoking alpha must remove only alpha access and retain deny rules despite peer failure."
  }
}

# Revoke and then rotate alpha while unhealthy beta fails isolated/attached/started and gains no new access.
run "seed_alpha_live_beta_stopped" {
  state_key = "no_peer_gain"
  command   = apply
  variables { workers = { alpha = var.alpha_live, beta = var.beta_maint } }
  assert {
    condition     = length(module.worker["alpha"].allow_rules) == 2 && module.worker["alpha"].bootstrap != null && length(module.worker["beta"].allow_rules) == 0 && module.worker["beta"].bootstrap == null && length(module.worker["beta"].deny_rules) == 2
    error_message = "Seed alpha live and beta stopped with deny rules only."
  }
}

run "revoke_alpha_without_granting_unhealthy_beta" {
  state_key = "no_peer_gain"
  command   = apply
  variables { workers = { alpha = var.alpha_maint, beta = var.beta_live } }
  plan_options { target = [module.worker["alpha"]] }
  override_data {
    target = module.worker["beta"].data.google_compute_disk.attached[0]
    values = { disk_id = "999999", users = [] }
  }
  override_data {
    target = module.worker["beta"].data.google_compute_instance.started[0]
    values = { current_status = "TERMINATED" }
  }
  assert {
    condition     = length(module.worker["alpha"].deny_rules) == 2 && length(module.worker["alpha"].allow_rules) == 0 && module.worker["alpha"].bootstrap == null && module.worker["alpha"].disk_iam == null && module.worker["alpha"].instance_iam == null
    error_message = "Alpha must be isolated without touching unhealthy beta."
  }
}

run "confirm_all_denies_retained_and_beta_ungranted" {
  state_key = "no_peer_gain"
  command   = plan
  variables { workers = { alpha = var.alpha_maint, beta = var.beta_maint } }
  assert {
    condition     = length(module.worker["alpha"].deny_rules) == 2 && length(module.worker["beta"].deny_rules) == 2 && length(module.worker["alpha"].allow_rules) == 0 && length(module.worker["beta"].allow_rules) == 0 && module.worker["alpha"].bootstrap == null && module.worker["beta"].bootstrap == null && module.worker["alpha"].disk_iam == null && module.worker["beta"].disk_iam == null && module.worker["alpha"].instance_iam == null && module.worker["beta"].instance_iam == null
    error_message = "All deny rules must remain intact and unhealthy beta must gain no new access."
  }
}

run "rotate_alpha_despite_peer_isolated_failure" {
  state_key = "no_peer_gain"
  command   = apply
  variables { workers = { alpha = merge(var.alpha_live, { previous_bootstrap_versions = [7], bootstrap_version = 8 }), beta = var.beta_maint } }
  plan_options { target = [module.worker["alpha"]] }
  override_data {
    target = module.worker["alpha"].data.google_compute_instance.stopping[0]
    values = { instance_id = "456789012345", current_status = "TERMINATED", deletion_protection = false, boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }], metadata = { octogee-maintenance = "true", octogee-route = "withdrawn", octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" } }
  }
  override_data {
    target = module.worker["alpha"].module.allow[0].data.google_compute_instance.handoff
    values = { tags = [], boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], current_status = "TERMINATED", instance_id = "456789012345", metadata = { octogee-maintenance = "true", octogee-offline = "456789012345:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  override_data {
    target = module.worker["beta"].data.google_compute_instance.isolated[0]
    values = { current_status = "RUNNING" }
  }
  override_data {
    target = module.worker["beta"].data.google_compute_disk.attached[0]
    values = { disk_id = "999999", users = [] }
  }
  assert {
    condition     = module.worker["alpha"].bootstrap.secret_id == "openshell-test-alpha-bootstrap-g8"
    error_message = "Healthy alpha must rotate its bootstrap grant despite beta failing isolated/attached."
  }
}

run "reject_unhealthy_beta_activation" {
  module { source = "./worker" }
  providers = { google = google.beta_worker }
  command   = plan
  variables {
    worker_id = "beta"
    worker    = var.beta_live
  }
  override_data {
    target = data.google_compute_disk.attached[0]
    values = { disk_id = "999999", users = [] }
  }
  expect_failures = [data.google_compute_disk.attached[0]]
}
