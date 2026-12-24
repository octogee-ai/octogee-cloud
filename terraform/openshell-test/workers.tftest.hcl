mock_provider "google" {
  override_during = plan

  source = "./fixtures"
}

mock_provider "google" {
  alias  = "actual"
  source = "./fixtures"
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
  worker = {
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
    condition     = length(local.worker_routes) == 0 && length(module.worker) == 0
    error_message = "Disabled installations must not create worker resources."
  }
}

run "private_worker" {
  providers = { google = google.actual }
  state_key = "private"
  command   = apply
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
  assert {
    condition = (one(google_project_iam_custom_role.instance_reader[0].permissions) == "compute.instances.get" &&
      one(google_project_iam_custom_role.disk_reader[0].permissions) == "compute.disks.get" &&
      module.worker["alpha"].disk_iam.name == "openshell-test-alpha-state" &&
      module.worker["alpha"].instance_iam.instance_name == "openshell-test-alpha" &&
      module.worker["alpha"].instance_iam.member == "serviceAccount:${module.worker["alpha"].service_account.email}" &&
      module.worker["alpha"].disk_iam.member == "serviceAccount:${module.worker["alpha"].service_account.email}" &&
      module.worker["alpha"].instance_iam.role == google_project_iam_custom_role.instance_reader[0].name &&
    module.worker["alpha"].disk_iam.role == google_project_iam_custom_role.disk_reader[0].name)
    error_message = "Scope identity checks to each worker's own instance and state disk."
  }
  assert {
    condition     = local.worker_routes["alpha"].realm == "test-alpha" && local.worker_routes["alpha"].address == "10.128.0.44"
    error_message = "Must publish the reserved private route."
  }
  assert {
    condition = alltrue([for vm in [module.worker["alpha"].instance] :
      vm.project == "example-test" && vm.zone == "us-central1-a" && vm.deletion_protection &&
      length(vm.network_interface) == 1 && length(vm.network_interface[0].access_config) == 0 &&
      vm.network_interface[0].stack_type == "IPV4_ONLY" && !vm.can_ip_forward &&
      vm.shielded_instance_config[0].enable_secure_boot && vm.shielded_instance_config[0].enable_vtpm &&
      vm.metadata["octogee-worker-mode"] == "workspace-only" &&
      vm.metadata["octogee-bootstrap-version"] == "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" &&
      vm.metadata["block-project-ssh-keys"] == "true" && !contains(keys(vm.metadata), "startup-script") &&
      module.worker["alpha"].before_activation_device == "openshell-state" &&
    !vm.boot_disk[0].auto_delete])
    error_message = "Worker must be private and shielded, with durable state and no embedded bootstrap script."
  }
  assert {
    condition = (module.worker["alpha"].state_disk.deletion_policy == "PREVENT" && module.worker["alpha"].boot_disk.deletion_policy == "PREVENT" &&
      module.worker["alpha"].bootstrap.secret_id == "openshell-test-alpha-bootstrap-g7" &&
      module.worker["alpha"].bootstrap_secret_fetch == false &&
      one(module.worker["alpha"].bootstrap.condition).expression == "resource.name == 'projects/123456789012/secrets/openshell-test-alpha-bootstrap-g7/versions/1'" &&
      module.worker["alpha"].bootstrap.role == "roles/secretmanager.secretAccessor" &&
    module.worker["alpha"].bootstrap.member == "serviceAccount:${module.worker["alpha"].service_account.email}")
    error_message = "Preserve disks and grant only worker-specific secret access."
  }
  assert {
    condition = (length(module.worker["alpha"].deny_rules) == 2 && length(module.worker["alpha"].allow_rules) == 2 &&
      alltrue([for rule in concat(values(module.worker["alpha"].deny_rules), values(module.worker["alpha"].allow_rules)) : toset(rule.target_service_accounts) == toset([module.worker["alpha"].service_account.email])]) &&
      one(module.worker["alpha"].allow_rules["ingress"].source_ranges) == "10.117.0.0/17" &&
      one(one(module.worker["alpha"].allow_rules["ingress"].allow).ports) == "17670" &&
      one(module.worker["alpha"].allow_rules["egress"].destination_ranges) == "199.36.153.4/30" &&
      one(one(module.worker["alpha"].allow_rules["egress"].allow).ports) == "443" &&
      one(module.worker["alpha"].deny_rules["ingress"].source_ranges) == "0.0.0.0/0" &&
      one(module.worker["alpha"].deny_rules["egress"].destination_ranges) == "0.0.0.0/0" &&
    alltrue([for name in ["ingress", "egress"] : one(module.worker["alpha"].allow_rules[name].allow).protocol == "tcp" && module.worker["alpha"].allow_rules[name].direction == upper(name) && module.worker["alpha"].deny_rules[name].direction == upper(name) && module.worker["alpha"].allow_rules[name].priority < module.worker["alpha"].deny_rules[name].priority && one(module.worker["alpha"].deny_rules[name].deny).protocol == "all"]))
    error_message = "Both directions must default deny and allow only pod mTLS or restricted API access."
  }
}

