mock_provider "google" {
  override_during = plan

  source = "./fixtures"
}

mock_provider "google" {
  alias  = "actual"
  source = "./fixtures"
}

variables {
  project_id = "example-test"
  enabled    = true
  workers = {
    alpha = {
      provision           = true
      state_disk_id       = "654321"
      promotion           = { instance_id = "456789012345", bootstrap_version = 7 }
      expected_address    = "10.128.0.44"
      realm               = "test-alpha"
      image_name          = "octogee-openshell-worker-abc123"
      image_id            = "1234567890123456789"
      bootstrap_secret_id = "openshell-test-alpha-bootstrap"
      bootstrap_version   = 7
    }
  }
}

run "disabled_remains_inert" {
  command = plan
  variables { enabled = false }
  assert {
    condition     = length(local.worker_routes) == 0 && length(google_compute_instance.worker) == 0 && length(google_compute_firewall.worker) == 0 && length(google_secret_manager_secret_iam_member.bootstrap) == 0
    error_message = "Disabled installations must not create worker resources."
  }
}

run "private_worker" {
  providers = { google = google.actual }
  state_key = "private"
  command   = apply
  assert {
    condition = (one(google_project_iam_custom_role.instance_reader[0].permissions) == "compute.instances.get" &&
      one(google_project_iam_custom_role.disk_reader[0].permissions) == "compute.disks.get" &&
      google_compute_disk_iam_member.identity["alpha"].name == "openshell-test-alpha-state" &&
      google_compute_instance_iam_member.identity["alpha"].instance_name == "openshell-test-alpha" &&
      google_compute_instance_iam_member.identity["alpha"].member == "serviceAccount:${google_service_account.worker["alpha"].email}" &&
      google_compute_disk_iam_member.identity["alpha"].member == "serviceAccount:${google_service_account.worker["alpha"].email}" &&
      google_compute_instance_iam_member.identity["alpha"].role == google_project_iam_custom_role.instance_reader[0].name &&
    google_compute_disk_iam_member.identity["alpha"].role == google_project_iam_custom_role.disk_reader[0].name)
    error_message = "Scope identity checks to each worker's own instance and state disk."
  }
  assert {
    condition     = local.worker_routes["alpha"].realm == "test-alpha" && local.worker_routes["alpha"].address == "10.128.0.44"
    error_message = "Must publish the reserved private route."
  }
  assert {
    condition = alltrue([for vm in google_compute_instance.worker :
      vm.project == "example-test" && vm.zone == "us-central1-a" && vm.deletion_protection &&
      length(vm.network_interface) == 1 && length(vm.network_interface[0].access_config) == 0 &&
      vm.network_interface[0].stack_type == "IPV4_ONLY" && !vm.can_ip_forward &&
      vm.shielded_instance_config[0].enable_secure_boot && vm.shielded_instance_config[0].enable_vtpm &&
      vm.metadata["octogee-worker-mode"] == "workspace-only" &&
      vm.metadata["octogee-bootstrap-version"] == "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" &&
      vm.metadata["block-project-ssh-keys"] == "true" && !contains(keys(vm.metadata), "startup-script") &&
      one(data.google_compute_instance.before_activation["alpha"].attached_disk).device_name == "openshell-state" &&
    !vm.boot_disk[0].auto_delete])
    error_message = "Worker must be private and shielded, with durable state and no embedded bootstrap script."
  }
  assert {
    condition = (google_compute_disk.state["alpha"].deletion_policy == "PREVENT" && google_compute_disk.boot["alpha"].deletion_policy == "PREVENT" &&
      google_secret_manager_secret_iam_member.bootstrap["alpha"].secret_id == "openshell-test-alpha-bootstrap-g7" &&
      data.google_secret_manager_secret_version.bootstrap["alpha"].fetch_secret_data == false &&
      one(google_secret_manager_secret_iam_member.bootstrap["alpha"].condition).expression == "resource.name == 'projects/123456789012/secrets/openshell-test-alpha-bootstrap-g7/versions/1'" &&
      google_secret_manager_secret_iam_member.bootstrap["alpha"].role == "roles/secretmanager.secretAccessor" &&
    google_secret_manager_secret_iam_member.bootstrap["alpha"].member == "serviceAccount:${google_service_account.worker["alpha"].email}")
    error_message = "Preserve disks and grant only worker-specific secret access."
  }
  assert {
    condition = (length(google_compute_firewall.worker) == 4 &&
      alltrue([for rule in google_compute_firewall.worker : toset(rule.target_service_accounts) == toset([google_service_account.worker["alpha"].email])]) &&
      one(google_compute_firewall.worker["ingress"].source_ranges) == "10.117.0.0/17" &&
      one(one(google_compute_firewall.worker["ingress"].allow).ports) == "17670" &&
      one(google_compute_firewall.worker["egress"].destination_ranges) == "199.36.153.4/30" &&
      one(one(google_compute_firewall.worker["egress"].allow).ports) == "443" &&
      one(google_compute_firewall.worker["deny-ingress-alpha"].source_ranges) == "0.0.0.0/0" &&
      one(google_compute_firewall.worker["deny-egress-alpha"].destination_ranges) == "0.0.0.0/0" &&
    alltrue([for name in ["ingress", "egress"] : one(google_compute_firewall.worker[name].allow).protocol == "tcp" && google_compute_firewall.worker[name].direction == upper(name) && google_compute_firewall.worker["deny-${name}-alpha"].direction == upper(name) && google_compute_firewall.worker[name].priority < google_compute_firewall.worker["deny-${name}-alpha"].priority && one(google_compute_firewall.worker["deny-${name}-alpha"].deny).protocol == "all"]))
    error_message = "Both directions must default deny and allow only pod mTLS or restricted API access."
  }
}

