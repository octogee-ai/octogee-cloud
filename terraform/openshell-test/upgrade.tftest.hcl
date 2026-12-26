override_data {
  target = data.google_service_account.quarantined[0]
  values = { disabled = true }
}

override_data {
  target = data.google_compute_disk.initialized[0]
  values = { disk_id = "654321", users = [] }
}

override_data {
  target = data.google_compute_disk.retained_additional["v2"]
  values = { disk_id = "9888", users = [], source_image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
}

mock_provider "external" {
  mock_data "external" { defaults = { result = { isolated = "true" } } }
}

mock_provider "google" {
  source = "./fixtures"
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = {
      instance_id         = "456789012345"
      current_status      = "TERMINATED"
      deletion_protection = false
      metadata = {
        octogee-maintenance       = "true"
        octogee-route             = "withdrawn"
        octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1"
        octogee-worker-id         = "alpha"
        octogee-worker-realm      = "test-alpha"
        octogee-boot-image-id     = "1234567890123456789"
      }
      boot_disk     = [{ source = "/disks/openshell-test-alpha-boot" }]
      attached_disk = []
    }
  }
  override_data {
    target = data.google_compute_disk.boot_attached[0]
    values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  override_data {
    target = module.allow[0].data.google_compute_disk.boot_handoff
    values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  override_data {
    target = data.google_compute_instance.detached[0]
    values = { instance_id = "456789012345", current_status = "TERMINATED", attached_disk = [], metadata = { octogee-maintenance = "true", octogee-route = "withdrawn" } }
  }
  override_data {
    target = data.google_compute_instance.retiring[0]
    values = { instance_id = "456789012345", current_status = "TERMINATED", attached_disk = [], metadata = { octogee-maintenance = "true", octogee-route = "withdrawn" } }
  }
  override_data {
    target = module.allow[0].data.google_compute_instance.handoff
    values = { tags = [], current_status = "TERMINATED", instance_id = "456789012345", metadata = { octogee-maintenance = "true", octogee-offline = "456789012345:654321" }, boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
}

mock_provider "google" {
  alias  = "allow"
  source = "./fixtures"
  override_data {
    target = data.google_compute_disk.boot_handoff
    values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  override_data {
    target = data.google_compute_instance.handoff
    values = { tags = [], current_status = "TERMINATED", instance_id = "456789012345", metadata = { octogee-maintenance = "true", octogee-offline = "456789012345:654321" }, boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
}

mock_provider "google" {
  alias = "running"
  override_data {
    target = data.google_compute_disk.boot_attached[0]
    values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  override_data {
    target = module.allow[0].data.google_compute_disk.boot_handoff
    values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  source = "./fixtures"
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = {
      instance_id    = "456789012345"
      current_status = "RUNNING"
      metadata = {
        octogee-route             = "withdrawn"
        octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1"
        octogee-worker-id         = "alpha"
        octogee-worker-realm      = "test-alpha"
        octogee-boot-image-id     = "1234567890123456789"
      }
      boot_disk     = [{ source = "/disks/openshell-test-alpha-boot" }]
      attached_disk = [{ source = "/disks/openshell-test-alpha-state" }]
    }
  }
  override_data {
    target = data.google_compute_instance.detached[0]
    values = { instance_id = "456789012345", current_status = "TERMINATED", attached_disk = [], metadata = { octogee-maintenance = "true", octogee-route = "withdrawn" } }
  }
  override_data {
    target = data.google_compute_instance.retiring[0]
    values = { instance_id = "456789012345", current_status = "TERMINATED", attached_disk = [], metadata = { octogee-maintenance = "true", octogee-route = "withdrawn" } }
  }
}

mock_provider "google" {
  alias  = "v2"
  source = "./fixtures"
  override_data {
    target = data.google_compute_disk.boot_attached[0]
    values = { disk_id = "9888", source_image_id = "2234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  override_data {
    target = module.allow[0].data.google_compute_disk.boot_handoff
    values = { disk_id = "9888", source_image_id = "2234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  override_resource {
    target = google_compute_instance.worker[0]
    values = { instance_id = "456789012346" }
  }
  override_data {
    target = module.allow[0].data.google_compute_instance.handoff
    values = { tags = [], boot_disk = [{ source = "/disks/os-generation-alpha-v2" }], current_status = "TERMINATED", instance_id = "456789012346", metadata = { octogee-maintenance = "true", octogee-offline = "456789012346:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  override_data {
    target = data.google_compute_instance.started[0]
    values = { tags = [], boot_disk = [{ source = "/disks/os-generation-alpha-v2" }], current_status = "RUNNING", instance_id = "456789012346", metadata = { octogee-maintenance = "false", octogee-offline = "456789012346:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  override_data {
    target = data.google_compute_instance.before_activation[0]
    values = { current_status = "TERMINATED", instance_id = "456789012346", metadata = { octogee-maintenance = "true", octogee-offline = "456789012346:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  override_data {
    target = data.google_compute_instance.detached[0]
    values = { instance_id = "456789012346", current_status = "TERMINATED", attached_disk = [], metadata = { octogee-maintenance = "true", octogee-route = "withdrawn" } }
  }
  override_data {
    target = data.google_compute_instance.retiring[0]
    values = { instance_id = "456789012346", current_status = "TERMINATED", attached_disk = [], metadata = { octogee-maintenance = "true", octogee-route = "withdrawn" } }
  }
}

mock_provider "google" {
  alias  = "rollback"
  source = "./fixtures"
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = {
      instance_id         = "456789012347"
      current_status      = "TERMINATED"
      deletion_protection = false
      metadata = {
        octogee-maintenance       = "true"
        octogee-route             = "withdrawn"
        octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1"
        octogee-worker-id         = "alpha"
        octogee-worker-realm      = "test-alpha"
        octogee-boot-image-id     = "1234567890123456789"
      }
      boot_disk     = [{ source = "/disks/openshell-test-alpha-boot" }]
      attached_disk = []
    }
  }
  override_data {
    target = data.google_compute_disk.boot_attached[0]
    values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  override_data {
    target = module.allow[0].data.google_compute_disk.boot_handoff
    values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  override_resource {
    target = google_compute_instance.worker[0]
    values = { instance_id = "456789012347" }
  }
  override_data {
    target = module.allow[0].data.google_compute_instance.handoff
    values = { tags = [], boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], current_status = "TERMINATED", instance_id = "456789012347", metadata = { octogee-maintenance = "true", octogee-offline = "456789012347:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  override_data {
    target = data.google_compute_instance.started[0]
    values = { tags = [], boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], current_status = "RUNNING", instance_id = "456789012347", metadata = { octogee-maintenance = "false", octogee-offline = "456789012347:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  override_data {
    target = data.google_compute_instance.before_activation[0]
    values = { current_status = "TERMINATED", instance_id = "456789012347", metadata = { octogee-maintenance = "true", octogee-offline = "456789012347:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  override_data {
    target = data.google_compute_instance.detached[0]
    values = { instance_id = "456789012347", current_status = "TERMINATED", attached_disk = [], metadata = { octogee-maintenance = "true", octogee-route = "withdrawn" } }
  }
  override_data {
    target = data.google_compute_instance.retiring[0]
    values = { instance_id = "456789012347", current_status = "TERMINATED", attached_disk = [], metadata = { octogee-maintenance = "true", octogee-route = "withdrawn" } }
  }
}

mock_provider "google" {
  alias  = "published"
  source = "./fixtures"
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = {
      current_status      = "TERMINATED"
      deletion_protection = false
      metadata            = { octogee-maintenance = "true", octogee-route = "published", octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" }
      boot_disk           = [{ source = "/disks/openshell-test-alpha-boot" }]
      attached_disk       = []
    }
  }
  override_data {
    target = data.google_compute_instance.detached[0]
    values = { instance_id = "456789012345", current_status = "TERMINATED", attached_disk = [], metadata = { octogee-maintenance = "true", octogee-route = "withdrawn" } }
  }
  override_data {
    target = data.google_compute_instance.retiring[0]
    values = { instance_id = "456789012345", current_status = "TERMINATED", attached_disk = [], metadata = { octogee-maintenance = "true", octogee-route = "withdrawn" } }
  }
}

variables {
  drain = { maintenance = true, drained_instance_id = "456789012345" }
  recovery = {
    recover_missing       = true
    retained_boot_disk_id = "654320"
    additional_boots      = { v2 = { image_id = "2234567890123456789", image_name = "octogee-openshell-worker-candidate", retained_boot_disk_id = "9888" } }
  }
  project_id            = "example-test"
  project_number        = "123456789012"
  region                = "us-central1"
  network               = "projects/example-test/global/networks/default"
  pod_cidr              = "10.117.0.0/17"
  subnetwork_self_link  = "projects/example-test/regions/us-central1/subnetworks/default"
  disk_reader_role      = "projects/example-test/roles/openshellTestDiskReader"
  instance_reader_role  = "projects/example-test/roles/openshellTestInstanceReader"
  worker_id             = "alpha"
  zone                  = "us-central1-a"
  state_disk_id         = "654321"
  state_disk_name       = "openshell-test-alpha-state"
  selected_boot         = "openshell-test-alpha-boot"
  boot_image_id         = "1234567890123456789"
  boot_disk_id          = "654320"
  service_account_email = "os-test-alpha@example.iam.gserviceaccount.com"
  vm_identity           = "456789012345"
  stopping_maintenance  = "true"
  deny_rule_ids         = ["deny-ingress-alpha", "deny-egress-alpha"]
  candidate             = { image_id = "2234567890123456789", image_name = "octogee-openshell-worker-candidate" }
  worker = {
    provision           = true
    state_disk_id       = "654321"
    expected_address    = "10.128.0.44"
    realm               = "test-alpha"
    image_name          = "octogee-openshell-worker-abc123"
    image_id            = "1234567890123456789"
    bootstrap_secret_id = "openshell-test-alpha-bootstrap"
    bootstrap_version   = 7
  }
}

override_data {
  target = data.google_compute_image.additional["v2"]
  values = { image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
}

override_resource {
  target = google_compute_disk.additional["v2"]
  values = { source_image_id = "2234567890123456789", disk_id = "9888", self_link = "replacement" }
}


override_resource {
  target = google_compute_disk.boot[0]
  values = { disk_id = "654320", source_image_id = "1234567890123456789", self_link = "original" }
}
override_data {
  target = data.google_compute_disk.retained_boot[0]
  values = { disk_id = "654320", users = [], source_image_id = "1234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
}

override_data {
  target = data.google_compute_instance.isolated[0]
  values = { current_status = "TERMINATED", instance_id = "456789012345", attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
}

run "stage_old_boot" {
  module { source = "./worker" }
  command = apply
  assert {
    condition     = (google_compute_instance.worker[0].deletion_policy == "PREVENT" && google_compute_instance.worker[0].deletion_protection && google_secret_manager_secret_iam_member.bootstrap[0].secret_id == "openshell-test-alpha-bootstrap-g7" && output.state_disk.disk_id == "654321" && output.route == null)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "rotate_bootstrap_grant" {
  module { source = "./worker" }
  command = plan
  variables {
    worker = merge(var.worker, {
      previous_bootstrap_versions = [7]
      bootstrap_version           = 8
    })
  }
  assert {
    condition     = (google_compute_instance.worker[0].deletion_protection && google_secret_manager_secret_iam_member.bootstrap[0].secret_id == "openshell-test-alpha-bootstrap-g8" && output.state_disk.disk_id == "654321" && output.route == null)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "drain_for_replacement" {
  module { source = "./worker" }
  command = apply
  variables { worker = merge(var.worker, var.drain, { additional_boots = { v2 = var.candidate } }) }
  providers = { external = external, google = google.running }
  assert {
    condition     = (length(data.google_compute_disk.attached) == 1 && data.google_compute_instance.isolated[0].current_status == "TERMINATED" && !google_compute_instance.worker[0].deletion_protection && google_compute_instance.worker[0].desired_status == "TERMINATED" && output.state_disk.disk_id == "654321" && output.route == null)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "reject_boot_switch_while_stopping" {
  module { source = "./worker" }
  command = plan
  variables { worker = merge(var.worker, var.drain, { additional_boots = { v2 = var.candidate } }, { boot_generation = "v2" }) }
  providers       = { external = external, google = google.running }
  expect_failures = [data.google_compute_instance.stopping[0]]
}

run "reject_running_outgoing_worker" {
  module { source = "./worker" }
  command = plan
  variables {
    worker = merge(var.worker, {
      maintenance      = false
      boot_generation  = "v2"
      additional_boots = { v2 = var.candidate }
    })
  }
  providers       = { external = external, google = google.running }
  expect_failures = [data.google_compute_instance.stopping[0]]
}

run "reject_managed_detachment" {
  module { source = "./worker" }
  command = plan
  variables { worker = merge(var.worker, var.drain, { additional_boots = { v2 = var.candidate } }, { detach_state = true }) }
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = {
      instance_id   = "456789012345", current_status = "TERMINATED", deletion_protection = false
      metadata      = { octogee-maintenance = "true", octogee-route = "withdrawn", octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" }
      boot_disk     = [{ source = "/disks/openshell-test-alpha-boot" }]
      attached_disk = [{ source = "/disks/openshell-test-alpha-state" }]
    }
  }
  expect_failures = [data.google_compute_instance.stopping[0]]
}

run "detach_before_replace_boot" {
  module { source = "./worker" }
  command = apply
  variables { worker = merge(var.worker, var.drain, { additional_boots = { v2 = var.candidate } }, { detach_state = true }) }

  assert {
    condition     = length(data.google_compute_disk.attached) == 0 && google_compute_instance.worker[0].desired_status == "TERMINATED"
    error_message = "Detach only after independently observing shutdown."
  }
}

run "reject_detached_in_place_switch" {
  module { source = "./worker" }
  command = plan
  variables { worker = merge(var.worker, { boot_generation = "v2", additional_boots = { v2 = var.candidate } }) }
  expect_failures = [data.google_compute_instance.stopping[0]]
}

# The outgoing VM must be independently removed before quarantine.
run "quarantine_missing_worker" {
  module { source = "./worker" }
  command = apply
  variables { worker = merge(var.worker, var.recovery, { boot_generation = "v2" }, { quarantine_missing = true }) }
  assert {
    condition = length(google_compute_instance.worker) == 0 && length(google_secret_manager_secret_iam_member.bootstrap) == 0 && (length(module.allow) == 0 && sort([for rule in google_compute_firewall.deny : rule.direction]) == tolist(["EGRESS", "INGRESS"]) &&
    alltrue([for rule in google_compute_firewall.deny : one(rule.deny).protocol == "all" && one(rule.target_service_accounts) == google_service_account.worker[0].email])) && google_service_account.worker[0].disabled && output.boot_disk.disk_id == "654320" && output.additional_boot_disk_ids["alpha/v2"] == "9888"
    error_message = "Quarantine before recreating any VM."
  }
}

run "recover_interrupted_replacement" {
  module { source = "./worker" }
  providers = { external = external, google = google.v2 }
  command   = apply
  variables { worker = merge(var.worker, var.recovery, { boot_generation = "v2" }) }
  assert {
    condition     = !google_service_account.worker[0].disabled && length(module.allow) == 0 && length(google_compute_instance_iam_member.identity) == 0 && sort([for rule in google_compute_firewall.deny : rule.direction]) == tolist(["EGRESS", "INGRESS"]) && alltrue([for rule in google_compute_firewall.deny : one(rule.deny).protocol == "all" && one(rule.target_service_accounts) == google_service_account.worker[0].email]) && length(google_secret_manager_secret_iam_member.bootstrap) == 0 && length(data.google_compute_disk.attached) == 0 && output.boot_disk.disk_id == "654320" && output.additional_boot_disk_ids["alpha/v2"] == "9888" && output.state_disk.disk_id == "654321" && length(data.google_compute_instance.stopping) == 0 && google_compute_instance.worker[0].deletion_protection && google_compute_instance.worker[0].boot_disk[0].source == "replacement" && output.route == null
    error_message = "Recreate only the missing VM from detached pinned storage, without routing."
  }
}

run "retry_recovery_without_grants" {
  module { source = "./worker" }
  providers = { external = external, google = google.v2 }
  override_data {
    target = data.google_service_account.quarantined[0]
    values = { disabled = false }
  }
  command = apply
  variables { worker = merge(var.worker, var.recovery, { boot_generation = "v2" }) }
  override_data {
    target = data.google_compute_disk.retained_additional["v2"]
    values = { disk_id = "9888", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"], source_image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  assert {
    condition     = !google_service_account.worker[0].disabled && length(google_secret_manager_secret_iam_member.bootstrap) == 0 && length(module.allow) == 0 && length(google_compute_instance_iam_member.identity) == 0 && length(data.google_compute_disk.attached) == 0 && google_compute_instance.worker[0].boot_disk[0].source == "replacement" && output.route == null
    error_message = "Retry must preserve quarantine."
  }
}

run "reject_stale_proof_v2" {
  module { source = "./worker" }
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = {
      instance_id    = "456789012346"
      current_status = "TERMINATED", deletion_protection = false
      metadata       = { octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-route = "withdrawn", octogee-maintenance = "true", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1", octogee-boot-image-id = "2234567890123456789" }
      boot_disk      = [{ source = "/disks/os-generation-alpha-v2" }]
    }
  }
  providers = { external = external, google = google.v2 }
  command   = plan
  variables {
    worker = merge(var.worker, {
      boot_generation  = "v2"
      additional_boots = { v2 = var.candidate }
    })
  }
  override_data {
    target = data.google_compute_instance.before_activation[0]
    values = { current_status = "TERMINATED", instance_id = "456789012346", metadata = { octogee-maintenance = "true", octogee-offline = "456789012345:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  expect_failures = [data.google_compute_instance.before_activation[0]]
}

run "activate_recovered_v2" {
  module { source = "./worker" }
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = {
      instance_id    = "456789012346"
      current_status = "TERMINATED", deletion_protection = false
      metadata       = { octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-route = "withdrawn", octogee-maintenance = "true", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1", octogee-boot-image-id = "2234567890123456789" }
      boot_disk      = [{ source = "/disks/os-generation-alpha-v2" }]
    }
  }
  providers = { external = external, google = google.v2 }
  command   = apply
  variables {
    worker = merge(var.worker, {
      boot_generation  = "v2"
      additional_boots = { v2 = var.candidate }
    })
  }
  assert {
    condition = (length(data.google_compute_disk.attached) == 1 &&
      terraform_data.boot_identity["alpha"].triggers_replace == "654320" &&
      terraform_data.boot_identity["alpha/v2"].triggers_replace == "9888" &&
      one(data.google_compute_instance.before_activation[0].attached_disk).device_name == "openshell-state" &&
      tostring(data.google_compute_disk.attached[0].disk_id) == tostring(google_compute_disk.state.disk_id) &&
    google_compute_instance.worker[0].boot_disk[0].source == google_compute_disk.additional["v2"].self_link && google_compute_instance.worker[0].metadata["octogee-boot-image-id"] == "2234567890123456789" && output.state_disk.disk_id == "654321" && output.route == null)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "drain_for_rollback" {
  module { source = "./worker" }
  override_data {
    target = data.google_compute_instance.isolated[0]
    values = { current_status = "TERMINATED", instance_id = "456789012346", attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  providers = { external = external, google = google.v2 }
  command   = apply
  variables { worker = merge(var.worker, var.drain, { drained_instance_id = "456789012346" }, { additional_boots = { v2 = var.candidate } }, { boot_generation = "v2" }) }
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = {
      instance_id    = "456789012346"
      current_status = "RUNNING"
      metadata = {
        octogee-route             = "withdrawn"
        octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1"
        octogee-worker-id         = "alpha"
        octogee-worker-realm      = "test-alpha"
        octogee-boot-image-id     = "2234567890123456789"
      }
      boot_disk     = [{ source = "/disks/os-generation-alpha-v2" }]
      attached_disk = [{ source = "/disks/openshell-test-alpha-state" }]
    }
  }
  assert {
    condition     = (length(data.google_compute_disk.attached) == 1 && data.google_compute_instance.isolated[0].current_status == "TERMINATED" && !google_compute_instance.worker[0].deletion_protection && output.state_disk.disk_id == "654321" && output.route == null)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "detach_before_rollback_boot" {
  module { source = "./worker" }
  command = apply
  variables { worker = merge(var.worker, var.drain, { drained_instance_id = "456789012346" }, { additional_boots = { v2 = var.candidate } }, { boot_generation = "v2" }, { detach_state = true }) }
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = {
      instance_id   = "456789012346", current_status = "TERMINATED", deletion_protection = false
      metadata      = { octogee-maintenance = "true", octogee-route = "withdrawn", octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-boot-image-id = "2234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" }
      boot_disk     = [{ source = "/disks/os-generation-alpha-v2" }]
      attached_disk = []
    }
  }
  providers = { external = external, google = google.v2 }
  assert {
    condition     = length(data.google_compute_disk.attached) == 0 && google_compute_instance.worker[0].desired_status == "TERMINATED"
    error_message = "Detach only after independently observing shutdown."
  }
}

run "quarantine_rollback" {
  module { source = "./worker" }
  command = apply
  variables { worker = merge(var.worker, var.recovery, { quarantine_missing = true }) }
}

run "recover_rollback" {
  module { source = "./worker" }
  providers = { external = external, google = google.rollback }
  command   = apply
  variables { worker = merge(var.worker, var.recovery) }
}

run "reject_stale_proof_original" {
  module { source = "./worker" }
  providers = { external = external, google = google.rollback }
  command   = plan
  variables {
    worker = merge(var.worker, {
      additional_boots = { v2 = var.candidate }
    })
  }
  override_data {
    target = data.google_compute_instance.before_activation[0]
    values = { current_status = "TERMINATED", instance_id = "456789012347", metadata = { octogee-maintenance = "true", octogee-offline = "456789012346:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  expect_failures = [data.google_compute_instance.before_activation[0]]
}

run "activate_recovered_original" {
  module { source = "./worker" }
  providers = { external = external, google = google.rollback }
  command   = apply
  variables {
    worker = merge(var.worker, {
      additional_boots = { v2 = var.candidate }
    })
  }
  assert {
    condition = (length(data.google_compute_disk.attached) == 1 &&
      terraform_data.boot_identity["alpha"].triggers_replace == "654320" &&
      terraform_data.boot_identity["alpha/v2"].triggers_replace == "9888" &&
      one(data.google_compute_instance.before_activation[0].attached_disk).device_name == "openshell-state" &&
      tostring(data.google_compute_disk.attached[0].disk_id) == tostring(google_compute_disk.state.disk_id) &&
    google_compute_instance.worker[0].boot_disk[0].source == google_compute_disk.boot[0].self_link && output.state_disk.disk_id == "654321" && output.route == null)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "stop_before_retirement" {
  module { source = "./worker" }
  override_data {
    target = data.google_compute_instance.isolated[0]
    values = { current_status = "TERMINATED", instance_id = "456789012347", attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  providers = { external = external, google = google.rollback }
  command   = apply
  variables { worker = merge(var.worker, var.drain, { drained_instance_id = "456789012347" }, { additional_boots = { v2 = var.candidate } }) }
  assert {
    condition     = (length(data.google_compute_disk.attached) == 1 && data.google_compute_instance.isolated[0].current_status == "TERMINATED" && !google_compute_instance.worker[0].deletion_protection && google_compute_instance.worker[0].desired_status == "TERMINATED" && output.state_disk.disk_id == "654321" && output.route == null)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "detach_before_retire_keep_disks" {
  module { source = "./worker" }
  providers = { external = external, google = google.rollback }
  command   = apply
  variables { worker = merge(var.worker, var.drain, { drained_instance_id = "456789012347" }, { additional_boots = { v2 = var.candidate } }, { detach_state = true }) }

  assert {
    condition     = length(data.google_compute_disk.attached) == 0 && google_compute_instance.worker[0].desired_status == "TERMINATED"
    error_message = "Detach only after independently observing shutdown."
  }
}

run "retire_keep_disks" {
  module { source = "./worker" }
  providers = { external = external, google = google.rollback }
  command   = apply
  variables {
    worker = merge(var.worker, {
      retired          = true
      additional_boots = { v2 = var.candidate }
    })
  }
  assert {
    condition = (google_service_account.worker[0].disabled && (length(module.allow) == 0 && sort([for rule in google_compute_firewall.deny : rule.direction]) == tolist(["EGRESS", "INGRESS"]) &&
    alltrue([for rule in google_compute_firewall.deny : one(rule.deny).protocol == "all" && one(rule.target_service_accounts) == google_service_account.worker[0].email])) && length(google_secret_manager_secret_iam_member.bootstrap) == 0 && google_compute_instance.worker[0].desired_status == "TERMINATED" && output.state_disk.disk_id == "654321" && output.route == null)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "retain_additional_after_source_removal" {
  module { source = "./worker" }
  providers = { external = external, google = google.rollback }
  command   = apply
  variables {
    worker = merge(var.worker, {
      retired          = true
      additional_boots = { v2 = merge(var.candidate, { retained_boot_disk_id = "9888" }) }
    })
  }
  override_data {
    target = data.google_compute_disk.retained_additional["v2"]
    values = { disk_id = "9888", source_image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  assert {
    condition = (length(data.google_compute_image.additional) == 0 && output.additional_boot_disk_ids["alpha/v2"] == "9888" && google_service_account.worker[0].disabled && (length(module.allow) == 0 && sort([for rule in google_compute_firewall.deny : rule.direction]) == tolist(["EGRESS", "INGRESS"]) &&
    alltrue([for rule in google_compute_firewall.deny : one(rule.deny).protocol == "all" && one(rule.target_service_accounts) == google_service_account.worker[0].email])) && length(google_secret_manager_secret_iam_member.bootstrap) == 0 && google_compute_instance.worker[0].desired_status == "TERMINATED" && output.state_disk.disk_id == "654321" && output.route == null)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "reject_replaced_retained_additional" {
  module { source = "./worker" }
  providers = { external = external, google = google.rollback }
  command   = plan
  variables {
    worker = merge(var.worker, {
      retired          = true
      additional_boots = { v2 = merge(var.candidate, { retained_boot_disk_id = "9888" }) }
    })
  }
  override_data {
    target = data.google_compute_disk.retained_additional["v2"]
    values = { disk_id = "9887", source_image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  expect_failures = [data.google_compute_disk.retained_additional["v2"]]
}

run "seed_established_recovery" {
  module { source = "./worker" }
  state_key = "recover"
  command   = apply
  variables {
    worker = merge(var.worker, { additional_boots = { v2 = var.candidate } })
  }
  assert {
    condition     = length(google_secret_manager_secret_iam_member.bootstrap) == 1 && output.boot_disk.disk_id == "654320" && output.additional_boot_disk_ids["alpha/v2"] == "9888"
    error_message = "Seed existing identities and both generations before loss."
  }
}
run "deny_unquarantined_recovery" {
  module { source = "./worker" }
  providers = { external = external, google = google.v2 }
  override_data {
    target = data.google_service_account.quarantined[0]
    values = { disabled = false }
  }
  command   = plan
  state_key = "recover"
  variables { worker = merge(var.worker, var.recovery, { boot_generation = "v2" }) }
  expect_failures = [terraform_data.recovery_attempt[0]]
}

run "reject_recovery_of_attached_worker" {
  module { source = "./worker" }
  override_data {
    target = data.google_compute_disk.initialized[0]
    values = { disk_id = "654321", users = ["other"] }
  }
  command = plan
  override_data {
    target = data.google_compute_disk.retained_boot[0]
    values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha-foreign"], labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  state_key = "busy"
  variables {
    worker = merge(var.worker, { recover_missing = true, retained_boot_disk_id = "654320" })
  }
  expect_failures = [data.google_compute_disk.initialized[0], data.google_compute_disk.retained_boot[0]]
}

run "first_boot_without_grants_or_state" {
  module { source = "./worker" }
  command   = apply
  state_key = "new"
  variables {
    worker = merge(var.worker, { initial_boot = true })
  }
  assert {
    condition = length(data.google_compute_disk.attached) == 0 && length(google_secret_manager_secret_iam_member.bootstrap) == 0 && length(data.google_compute_instance.stopping) == 0 && length(module.allow) == 0 && length(google_compute_instance_iam_member.identity) == 0 && (sort([for rule in google_compute_firewall.deny : rule.direction]) == tolist(["EGRESS", "INGRESS"]) &&
    alltrue([for rule in google_compute_firewall.deny : one(rule.deny).protocol == "all" && one(rule.target_service_accounts) == google_service_account.worker[0].email]))
    error_message = "Initial boot must have no state, API grants or network allow rules."
  }
}

run "deny_unverified_first_activation" {
  module { source = "./worker" }
  command   = plan
  state_key = "new"
  override_data {
    target = data.google_compute_instance.before_activation[0]
    values = { instance_id = "456789012345", current_status = "RUNNING", metadata = { octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  expect_failures = [data.google_compute_instance.before_activation[0]]
}

run "verify_offline" {
  module { source = "./worker" }
  command   = apply
  state_key = "new"
  variables { worker = merge(var.worker, var.drain) }
  override_data {
    target = data.google_compute_instance.before_activation[0]
    values = { instance_id = "456789012345", current_status = "TERMINATED", metadata = { octogee-maintenance = "true", octogee-route = "withdrawn", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  assert {
    condition     = google_compute_instance.worker[0].metadata["octogee-offline"] == "456789012345:654321" && length(google_secret_manager_secret_iam_member.bootstrap) == 0
    error_message = "Verify offline before grants."
  }
}

run "normal_provision_requires_existing_original" {
  module { source = "./worker" }
  command   = apply
  state_key = "new"
  assert {
    condition     = length(data.google_compute_instance.stopping) == 1 && length(terraform_data.established) == 1
    error_message = "Initial generation must establish an irreversible live lookup requirement."
  }
}

run "deny_recreated_vm" {
  module { source = "./worker" }
  command   = plan
  state_key = "new"
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = { instance_id = "456789012346", boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], metadata = { octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" } }
  }
  expect_failures = [terraform_data.vm_identity[0]]
}

run "reject_missing_original" {
  module { source = "./worker" }
  command   = plan
  state_key = "new"
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = { metadata = {}, boot_disk = [] }
  }
  expect_failures = [data.google_compute_instance.stopping[0]]
}

run "reject_substitution_during_rollback" {
  module { source = "./worker" }
  command   = apply
  state_key = "rollback"
  variables {
    worker = merge(var.worker, { retained_boot_disk_id = "654320", additional_boots = { v2 = var.candidate } })
  }
  override_data {
    target = data.google_compute_disk.boot_attached[0]
    values = { disk_id = "654322", source_image_id = "1234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  expect_failures = [data.google_compute_disk.boot_attached[0]]
}


run "retry_original_generation" {
  module { source = "./worker" }
  command   = apply
  state_key = "original_recovery"
  variables {
    worker = merge(var.worker, { recover_missing = true, retained_boot_disk_id = "654320" })
  }
  assert {
    condition     = !google_service_account.worker[0].disabled && length(data.google_compute_disk.attached) == 0 && output.route == null
    error_message = "Original generation recovery must remain quarantined."
  }
}

run "reject_published_boot_switch" {
  module { source = "./worker" }
  command   = plan
  state_key = "published"
  variables {
    worker = merge(var.worker, { boot_generation = "v2", additional_boots = { v2 = var.candidate } })
  }
  providers       = { external = external, google = google.published }
  expect_failures = [data.google_compute_instance.stopping[0]]
}

run "reject_published_credential_switch" {
  module { source = "./worker" }
  command   = plan
  state_key = "published"
  variables {
    worker = merge(var.worker, { bootstrap_version = 8 })
  }
  providers       = { external = external, google = google.published }
  expect_failures = [data.google_compute_instance.stopping[0]]
}

run "deny_restarted_attachment" {
  module { source = "./worker" }
  command   = apply
  state_key = "restarted"
  variables { worker = merge(var.worker, var.drain) }
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = { instance_id = "456789012345", metadata = { octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-route = "withdrawn", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" }, boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], attached_disk = [] }
  }
  override_data {
    target = data.google_compute_instance.isolated[0]
    values = { current_status = "RUNNING", instance_id = "456789012345" }
  }
  expect_failures = [data.google_compute_instance.isolated[0]]
}

run "reject_partial_quarantine" {
  module { source = "./worker" }
  command   = plan
  state_key = "partial"
  variables { worker = merge(var.worker, { recover_missing = true, retained_boot_disk_id = "654320" }) }
  override_data {
    target = data.external.revocations[0]
    values = { result = { isolated = "false" } }
  }
  expect_failures = [data.external.revocations[0]]
}

run "reject_detached_skip_retirement" {
  module { source = "./worker" }
  command   = plan
  state_key = "new"
  variables { worker = merge(var.worker, { retired = true, retired_removed = true }) }
  override_data {
    target = data.google_compute_disk.absent[0]
    values = { users = [], disk_id = "654320" }
  }
  override_data {
    target = data.google_service_account.retired[0]
    values = { disabled = true, display_name = "OpenShell TEST worker alpha" }
  }
  expect_failures = [data.google_service_account.retired[0]]
}

run "reject_disk_changed_at_handoff" {
  module { source = "./worker/allow" }
  providers = { google = google.allow }
  command   = apply
  state_key = "handoff"
  override_data {
    target = data.google_compute_disk.handoff
    values = { disk_id = "654999", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  expect_failures = [data.google_compute_disk.handoff]
}

run "reject_disk_changed_at_started" {
  module { source = "./worker" }
  command   = apply
  state_key = "started"
  override_data {
    target = data.google_compute_disk.started[0]
    values = { disk_id = "654999", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  expect_failures = [data.google_compute_disk.started[0]]
}

run "reject_restart_during_handoff" {
  module { source = "./worker/allow" }
  providers = { google = google.allow }
  command   = apply
  state_key = "restart"
  override_data {
    target = data.google_compute_instance.handoff
    values = { tags = [], boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], current_status = "RUNNING", instance_id = "456789012345", metadata = { octogee-maintenance = "true", octogee-offline = "456789012345:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  expect_failures = [data.google_compute_instance.handoff]
}

run "reject_remap_during_handoff" {
  module { source = "./worker/allow" }
  providers = { google = google.allow }
  command   = apply
  state_key = "remap"
  override_data {
    target = data.google_compute_instance.handoff
    values = { tags = [], boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], current_status = "TERMINATED", instance_id = "456789012345", metadata = { octogee-maintenance = "true", octogee-offline = "456789012345:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_ONLY" }] }
  }
  expect_failures = [data.google_compute_instance.handoff]
}

run "reject_grant_restored_during_apply" {
  module { source = "./worker" }
  command   = apply
  state_key = "partial"
  variables { worker = merge(var.worker, { recover_missing = true, retained_boot_disk_id = "654320" }) }
  override_data {
    target = data.external.apply_revocations[0]
    values = { result = { isolated = "false" } }
  }
  expect_failures = [data.external.apply_revocations[0]]
}

run "reject_restart_retiring" {
  module { source = "./worker" }
  command   = apply
  state_key = "retiring"
  variables { worker = merge(var.worker, { retired = true }) }
  override_data {
    target = data.google_compute_instance.retiring[0]
    values = { instance_id = "456789012345", current_status = "RUNNING", attached_disk = [], metadata = { octogee-maintenance = "true", octogee-route = "withdrawn" } }
  }
  expect_failures = [data.google_compute_instance.retiring[0]]
}

run "reject_restart_detached" {
  module { source = "./worker" }
  command   = apply
  state_key = "detached"
  variables { worker = merge(var.worker, { retired = true }) }
  override_data {
    target = data.google_compute_instance.detached[0]
    values = { instance_id = "456789012345", current_status = "RUNNING", attached_disk = [], metadata = { octogee-maintenance = "true", octogee-route = "withdrawn" } }
  }
  expect_failures = [data.google_compute_instance.detached[0]]
}

run "reject_boot_swapped_at_handoff" {
  module { source = "./worker/allow" }
  providers = { google = google.allow }
  command   = apply
  state_key = "boot"
  override_data {
    target = data.google_compute_disk.boot_handoff
    values = { disk_id = "999999", source_image_id = "1234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  expect_failures = [data.google_compute_disk.boot_handoff]
}

run "reject_started_read_only" {
  module { source = "./worker" }
  command   = apply
  state_key = "started_read_only"
  override_data {
    target = data.google_compute_instance.started[0]
    values = { tags = [], boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], current_status = "RUNNING", instance_id = "456789012345", metadata = { octogee-maintenance = "false", octogee-offline = "456789012345:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_ONLY" }] }
  }
  expect_failures = [data.google_compute_instance.started[0]]
}

run "reject_started_maintenance" {
  module { source = "./worker" }
  command   = apply
  state_key = "started_maintenance"
  override_data {
    target = data.google_compute_instance.started[0]
    values = { tags = [], boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], current_status = "RUNNING", instance_id = "456789012345", metadata = { octogee-maintenance = "true", octogee-offline = "456789012345:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  expect_failures = [data.google_compute_instance.started[0]]
}

run "reject_started_offline" {
  module { source = "./worker" }
  command   = apply
  state_key = "started_offline"
  override_data {
    target = data.google_compute_instance.started[0]
    values = { tags = [], boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], current_status = "RUNNING", instance_id = "456789012345", metadata = { octogee-maintenance = "false", octogee-offline = "456789012347:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  expect_failures = [data.google_compute_instance.started[0]]
}

run "reject_started_disk_identity" {
  module { source = "./worker" }
  command   = apply
  state_key = "started_disk_identity"
  override_data {
    target = data.google_compute_instance.started[0]
    values = { tags = [], boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], current_status = "RUNNING", instance_id = "456789012345", metadata = { octogee-maintenance = "false", octogee-offline = "456789012345:654321", octogee-state-disk-id = "654322" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  expect_failures = [data.google_compute_instance.started[0]]
}

run "reject_unsafe_handoff" {
  module { source = "./worker/allow" }
  providers = { google = google.allow }
  command   = apply
  state_key = "unsafe_handoff"
  override_data {
    target = data.google_compute_instance.handoff
    values = { tags = [], boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], current_status = "RUNNING", instance_id = "456789012345", metadata = { octogee-maintenance = "false", octogee-offline = "456789012345:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  expect_failures = [data.google_compute_instance.handoff]
}

run "reject_mismatched_state_disk_name" {
  module { source = "./worker/allow" }
  providers = { google = google.allow }
  command   = plan
  state_key = "allow_disk_name"
  variables { state_disk_name = "openshell-test-other-state" }
  expect_failures = [google_compute_disk_iam_member.identity]
}

run "reject_missing_maintenance_at_handoff" {
  module { source = "./worker/allow" }
  providers = { google = google.allow }
  command   = apply
  state_key = "allow_missing_maint"
  variables { stopping_maintenance = "false" }
  override_data {
    target = data.google_compute_instance.handoff
    values = { tags = [], boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], current_status = "RUNNING", instance_id = "456789012345", metadata = { octogee-offline = "456789012345:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  expect_failures = [data.google_compute_instance.handoff]
}

run "reject_empty_stopping_maintenance_at_handoff" {
  module { source = "./worker/allow" }
  providers = { google = google.allow }
  command   = apply
  state_key = "allow_empty_stopping"
  variables { stopping_maintenance = "" }
  override_data {
    target = data.google_compute_instance.handoff
    values = { tags = [], boot_disk = [{ source = "/disks/openshell-test-alpha-boot" }], current_status = "RUNNING", instance_id = "456789012345", metadata = { octogee-maintenance = "false", octogee-offline = "456789012345:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  expect_failures = [data.google_compute_instance.handoff]
}

run "reject_duplicate_deny_rule_ids" {
  module { source = "./worker/allow" }
  providers = { google = google.allow }
  command   = plan
  state_key = "allow_dup_deny"
  variables { deny_rule_ids = ["deny-ingress-alpha", "deny-ingress-alpha"] }
  expect_failures = [google_compute_firewall.allow]
}

run "reject_empty_deny_rule_ids" {
  module { source = "./worker/allow" }
  providers = { google = google.allow }
  command   = plan
  state_key = "allow_empty_deny"
  variables { deny_rule_ids = ["", ""] }
  expect_failures = [google_compute_firewall.allow]
}

run "reject_extra_deny_rule_ids" {
  module { source = "./worker/allow" }
  providers = { google = google.allow }
  command   = plan
  state_key = "allow_extra_deny"
  variables { deny_rule_ids = ["deny-ingress-alpha", "deny-egress-alpha", ""] }
  expect_failures = [google_compute_firewall.allow]
}

run "reject_whitespace_deny_rule_ids" {
  module { source = "./worker/allow" }
  providers = { google = google.allow }
  command   = plan
  state_key = "allow_ws_deny"
  variables { deny_rule_ids = [" ", "\t"] }
  expect_failures = [google_compute_firewall.allow]
}

run "reject_null_deny_rule_id" {
  module { source = "./worker/allow" }
  providers = { google = google.allow }
  command   = plan
  state_key = "allow_null_deny"
  variables { deny_rule_ids = ["deny-ingress-alpha", null] }
  expect_failures = [google_compute_firewall.allow]
}

run "reject_attached_unselected_boot_on_removal" {
  module { source = "./worker" }
  command   = apply
  state_key = "recover"
  variables { worker = merge(var.worker, { retired = true, retired_removed = true, boot_generation = "v2", additional_boots = { v2 = var.candidate, base = merge(var.candidate, { image_id = "1234567890123456789" }) } }) }
  override_resource {
    target = google_compute_disk.additional["base"]
    values = { disk_id = "9889", source_image_id = "1234567890123456789" }
  }
  override_data {
    target = data.google_compute_disk.absent[0]
    values = { users = [], disk_id = "9888" }
  }
  override_data {
    target = data.google_compute_disk.absent_unselected["base"]
    values = { users = [], disk_id = "9889" }
  }
  override_data {
    target = data.google_compute_disk.absent_unselected["_base"]
    values = { users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"], disk_id = "654320" }
  }
  override_data {
    target = data.google_service_account.retired[0]
    values = { disabled = true, display_name = "Retired OpenShell worker alpha" }
  }
  expect_failures = [data.google_compute_disk.absent_unselected["_base"]]
}