run "deny_second_bootstrap_version" {
  module { source = "./worker" }
  command = plan
  override_data {
    target = data.google_secret_manager_secret_version.bootstrap[0]
    values = { version = "2", enabled = true }
  }
  expect_failures = [data.google_secret_manager_secret_version.bootstrap[0]]
}

run "reject_builder_image" {
  module { source = "./worker" }
  command = plan
  override_data {
    target = data.google_compute_image.worker[0]
    values = { image_id = "1234567890123456789", labels = { role = "builder", environment = "test", openshell = "0-1-12", mode = "workspace-only" } }
  }
  expect_failures = [data.google_compute_image.worker[0]]
}

run "reject_replaced_image" {
  module { source = "./worker" }
  command = plan
  override_data {
    target = data.google_compute_image.worker[0]
    values = { image_id = "3333333333333333333", labels = { role = "openshell-worker", environment = "test", openshell = "0-1-12", mode = "workspace-only" } }
  }
  expect_failures = [data.google_compute_image.worker[0]]
}

run "reject_boot_disk_origin_change" {
  module { source = "./worker" }
  command = plan
  override_resource {
    override_during = plan
    target          = google_compute_disk.boot[0]
    values          = { source_image_id = "5555555555555555555" }
  }
  expect_failures = [google_compute_disk.boot[0]]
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
      module.worker["alpha"].instance == null && module.worker["alpha"].boot_disk == null &&
      module.worker["alpha"].state_disk.name == "openshell-test-alpha-state" &&
      module.worker["alpha"].state_disk.zone == "us-central1-a" &&
      length(module.worker["alpha"].deny_rules) == 0 && length(module.worker["alpha"].allow_rules) == 0 &&
      module.worker["alpha"].service_account == null && module.worker["alpha"].bootstrap == null
    )
    error_message = "Stage a private IP and dedicated state disk before creating IAM, boot disks, VMs or routes."
  }
}

run "reject_stale_certificate_address" {
  module { source = "./worker" }
  command = plan
  override_resource {
    target          = google_compute_address.worker
    override_during = plan
    values          = { address = "10.128.0.45" }
  }
  expect_failures = [google_compute_address.worker]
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
    target          = module.worker["alpha"].google_compute_instance.worker[0]
    override_during = plan
    values          = { instance_id = "", current_status = "RUNNING" }
  }
  assert {
    condition     = output.worker_addresses["alpha"] == "10.128.0.44" && length(output.helm_values.workers) == 0
    error_message = "A reserved address with no created worker must stay out of Helm discovery."
  }
}