run "deny_second_bootstrap_version" {
  command = plan
  override_data {
    target = data.google_secret_manager_secret_version.bootstrap["alpha"]
    values = { version = "2", enabled = true }
  }
  expect_failures = [data.google_secret_manager_secret_version.bootstrap["alpha"]]
}

run "reject_builder_image" {
  command = plan
  override_data {
    target = data.google_compute_image.worker["alpha"]
    values = { image_id = "1234567890123456789", labels = { role = "builder", environment = "test", openshell = "0-1-12", mode = "workspace-only" } }
  }
  expect_failures = [data.google_compute_image.worker["alpha"]]
}

run "reject_replaced_image" {
  command = plan
  override_data {
    target = data.google_compute_image.worker["alpha"]
    values = { image_id = "3333333333333333333", labels = { role = "openshell-worker", environment = "test", openshell = "0-1-12", mode = "workspace-only" } }
  }
  expect_failures = [data.google_compute_image.worker["alpha"]]
}

run "reject_boot_disk_origin_change" {
  command = plan
  override_resource {
    override_during = plan
    target          = google_compute_disk.boot["alpha"]
    values          = { source_image_id = "5555555555555555555" }
  }
  expect_failures = [google_compute_disk.boot["alpha"]]
}

run "private_google_access_required" {
  command = plan
  override_data {
    target = data.google_compute_subnetwork.worker[0]
    values = { private_ip_google_access = false, network = "projects/example-test/global/networks/default", ip_cidr_range = "10.128.0.0/20" }
  }
  expect_failures = [data.google_compute_subnetwork.worker[0]]
}

run "reject_secret_rebinding" {
  command = plan
  variables {
    workers = {
      alpha = merge(var.workers.alpha, { provision = false, promotion = null, state_disk_id = null, expected_address = null, bootstrap_secret_id = "openshell-test-other-bootstrap" })
    }
  }
  expect_failures = [var.workers]
}

run "reserve_address_before_bootstrap" {
  command = plan
  variables {
    workers = {
      alpha = merge(var.workers.alpha, { provision = false, promotion = null, state_disk_id = null, expected_address = null })
    }
  }
  assert {
    condition = (
      output.worker_addresses["alpha"] == "10.128.0.44" && length(output.helm_values.workers) == 0 &&
      length(google_compute_instance.worker) == 0 && length(google_compute_disk.boot) == 0 &&
      google_compute_disk.state["alpha"].name == "openshell-test-alpha-state" &&
      google_compute_disk.state["alpha"].zone == "us-central1-a" &&
      length(google_compute_firewall.worker) == 0 && length(google_service_account.worker) == 0 &&
      length(google_secret_manager_secret_iam_member.bootstrap) == 0
    )
    error_message = "Stage a private IP and dedicated state disk before creating IAM, boot disks, VMs or routes."
  }
}

run "reject_stale_certificate_address" {
  command = plan
  override_resource {
    target          = google_compute_address.worker["alpha"]
    override_during = plan
    values          = { address = "10.128.0.45" }
  }
  expect_failures = [google_compute_address.worker["alpha"]]
}

