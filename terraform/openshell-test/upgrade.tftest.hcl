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
}
run "stage_old_boot" {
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
    condition     = (google_compute_instance.worker["alpha"].deletion_protection && google_secret_manager_secret_iam_member.bootstrap["alpha"].secret_id == "openshell-test-alpha-bootstrap-g7" && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}
run "rotate_bootstrap_grant" {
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

      }
    }
  }
  assert {
    condition     = (google_compute_instance.worker["alpha"].deletion_protection && google_secret_manager_secret_iam_member.bootstrap["alpha"].secret_id == "openshell-test-alpha-bootstrap-g8" && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}
run "drain_for_replacement" {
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
        maintenance         = true
        additional_boots    = { v2 = { image_id = "2234567890123456789", image_name = "octogee-openshell-worker-candidate" } }
      }
    }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = {
      current_status = "RUNNING"
      metadata = {
        octogee-worker-id     = "alpha"
        octogee-worker-realm  = "test-alpha"
        octogee-boot-image-id = "1234567890123456789"
      }
      boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
      attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state" }]
    }
  }
  override_data {
    target = data.google_compute_image.additional["alpha/v2"]
    values = { image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  override_resource {
    target = google_compute_disk.additional["alpha/v2"]
    values = { source_image_id = "2234567890123456789", disk_id = "9888", self_link = "replacement" }
  }
  assert {
    condition     = (!google_compute_instance.worker["alpha"].deletion_protection && google_compute_instance.worker["alpha"].desired_status == "TERMINATED" && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}
run "reject_boot_switch_while_stopping" {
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
        bootstrap_version   = 7
        maintenance         = true
        boot_generation     = "v2"
        additional_boots    = { v2 = { image_id = "2234567890123456789", image_name = "octogee-openshell-worker-candidate" } }
      }
    }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = {
      current_status = "RUNNING"
      metadata = {
        octogee-worker-id     = "alpha"
        octogee-worker-realm  = "test-alpha"
        octogee-boot-image-id = "1234567890123456789"
      }
      boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
      attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state" }]
    }
  }
  override_data {
    target = data.google_compute_image.additional["alpha/v2"]
    values = { image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  override_resource {
    target = google_compute_disk.additional["alpha/v2"]
    values = { source_image_id = "2234567890123456789", disk_id = "9888", self_link = "replacement" }
  }
  expect_failures = [data.google_compute_instance.stopping["alpha"]]
}
run "replace_boot" {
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
        boot_generation     = "v2"
        additional_boots    = { v2 = { image_id = "2234567890123456789", image_name = "octogee-openshell-worker-candidate" } }
      }
    }
  }
  override_data {
    target = data.google_compute_image.additional["alpha/v2"]
    values = { image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  override_resource {
    target = google_compute_disk.additional["alpha/v2"]
    values = { source_image_id = "2234567890123456789", disk_id = "9888", self_link = "replacement" }
  }
  assert {
    condition     = (google_compute_instance.worker["alpha"].boot_disk[0].source == google_compute_disk.additional["alpha/v2"].self_link && google_compute_instance.worker["alpha"].metadata["octogee-boot-image-id"] == "2234567890123456789" && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}
run "drain_for_rollback" {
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
        boot_generation     = "v2"
        maintenance         = true
        additional_boots    = { v2 = { image_id = "2234567890123456789", image_name = "octogee-openshell-worker-candidate" } }
      }
    }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = {
      current_status = "RUNNING"
      metadata = {
        octogee-worker-id     = "alpha"
        octogee-worker-realm  = "test-alpha"
        octogee-boot-image-id = "2234567890123456789"
      }
      boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot-v2" }]
      attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state" }]
    }
  }
  override_data {
    target = data.google_compute_image.additional["alpha/v2"]
    values = { image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  override_resource {
    target = google_compute_disk.additional["alpha/v2"]
    values = { source_image_id = "2234567890123456789", disk_id = "9888", self_link = "replacement" }
  }
  assert {
    condition     = (!google_compute_instance.worker["alpha"].deletion_protection && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}
run "rollback_boot" {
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

        additional_boots = { v2 = { image_id = "2234567890123456789", image_name = "octogee-openshell-worker-candidate" } }
      }
    }
  }
  override_data {
    target = data.google_compute_image.additional["alpha/v2"]
    values = { image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  override_resource {
    target = google_compute_disk.additional["alpha/v2"]
    values = { source_image_id = "2234567890123456789", disk_id = "9888", self_link = "replacement" }
  }
  assert {
    condition     = (google_compute_instance.worker["alpha"].boot_disk[0].source == google_compute_disk.boot["alpha"].self_link && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}
run "retire_keep_disks" {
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
        retired             = true
        additional_boots    = { v2 = { image_id = "2234567890123456789", image_name = "octogee-openshell-worker-candidate" } }
      }
    }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = {
      current_status = "TERMINATED"
      metadata = {
        octogee-worker-id     = "alpha"
        octogee-worker-realm  = "test-alpha"
        octogee-boot-image-id = "1234567890123456789"
      }
      boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
      attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state" }]
    }
  }
  override_data {
    target = data.google_compute_image.additional["alpha/v2"]
    values = { image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  override_resource {
    target = google_compute_disk.additional["alpha/v2"]
    values = { source_image_id = "2234567890123456789", disk_id = "9888", self_link = "replacement" }
  }
  assert {
    condition     = (google_service_account.worker["alpha"].disabled && length(google_compute_firewall.worker) == 0 && length(google_secret_manager_secret_iam_member.bootstrap) == 0 && google_compute_instance.worker["alpha"].desired_status == "TERMINATED" && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}
run "retain_additional_after_source_removal" {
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
        retired             = true
        additional_boots    = { v2 = { retained_boot_disk_id = "9888", image_id = "2234567890123456789", image_name = "octogee-openshell-worker-candidate" } }
      }
    }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = {
      current_status = "TERMINATED"
      metadata = {
        octogee-worker-id     = "alpha"
        octogee-worker-realm  = "test-alpha"
        octogee-boot-image-id = "1234567890123456789"
      }
      boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
      attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state" }]
    }
  }
  override_data {
    target = data.google_compute_disk.retained_additional["alpha/v2"]
    values = { disk_id = "9888", source_image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  override_resource {
    target = google_compute_disk.additional["alpha/v2"]
    values = { source_image_id = "2234567890123456789", disk_id = "9888", self_link = "replacement" }
  }
  assert {
    condition     = (length(data.google_compute_image.additional) == 0 && output.worker_additional_boot_disk_ids["alpha/v2"] == "9888" && google_service_account.worker["alpha"].disabled && length(google_compute_firewall.worker) == 0 && length(google_secret_manager_secret_iam_member.bootstrap) == 0 && google_compute_instance.worker["alpha"].desired_status == "TERMINATED" && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}
run "reject_replaced_retained_additional" {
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
        bootstrap_version   = 7
        retired             = true
        additional_boots    = { v2 = { retained_boot_disk_id = "9888", image_id = "2234567890123456789", image_name = "octogee-openshell-worker-candidate" } }
      }
    }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = {
      current_status = "TERMINATED"
      metadata = {
        octogee-worker-id     = "alpha"
        octogee-worker-realm  = "test-alpha"
        octogee-boot-image-id = "1234567890123456789"
      }
      boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
      attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state" }]
    }
  }
  override_data {
    target = data.google_compute_disk.retained_additional["alpha/v2"]
    values = { disk_id = "9887", source_image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  override_resource {
    target = google_compute_disk.additional["alpha/v2"]
    values = { source_image_id = "2234567890123456789", disk_id = "9888", self_link = "replacement" }
  }
  expect_failures = [data.google_compute_disk.retained_additional["alpha/v2"]]
}