run "reject_swapped_retained_disk" {
  module { source = "./worker" }
  command = plan
  variables {
    worker = merge(var.worker, { promotion = null, retained_boot_disk_id = "777777" })
  }
  override_resource {
    target = google_compute_disk.boot[0]
    values = { disk_id = "654320", source_image_id = "1234567890123456789", self_link = "original" }
  }
  override_data {
    target = data.google_compute_disk.retained_boot[0]
    values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"], labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  expect_failures = [data.google_compute_disk.retained_boot[0]]
}

run "no_route_when_stopped" {
  command = plan
  override_resource {
    target          = module.worker["alpha"].google_compute_instance.worker[0]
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
    target = module.worker["alpha"].data.google_compute_instance.promoted[0]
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
    target = module.worker["alpha"].data.google_compute_instance.promoted[0]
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
    target = module.worker["alpha"].data.google_compute_instance.promoted[0]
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
  module { source = "./worker" }
  command = plan
  variables {
    worker = merge(var.worker, { bootstrap_version = 8, promotion = { instance_id = "456789012345", bootstrap_version = 8 } })
  }
  expect_failures = [data.google_compute_instance.promoted[0], data.google_compute_instance.stopping[0]]
}

run "reject_substituted_state_disk" {
  module { source = "./worker" }
  command = plan
  override_data {
    target = data.google_compute_disk.initialized[0]
    values = { disk_id = "654320" }
  }
  expect_failures = [data.google_compute_disk.initialized[0]]
}

run "reject_missing_live_image" {
  module { source = "./worker" }
  command = plan
  override_data {
    target = data.google_compute_instance.promoted[0]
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
  expect_failures = [data.google_compute_instance.promoted[0]]
}

run "reject_stale_promotion_after_state_restore" {
  module { source = "./worker" }
  command   = plan
  state_key = "restore"
  variables {
    worker = merge(var.worker, { state_disk_id = "654333" })
  }
  override_data {
    target = data.google_compute_disk.initialized[0]
    values = { disk_id = "654333" }
  }
  override_data {
    target = data.google_compute_disk.attached[0]
    values = { disk_id = "654333", users = ["/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  override_resource {
    target = google_compute_disk.state
    values = { disk_id = "654333" }
  }
  override_data {
    target = data.google_compute_instance.before_activation[0]
    values = { instance_id = "456789012345", metadata = { octogee-offline = "456789012345:654333", octogee-state-disk-id = "654333" }, attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  expect_failures = [data.google_compute_instance.promoted[0]]
}

run "deny_running_rotation" {
  module { source = "./worker" }
  command = plan
  variables {
    worker = merge(var.worker, { promotion = null, bootstrap_version = 8 })
  }
  expect_failures = [data.google_compute_instance.stopping[0]]
}

run "deny_simultaneous_withdrawal_and_maintenance" {
  module { source = "./worker" }
  command = plan
  variables {
    worker = merge(var.worker, { promotion = null, maintenance = true, drained_instance_id = "456789012345" })
  }
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = { instance_id = "456789012345", current_status = "RUNNING", attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state", device_name = "openshell-state" }], boot_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }], metadata = { octogee-state-disk-id = "654321", octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-route = "published", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" } }
  }
  expect_failures = [data.google_compute_instance.stopping[0]]
}

run "deny_direct_retirement" {
  module { source = "./worker" }
  command = plan
  variables { worker = merge(var.worker, { promotion = null, retired = true }) }
  override_data {
    target = data.google_compute_instance.stopping[0]
    values = { current_status = "TERMINATED", deletion_protection = true, attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state" }], boot_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }], metadata = { octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-route = "published", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" } }
  }
  expect_failures = [data.google_compute_instance.stopping[0]]
}

run "reject_detaching_running_vm" {
  module { source = "./worker" }
  command = plan
  variables { worker = merge(var.worker, { promotion = null, maintenance = true, detach_state = true, drained_instance_id = "456789012345" }) }
  expect_failures = [data.google_compute_instance.stopping[0]]
}

run "no_live_attach" {
  module { source = "./worker" }
  command = plan
  override_data {
    target = data.google_compute_instance.before_activation[0]
    values = { instance_id = "456789012345", metadata = { octogee-offline = "456789012345:654321", octogee-state-disk-id = "654321" }, attached_disk = [] }
  }
  expect_failures = [data.google_compute_instance.before_activation[0]]
}

run "deny_read_only" {
  module { source = "./worker" }
  command = plan
  override_data {
    target = data.google_compute_instance.before_activation[0]
    values = { instance_id = "456789012345", metadata = { octogee-offline = "456789012345:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_ONLY" }] }
  }
  expect_failures = [data.google_compute_instance.before_activation[0]]
}

run "deny_skip_retirement" {
  module { source = "./worker" }
  command = plan
  variables { worker = merge(var.worker, { promotion = null, retired = true, retired_removed = true }) }
  expect_failures = [data.google_compute_disk.absent[0]]
}