run "reject_subnet_drift" {
  command = plan
  override_data {
    target = data.google_compute_subnetwork.worker[0]
    values = { ip_cidr_range = "10.129.0.0/20", private_ip_google_access = true, network = "projects/example-test/global/networks/default" }
  }
  expect_failures = [data.google_compute_subnetwork.worker[0]]
}

run "incomplete_activation_after_reservation" {
  command = plan
  override_resource {
    target          = google_compute_instance.worker["alpha"]
    override_during = plan
    values          = { instance_id = "", current_status = "RUNNING" }
  }
  assert {
    condition     = output.worker_addresses["alpha"] == "10.128.0.44" && length(output.helm_values.workers) == 0
    error_message = "A reserved address with no created worker must stay out of Helm discovery."
  }
}

run "reject_swapped_retained_disk" {
  command = plan
  variables {
    workers = {
      alpha = merge(var.workers.alpha, { promotion = null, retained_boot_disk_id = "777777" })
    }
  }
  expect_failures = [data.google_compute_disk.retained_boot["alpha"]]
}

run "no_route_when_stopped" {
  command = plan
  override_resource {
    target          = google_compute_instance.worker["alpha"]
    override_during = plan
    values          = { instance_id = "456789012345", current_status = "TERMINATED" }
  }
  assert {
    condition     = length(output.helm_values.workers) == 0
    error_message = "A stopped instance cannot be published."
  }
}

run "reject_stale_bootstrap_promotion" {
  command = plan
  variables {
    workers = {
      alpha = merge(var.workers.alpha, { bootstrap_version = 8 })
    }
  }
  expect_failures = [var.workers]
}

run "reject_live_realm_drift" {
  command = plan
  override_data {
    target = data.google_compute_instance.promoted["alpha"]
    values = {
      instance_id    = "456789012345"
      current_status = "RUNNING"
      metadata = {
        octogee-worker-id         = "alpha"
        octogee-boot-image-id     = "1234567890123456789"
        octogee-worker-realm      = "changed"
        octogee-worker-mode       = "workspace-only"
        octogee-state-disk-id     = "654321"
        octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1"
      }
      network_interface = [{ network_ip = "10.128.0.44" }]
    }
  }
  assert {
    condition     = length(output.helm_values.workers) == 0
    error_message = "Do not publish a worker whose live identity drifted."
  }
}

run "reject_live_address_drift" {
  command = plan
  override_data {
    target = data.google_compute_instance.promoted["alpha"]
    values = {
      instance_id    = "456789012345"
      current_status = "RUNNING"
      metadata = {
        octogee-worker-id         = "alpha"
        octogee-boot-image-id     = "1234567890123456789"
        octogee-worker-realm      = "test-alpha"
        octogee-worker-mode       = "workspace-only"
        octogee-state-disk-id     = "654321"
        octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1"
      }
      network_interface = [{ network_ip = "10.128.0.53" }]
    }
  }
  assert {
    condition     = length(output.helm_values.workers) == 0
    error_message = "Do not publish a worker whose live identity drifted."
  }
}

run "reject_live_instance_id_drift" {
  command = plan
  override_data {
    target = data.google_compute_instance.promoted["alpha"]
    values = {
      instance_id    = "456789012349"
      current_status = "RUNNING"
      metadata = {
        octogee-worker-id         = "alpha"
        octogee-boot-image-id     = "1234567890123456789"
        octogee-worker-realm      = "test-alpha"
        octogee-worker-mode       = "workspace-only"
        octogee-state-disk-id     = "654321"
        octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1"
      }
      network_interface = [{ network_ip = "10.128.0.44" }]
    }
  }
  assert {
    condition     = length(output.helm_values.workers) == 0
    error_message = "Do not publish a worker whose live identity drifted."
  }
}

run "reject_simultaneous_rotation_and_promotion" {
  command = plan
  variables {
    workers = {
      alpha = merge(var.workers.alpha, { bootstrap_version = 8, promotion = { instance_id = "456789012345", bootstrap_version = 8 } })
    }
  }
  expect_failures = [data.google_compute_instance.promoted["alpha"], data.google_compute_instance.stopping["alpha"]]
}

run "reject_substituted_state_disk" {
  command = plan
  override_data {
    target = data.google_compute_disk.initialized["alpha"]
    values = { disk_id = "654320" }
  }
  expect_failures = [data.google_compute_disk.initialized["alpha"]]
}

