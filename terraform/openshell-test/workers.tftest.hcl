mock_provider "google" {
  override_during = plan

  mock_data "google_sql_database_instance" {
    defaults = { private_ip_address = "10.89.1.8" }
  }
  mock_data "google_compute_subnetwork" {
    defaults = {
      ip_cidr_range            = "10.128.0.0/20"
      private_ip_google_access = true
      network                  = "projects/example-test/global/networks/default"
    }
  }
  mock_data "google_compute_image" {
    defaults = {
      image_id = "1234567890123456789"
      labels = {
        role        = "openshell-worker"
        environment = "test"
        openshell   = "0-1-12"
        mode        = "workspace-only"
      }
    }
  }
  mock_data "google_compute_instance" {
    defaults = {
      instance_id    = "456789012345"
      current_status = "RUNNING"
      metadata = {
        octogee-worker-id         = "alpha"
        octogee-boot-image-id     = "1234567890123456789"
        octogee-worker-realm      = "test-alpha"
        octogee-worker-mode       = "workspace-only"
        octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1"
      }
      network_interface = [{ network_ip = "10.128.0.44" }]
    }
  }
  mock_resource "google_compute_instance" {
    defaults = { instance_id = "456789012345", current_status = "RUNNING" }
  }
  mock_data "google_compute_disk" {
    defaults = {
      disk_id         = "654321"
      source_image_id = "1234567890123456789"
      labels          = { role = "openshell-worker", environment = "test", openshell = "0-1-12", mode = "workspace-only" }
    }
  }
  mock_resource "google_compute_disk" {
    defaults = { disk_id = "654321", source_image_id = "1234567890123456789" }
  }
  mock_resource "google_service_account" {
    defaults = { email = "os-test-alpha@example.iam.gserviceaccount.com", name = "projects/example-test/serviceAccounts/os-test-alpha@example.iam.gserviceaccount.com" }
  }
  mock_resource "google_compute_address" {
    defaults = { address = "10.128.0.44" }
  }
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
  command = plan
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
      length(vm.attached_disk) == 1 && vm.attached_disk[0].device_name == "openshell-state" &&
    !vm.boot_disk[0].auto_delete])
    error_message = "Worker must be private and shielded, with durable state and no embedded bootstrap script."
  }
  assert {
    condition = (google_compute_disk.state["alpha"].deletion_policy == "PREVENT" && google_compute_disk.boot["alpha"].deletion_policy == "PREVENT" &&
      google_secret_manager_secret_iam_member.bootstrap["alpha"].secret_id == "openshell-test-alpha-bootstrap-g7" &&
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
    alltrue([for name in ["ingress", "egress"] : google_compute_firewall.worker[name].priority < google_compute_firewall.worker["deny-${name}"].priority && one(google_compute_firewall.worker["deny-${name}"].deny).protocol == "all"]))
    error_message = "Both directions must default deny and allow only pod mTLS or restricted API access."
  }
}

run "reject_builder_image" {
  command = plan
  override_data {
    target = data.google_compute_image.worker["alpha"]
    values = { image_id = "1234567890123456789", labels = { role = "builder" } }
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
      alpha = {
        realm               = "test-alpha"
        image_name          = "octogee-openshell-worker-abc123"
        image_id            = "1234567890123456789"
        bootstrap_secret_id = "openshell-test-other-bootstrap"
        bootstrap_version   = 7
      }
    }
  }
  expect_failures = [var.workers]
}


run "reserve_address_before_bootstrap" {
  command = plan
  variables {
    workers = {
      alpha = {
        realm               = "test-alpha"
        image_name          = "octogee-openshell-worker-abc123"
        image_id            = "1234567890123456789"
        bootstrap_secret_id = "openshell-test-alpha-bootstrap"
        bootstrap_version   = 7
      }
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
      alpha = {
        provision             = true
        state_disk_id         = "654321"
        retained_boot_disk_id = "777777"
        expected_address      = "10.128.0.44"
        realm                 = "test-alpha"
        image_name            = "octogee-openshell-worker-abc123"
        image_id              = "1234567890123456789"
        bootstrap_secret_id   = "openshell-test-alpha-bootstrap"
        bootstrap_version     = 7
      }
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
      alpha = {
        provision           = true
        state_disk_id       = "654321"
        expected_address    = "10.128.0.44"
        realm               = "test-alpha"
        image_name          = "octogee-openshell-worker-abc123"
        image_id            = "1234567890123456789"
        bootstrap_secret_id = "openshell-test-alpha-bootstrap"
        bootstrap_version   = 8
        promotion           = { instance_id = "456789012345", bootstrap_version = 7 }
      }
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
      alpha = {
        provision           = true
        state_disk_id       = "654321"
        expected_address    = "10.128.0.44"
        realm               = "test-alpha"
        image_name          = "octogee-openshell-worker-abc123"
        image_id            = "1234567890123456789"
        bootstrap_secret_id = "openshell-test-alpha-bootstrap"
        bootstrap_version   = 8
        promotion           = { instance_id = "456789012345", bootstrap_version = 8 }
      }
    }
  }
  expect_failures = [data.google_compute_instance.promoted["alpha"]]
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
        octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1"
      }
      network_interface = [{ network_ip = "10.128.0.44" }]
    }
  }
  expect_failures = [data.google_compute_instance.promoted["alpha"]]
}
