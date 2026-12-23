mock_provider "google" {
  source = "./fixtures"
}

variables {
  project_id = "example-test"
  enabled    = true
  candidate = {
    realm               = "test-beta"
    image_name          = "octogee-openshell-worker-def456"
    image_id            = "2234567890123456789"
    bootstrap_secret_id = "openshell-test-beta-bootstrap"
    bootstrap_version   = 1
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

override_resource {
  target = google_compute_disk.state["beta"]
  values = { disk_id = "654323", self_link = "projects/example-test/zones/us-central1-a/disks/openshell-test-beta-state" }
}
override_data {
  target = data.google_compute_disk.attached["beta"]
  values = { disk_id = "654323", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-beta"] }
}

override_data {
  target = data.google_compute_disk.initialized["beta"]
  values = { disk_id = "654323" }
}

override_data {
  target = data.google_compute_image.worker["beta"]
  values = {
    image_id = "2234567890123456789"
    labels   = { role = "openshell-worker", environment = "test", openshell = "0-1-12", mode = "workspace-only" }
  }
}

override_resource {
  target = google_compute_address.worker["beta"]
  values = { address = "10.128.0.45" }
}

override_resource {
  target = google_compute_instance.worker["beta"]
  values = { instance_id = "456789012346", current_status = "RUNNING" }
}

override_resource {
  target = google_compute_disk.boot["beta"]
  values = { source_image_id = "2234567890123456789", disk_id = "654322" }
}

override_data {
  target = data.google_compute_instance.promoted["beta"]
  values = {
    instance_id    = "456789012346"
    current_status = "RUNNING"
    metadata = {
      octogee-worker-id         = "beta"
      octogee-boot-image-id     = "2234567890123456789"
      octogee-worker-realm      = "test-beta"
      octogee-worker-mode       = "workspace-only"
      octogee-state-disk-id     = "654323"
      octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-beta-bootstrap-g1/versions/1"
    }
    network_interface = [{ network_ip = "10.128.0.45" }]
  }
}

override_resource {
  target = google_service_account.worker["beta"]
  values = { email = "os-test-beta@example.iam.gserviceaccount.com", name = "projects/example-test/serviceAccounts/os-test-beta@example.iam.gserviceaccount.com" }
}

run "provision_without_bootstrap_proof" {
  command = apply
  variables {
    workers = {
      alpha = merge(var.workers.alpha, { promotion = null })
    }
  }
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
  variables {
    workers = {
      alpha = merge(var.workers.alpha, { retained_boot_disk_id = "654320" })
      beta  = var.candidate
    }
  }
  assert {
    condition = (
      length(data.google_compute_image.worker) == 1 && !contains(keys(data.google_compute_image.worker), "alpha") &&
      output.worker_boot_disk_ids.alpha == "654320" &&
      length(output.helm_values.workers) == 1 &&
      output.helm_values.workers.alpha.address == "10.128.0.44" &&
      output.worker_addresses.beta == "10.128.0.45" &&
      google_compute_disk.state["beta"].name != google_compute_disk.state["alpha"].name &&
      !contains(keys(google_compute_instance.worker), "beta") &&
      !contains(keys(google_secret_manager_secret_iam_member.bootstrap), "beta")
    )
    error_message = "The replacement must have its own disk and address while only the current worker is active."
  }
}

run "provision_replacement_before_qualification" {
  command = apply
  variables {
    workers = {
      alpha = merge(var.workers.alpha, { retained_boot_disk_id = "654320" })
      beta = merge(var.candidate, {
        provision        = true
        state_disk_id    = "654323"
        expected_address = "10.128.0.45"
      })
    }
  }
  assert {
    condition     = length(output.helm_values.workers) == 1 && !contains(keys(output.helm_values.workers), "beta")
    error_message = "Only the original worker should be discoverable before promotion."
  }
}

run "promote_replacement" {
  command = apply
  variables {
    workers = {
      alpha = merge(var.workers.alpha, { retained_boot_disk_id = "654320" })
      beta = merge(var.candidate, {
        provision        = true
        state_disk_id    = "654323"
        expected_address = "10.128.0.45"
        promotion        = { instance_id = "456789012346", bootstrap_version = 1 }
      })
    }
  }
  assert {
    condition = (length(output.helm_values.workers) == 2 &&
      length(google_secret_manager_secret_iam_member.bootstrap) == 2 &&
      alltrue([for id, version in { alpha = 7, beta = 1 } :
        google_secret_manager_secret_iam_member.bootstrap[id].member == "serviceAccount:os-test-${id}@example.iam.gserviceaccount.com" &&
        google_secret_manager_secret_iam_member.bootstrap[id].secret_id == "openshell-test-${id}-bootstrap-g${version}"
      ]) &&
      output.worker_state_disks.beta.disk_id == "654323" &&
    tostring(data.google_compute_disk.attached["beta"].disk_id) == tostring(google_compute_disk.state["beta"].disk_id))
    error_message = "Both qualified workers must be available for handoff."
  }
}

run "withdraw_retired_worker" {
  command = plan
  variables {
    workers = {
      alpha = merge(var.workers.alpha, { promotion = null, retained_boot_disk_id = "654320" })
      beta = merge(var.candidate, {
        provision        = true
        state_disk_id    = "654323"
        expected_address = "10.128.0.45"
        promotion        = { instance_id = "456789012346", bootstrap_version = 1 }
      })
    }
  }
  assert {
    condition = (length(output.helm_values.workers) == 1 && contains(keys(output.helm_values.workers), "beta") &&
      length(google_compute_instance.worker) == 2 && length(google_compute_disk.state) == 2 &&
    length(google_compute_disk.boot) == 2 && length(google_service_account.worker) == 2)
    error_message = "Withdrawing a route must preserve both workers' identities and disks."
  }
}

run "reject_original_state_disk_for_beta" {
  state_key = "substituted"
  command   = plan
  variables {
    workers = {
      alpha = merge(var.workers.alpha, { retained_boot_disk_id = "654320" })
      beta = merge(var.candidate, {
        provision        = true
        state_disk_id    = "654321"
        expected_address = "10.128.0.45"
      })
    }
  }
  override_data {
    target = data.google_compute_instance.before_activation["beta"]
    values = { instance_id = "456789012346", metadata = { octogee-offline = "456789012346:654321", octogee-state-disk-id = "654321" }, attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-beta-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
  }
  expect_failures = [data.google_compute_disk.initialized["beta"], data.google_compute_disk.attached["beta"]]
}

run "reject_replaced_disk_after_attachment" {
  command   = plan
  state_key = "attach"
  override_data {
    target = data.google_compute_disk.attached["alpha"]
    values = { disk_id = "99999" }
  }
  expect_failures = [data.google_compute_disk.attached["alpha"]]
}

run "reject_missing_attachment" {
  command   = plan
  state_key = "missing"
  override_data {
    target = data.google_compute_disk.attached["alpha"]
    values = { disk_id = "654321", users = [] }
  }
  expect_failures = [data.google_compute_disk.attached["alpha"]]
}

run "reject_incorrect_attachment" {
  command   = plan
  state_key = "incorrect"
  override_data {
    target = data.google_compute_disk.attached["alpha"]
    values = { disk_id = "654321", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-beta"] }
  }
  expect_failures = [data.google_compute_disk.attached["alpha"]]
}

override_data {
  target = data.google_compute_disk.boot_attached["beta"]
  values = { disk_id = "654322", source_image_id = "2234567890123456789", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-beta"] }
}
override_data {
  target = data.google_compute_disk.boot_handoff["beta"]
  values = { disk_id = "654322", source_image_id = "2234567890123456789", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-beta"] }
}
override_data {
  target = data.google_compute_instance.stopping["beta"]
  values = { instance_id = "456789012346", boot_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-beta-boot" }], metadata = { octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-beta-bootstrap-g1/versions/1", octogee-worker-id = "beta", octogee-worker-realm = "test-beta", octogee-boot-image-id = "2234567890123456789" } }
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
    target = data.google_service_account.retired["beta"]
    values = { disabled = true, display_name = "Retired OpenShell worker beta" }
  }
  override_data {
    target = data.google_compute_disk.absent["beta"]
    values = { disk_id = "654322", users = [] }
  }
  override_data {
    target = data.google_compute_disk.initialized["beta"]
    values = { disk_id = "654323", users = [] }
  }
  state_key = "gone"
  command   = apply
  variables {
    workers = { alpha = var.workers.alpha, beta = merge(var.candidate, { provision = true, retired = true, retired_removed = true, state_disk_id = "654323", expected_address = "10.128.0.45" }) }
  }
  assert {
    condition     = contains(keys(terraform_data.retirement), "beta") && google_service_account.worker["beta"].disabled && !contains(keys(data.google_compute_instance.stopping), "beta") && !contains(keys(google_compute_instance.worker), "beta") && output.worker_state_disks.beta.disk_id == "654323" && output.helm_values.workers.alpha.address == "10.128.0.44"
    error_message = "Removed retired VM must not block the live route."
  }
}

run "discard_unprovisioned" {
  state_key = "discard"
  command   = apply
  variables {
    workers = { alpha = var.workers.alpha, beta = merge(var.candidate, { discarded = true }) }
  }
  assert {
    condition     = length(local.capacity_workers) == 1 && output.worker_addresses.beta == run.reserve_before_discard.worker_addresses.beta && output.worker_state_disks.beta.disk_id == run.reserve_before_discard.worker_state_disks.beta.disk_id && contains(keys(terraform_data.discarded), "beta") && !contains(keys(google_compute_instance.worker), "beta") && !contains(keys(data.google_compute_image.worker), "beta") && length(output.helm_values.workers) == 1 && output.helm_values.workers.alpha.address == "10.128.0.44"
    error_message = "Unused candidates must release capacity without activating or disturbing the current route."
  }
}
run "reject_provisioned_discard" {
  command = plan
  variables { workers = { alpha = merge(var.workers.alpha, { discarded = true }) } }
  expect_failures = [var.workers]
}

override_data {
  target = data.google_compute_instance.before_activation["beta"]
  values = { instance_id = "456789012346", metadata = { octogee-offline = "456789012346:654323", octogee-state-disk-id = "654323" }, attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-beta-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
}

override_data {
  target = data.google_compute_disk.handoff["beta"]
  values = { disk_id = "654323", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-beta"] }
}

override_data {
  target = data.google_compute_disk.started["beta"]
  values = { disk_id = "654323", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-beta"] }
}

override_data {
  target = data.google_compute_instance.handoff["beta"]
  values = { tags = [], boot_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-beta-boot" }], current_status = "RUNNING", instance_id = "456789012346", metadata = { octogee-offline = "456789012346:654323", octogee-state-disk-id = "654323" }, attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-beta-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
}

override_data {
  target = data.google_compute_instance.started["beta"]
  values = { tags = [], boot_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-beta-boot" }], current_status = "RUNNING", instance_id = "456789012346", metadata = { octogee-maintenance = "false", octogee-offline = "456789012346:654323", octogee-state-disk-id = "654323" }, attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-beta-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
}