run "reject_missing_live_image" {
  command = plan
  override_data {
    target = data.google_compute_instance.promoted["alpha"]
    values = {
      instance_id    = "456789012345"
      current_status = "RUNNING"
      metadata = {
        octogee-worker-id         = "alpha"
        octogee-worker-realm      = "test-alpha"
        octogee-worker-mode       = "workspace-only"
        octogee-state-disk-id     = "654321"
        octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1"
      }
      network_interface = [{ network_ip = "10.128.0.44" }]
    }
  }
  expect_failures = [data.google_compute_instance.promoted["alpha"]]
}

run "reject_stale_promotion_after_state_restore" {
  command   = plan
  state_key = "restore"
  variables {
    workers = { alpha = merge(var.workers.alpha, { state_disk_id = "654333" }) }
  }
  override_data {
    target = data.google_compute_disk.initialized["alpha"]
    values = { disk_id = "654333" }
  }
  override_data {
    target = data.google_compute_disk.attached["alpha"]
    values = { disk_id = "654333", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  override_resource {
    target = google_compute_disk.state["alpha"]
    values = { disk_id = "654333" }
  }
  override_data {
    target = data.google_compute_instance.before_activation["alpha"]
    values = { instance_id = "456789012345", metadata = { octogee-offline = "456789012345:654333", octogee-state-disk-id = "654333" }, attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  expect_failures = [data.google_compute_instance.promoted["alpha"]]
}

override_resource {
  target = google_compute_disk.boot["alpha"]
  values = { disk_id = "654320", source_image_id = "1234567890123456789", self_link = "original" }
}
override_data {
  target = data.google_compute_disk.boot_attached["alpha"]
  values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
}
override_data {
  target = data.google_compute_disk.boot_handoff["alpha"]
  values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
}
override_data {
  target = data.google_compute_disk.retained_boot["alpha"]
  values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"], labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
}

run "deny_running_rotation" {
  command = plan
  variables {
    workers = { alpha = merge(var.workers.alpha, { promotion = null, bootstrap_version = 8 }) }
  }
  expect_failures = [data.google_compute_instance.stopping["alpha"]]
}

run "deny_simultaneous_withdrawal_and_maintenance" {
  command = plan
  variables {
    workers = { alpha = merge(var.workers.alpha, { promotion = null, maintenance = true, drained_instance_id = "456789012345" }) }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = { instance_id = "456789012345", current_status = "RUNNING", attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state", device_name = "openshell-state" }], boot_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }], metadata = { octogee-state-disk-id = "654321", octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-route = "published", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" } }
  }
  expect_failures = [data.google_compute_instance.stopping["alpha"]]
}

run "deny_direct_retirement" {
  command = plan
  variables { workers = { alpha = merge(var.workers.alpha, { promotion = null, retired = true }) } }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = { current_status = "TERMINATED", deletion_protection = true, attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state" }], boot_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }], metadata = { octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-route = "published", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" } }
  }
  expect_failures = [data.google_compute_instance.stopping["alpha"]]
}
run "reject_detaching_running_vm" {
  command = plan
  variables { workers = { alpha = merge(var.workers.alpha, { promotion = null, maintenance = true, detach_state = true, drained_instance_id = "456789012345" }) } }
  expect_failures = [data.google_compute_instance.stopping["alpha"]]
}

run "no_live_attach" {
  command = plan
  override_data {
    target = data.google_compute_instance.before_activation["alpha"]
    values = { instance_id = "456789012345", metadata = { octogee-offline = "456789012345:654321", octogee-state-disk-id = "654321" }, attached_disk = [] }
  }
  expect_failures = [data.google_compute_instance.before_activation["alpha"]]
}

override_data {
  target = data.google_compute_instance.isolated["alpha"]
  values = { current_status = "TERMINATED", instance_id = "456789012345", attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
}

run "deny_read_only" {
  command = plan
  override_data {
    target = data.google_compute_instance.before_activation["alpha"]
    values = { instance_id = "456789012345", metadata = { octogee-offline = "456789012345:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_ONLY" }] }
  }
  expect_failures = [data.google_compute_instance.before_activation["alpha"]]
}

run "deny_skip_retirement" {
  command = plan
  variables { workers = { alpha = merge(var.workers.alpha, { promotion = null, retired = true, retired_removed = true }) } }
  expect_failures = [data.google_compute_disk.absent["alpha"]]
}
