mock_provider "google" {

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

override_resource {
  target = google_compute_disk.state["beta"]
  values = { disk_id = "654323", self_link = "projects/example-test/zones/us-central1-a/disks/openshell-test-beta-state" }
}
override_data {
  target = data.google_compute_disk.initialized["beta"]
  values = { disk_id = "654323" }
}

run "provision_without_bootstrap_proof" {
  command = apply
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
        bootstrap_version   = 7
      }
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
      alpha = {
        promotion             = { instance_id = "456789012345", bootstrap_version = 7 }
        provision             = true
        state_disk_id         = "654321"
        retained_boot_disk_id = "654321"
        expected_address      = "10.128.0.44"
        realm                 = "test-alpha"
        image_name            = "octogee-openshell-worker-abc123"
        image_id              = "1234567890123456789"
        bootstrap_secret_id   = "openshell-test-alpha-bootstrap"
        bootstrap_version     = 7
      }
      beta = {
        realm               = "test-beta"
        image_name          = "octogee-openshell-worker-def456"
        image_id            = "2234567890123456789"
        bootstrap_secret_id = "openshell-test-beta-bootstrap"
        bootstrap_version   = 1
      }
    }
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
  assert {
    condition = (
      length(data.google_compute_image.worker) == 1 && !contains(keys(data.google_compute_image.worker), "alpha") &&
      output.worker_boot_disk_ids.alpha == "654321" &&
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
      alpha = {
        promotion             = { instance_id = "456789012345", bootstrap_version = 7 }
        provision             = true
        state_disk_id         = "654321"
        retained_boot_disk_id = "654321"
        expected_address      = "10.128.0.44"
        realm                 = "test-alpha"
        image_name            = "octogee-openshell-worker-abc123"
        image_id              = "1234567890123456789"
        bootstrap_secret_id   = "openshell-test-alpha-bootstrap"
        bootstrap_version     = 7
      }
      beta = {
        provision           = true
        state_disk_id       = "654323"
        expected_address    = "10.128.0.45"
        realm               = "test-beta"
        image_name          = "octogee-openshell-worker-def456"
        image_id            = "2234567890123456789"
        bootstrap_secret_id = "openshell-test-beta-bootstrap"
        bootstrap_version   = 1
      }
    }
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
  assert {
    condition     = length(output.helm_values.workers) == 1 && !contains(keys(output.helm_values.workers), "beta")
    error_message = "Only the original worker should be discoverable before promotion."
  }
}

run "promote_replacement" {
  command = apply
  variables {
    workers = {
      alpha = {
        promotion             = { instance_id = "456789012345", bootstrap_version = 7 }
        provision             = true
        state_disk_id         = "654321"
        retained_boot_disk_id = "654321"
        expected_address      = "10.128.0.44"
        realm                 = "test-alpha"
        image_name            = "octogee-openshell-worker-abc123"
        image_id              = "1234567890123456789"
        bootstrap_secret_id   = "openshell-test-alpha-bootstrap"
        bootstrap_version     = 7
      }
      beta = {
        provision           = true
        state_disk_id       = "654323"
        expected_address    = "10.128.0.45"
        promotion           = { instance_id = "456789012346", bootstrap_version = 1 }
        realm               = "test-beta"
        image_name          = "octogee-openshell-worker-def456"
        image_id            = "2234567890123456789"
        bootstrap_secret_id = "openshell-test-beta-bootstrap"
        bootstrap_version   = 1
      }
    }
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
        octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-beta-bootstrap-g1/versions/1"
      }
      network_interface = [{ network_ip = "10.128.0.45" }]
    }
  }
  override_resource {
    target = google_compute_instance.worker["beta"]
    values = { instance_id = "456789012346", current_status = "RUNNING" }
  }
  override_resource {
    target = google_compute_disk.boot["beta"]
    values = { source_image_id = "2234567890123456789", disk_id = "654322" }
  }
  assert {
    condition = (length(output.helm_values.workers) == 2 &&
      output.worker_state_disks.beta.disk_id == "654323" &&
    google_compute_instance.worker["beta"].attached_disk[0].source == google_compute_disk.state["beta"].self_link)
    error_message = "Both qualified workers must be available for handoff."
  }
}

run "withdraw_retired_worker" {
  command = plan
  variables {
    workers = {
      alpha = {
        provision             = true
        state_disk_id         = "654321"
        retained_boot_disk_id = "654321"
        expected_address      = "10.128.0.44"
        realm                 = "test-alpha"
        image_name            = "octogee-openshell-worker-abc123"
        image_id              = "1234567890123456789"
        bootstrap_secret_id   = "openshell-test-alpha-bootstrap"
        bootstrap_version     = 7
      }
      beta = {
        provision           = true
        state_disk_id       = "654323"
        expected_address    = "10.128.0.45"
        promotion           = { instance_id = "456789012346", bootstrap_version = 1 }
        realm               = "test-beta"
        image_name          = "octogee-openshell-worker-def456"
        image_id            = "2234567890123456789"
        bootstrap_secret_id = "openshell-test-beta-bootstrap"
        bootstrap_version   = 1
      }
    }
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
        octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-beta-bootstrap-g1/versions/1"
      }
      network_interface = [{ network_ip = "10.128.0.45" }]
    }
  }
  override_resource {
    target = google_compute_instance.worker["beta"]
    values = { instance_id = "456789012346", current_status = "RUNNING" }
  }
  override_resource {
    target = google_compute_disk.boot["beta"]
    values = { source_image_id = "2234567890123456789", disk_id = "654322" }
  }
  assert {
    condition = (length(output.helm_values.workers) == 1 && contains(keys(output.helm_values.workers), "beta") &&
      length(google_compute_instance.worker) == 2 && length(google_compute_disk.state) == 2 &&
    length(google_compute_disk.boot) == 2 && length(google_service_account.worker) == 2)
    error_message = "Withdrawing a route must preserve both workers' identities and disks."
  }
}

run "reject_original_state_disk_for_beta" {
  command = plan
  variables {
    workers = {
      alpha = {
        promotion             = { instance_id = "456789012345", bootstrap_version = 7 }
        provision             = true
        state_disk_id         = "654321"
        retained_boot_disk_id = "654321"
        expected_address      = "10.128.0.44"
        realm                 = "test-alpha"
        image_name            = "octogee-openshell-worker-abc123"
        image_id              = "1234567890123456789"
        bootstrap_secret_id   = "openshell-test-alpha-bootstrap"
        bootstrap_version     = 7
      }
      beta = {
        provision           = true
        state_disk_id       = "654321"
        expected_address    = "10.128.0.45"
        realm               = "test-beta"
        image_name          = "octogee-openshell-worker-def456"
        image_id            = "2234567890123456789"
        bootstrap_secret_id = "openshell-test-beta-bootstrap"
        bootstrap_version   = 1
      }
    }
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
  expect_failures = [data.google_compute_disk.initialized["beta"]]
}
