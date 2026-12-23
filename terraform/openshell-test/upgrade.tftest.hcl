mock_provider "external" {
  mock_data "external" { defaults = { result = { isolated = "true" } } }
}

mock_provider "google" {
  source = "./fixtures"
}

variables {
  project_id = "example-test"
  enabled    = true
  candidate  = { image_id = "2234567890123456789", image_name = "octogee-openshell-worker-candidate" }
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

override_data {
  target = data.google_compute_image.additional["alpha/v2"]
  values = { image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
}

override_resource {
  target = google_compute_disk.additional["alpha/v2"]
  values = { source_image_id = "2234567890123456789", disk_id = "9888", self_link = "replacement" }
}

override_data {
  target = data.google_compute_instance.stopping["alpha"]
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
    boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
    attached_disk = []
  }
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
  target = data.google_compute_disk.retained_boot["alpha"]
  values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"], labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
}

override_data {
  target = data.google_compute_instance.isolated["alpha"]
  values = { current_status = "TERMINATED", instance_id = "456789012345", attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }] }
}

run "stage_old_boot" {
  command = apply
  assert {
    condition     = (google_compute_instance.worker["alpha"].deletion_policy == "PREVENT" && google_compute_instance.worker["alpha"].deletion_protection && google_secret_manager_secret_iam_member.bootstrap["alpha"].secret_id == "openshell-test-alpha-bootstrap-g7" && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "rotate_bootstrap_grant" {
  command = plan
  variables {
    workers = {
      alpha = merge(var.workers.alpha, {
        bootstrap_version = 8
      })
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
      alpha = merge(var.workers.alpha, {
        maintenance         = true
        drained_instance_id = "456789012345"
        additional_boots    = { v2 = var.candidate }
      })
    }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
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
      boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
      attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state" }]
    }
  }
  assert {
    condition     = (length(data.google_compute_disk.attached) == 1 && data.google_compute_instance.isolated["alpha"].current_status == "TERMINATED" && !google_compute_instance.worker["alpha"].deletion_protection && google_compute_instance.worker["alpha"].desired_status == "TERMINATED" && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "reject_boot_switch_while_stopping" {
  command = plan
  variables {
    workers = {
      alpha = merge(var.workers.alpha, {
        maintenance         = true
        drained_instance_id = "456789012345"
        boot_generation     = "v2"
        additional_boots    = { v2 = var.candidate }
      })
    }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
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
      boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
      attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state" }]
    }
  }
  expect_failures = [data.google_compute_instance.stopping["alpha"]]
}

run "reject_running_outgoing_worker" {
  command = plan
  variables {
    workers = {
      alpha = merge(var.workers.alpha, {
        maintenance      = false
        boot_generation  = "v2"
        additional_boots = { v2 = var.candidate }
      })
    }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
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
      boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
      attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state" }]
    }
  }
  expect_failures = [data.google_compute_instance.stopping["alpha"]]
}

run "reject_managed_detachment" {
  command = plan
  variables {
    workers = { alpha = merge(var.workers.alpha, { maintenance = true, drained_instance_id = "456789012345", detach_state = true, additional_boots = { v2 = var.candidate } }) }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = {
      instance_id   = "456789012345", current_status = "TERMINATED", deletion_protection = false
      metadata      = { octogee-maintenance = "true", octogee-route = "withdrawn", octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" }
      boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
      attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state" }]
    }
  }
  expect_failures = [data.google_compute_instance.stopping["alpha"]]
}

run "detach_before_replace_boot" {
  command = apply
  variables {
    workers = { alpha = merge(var.workers.alpha, { maintenance = true, drained_instance_id = "456789012345", detach_state = true, additional_boots = { v2 = var.candidate } }) }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = {
      instance_id   = "456789012345", current_status = "TERMINATED", deletion_protection = false
      metadata      = { octogee-maintenance = "true", octogee-route = "withdrawn", octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" }
      boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
      attached_disk = []
    }
  }

  assert {
    condition     = length(data.google_compute_disk.attached) == 0 && google_compute_instance.worker["alpha"].desired_status == "TERMINATED"
    error_message = "Detach only after independently observing shutdown."
  }
}

run "replace_boot" {
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = {
      current_status = "TERMINATED", deletion_protection = false
      metadata       = { octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-route = "withdrawn", octogee-maintenance = "true", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1", octogee-boot-image-id = "2234567890123456789" }
      boot_disk      = [{ source = "projects/example-test/zones/us-central1-a/disks/os-generation-alpha-v2" }]
    }
  }
  override_data {
    target = data.google_compute_disk.boot_attached["alpha"]
    values = { disk_id = "9888", source_image_id = "2234567890123456789", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  command = apply
  variables {
    workers = {
      alpha = merge(var.workers.alpha, {
        boot_generation  = "v2"
        additional_boots = { v2 = var.candidate }
      })
    }
  }
  assert {
    condition = (length(data.google_compute_disk.attached) == 1 &&
      terraform_data.boot_identity["alpha"].triggers_replace == "654320" &&
      terraform_data.boot_identity["alpha/v2"].triggers_replace == "9888" &&
      one(data.google_compute_instance.before_activation["alpha"].attached_disk).device_name == "openshell-state" &&
      tostring(data.google_compute_disk.attached["alpha"].disk_id) == tostring(google_compute_disk.state["alpha"].disk_id) &&
    google_compute_instance.worker["alpha"].boot_disk[0].source == google_compute_disk.additional["alpha/v2"].self_link && google_compute_instance.worker["alpha"].metadata["octogee-boot-image-id"] == "2234567890123456789" && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "drain_for_rollback" {
  override_data {
    target = data.google_compute_disk.boot_attached["alpha"]
    values = { disk_id = "9888", source_image_id = "2234567890123456789", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  command = apply
  variables {
    workers = {
      alpha = merge(var.workers.alpha, {
        boot_generation     = "v2"
        maintenance         = true
        drained_instance_id = "456789012345"
        additional_boots    = { v2 = var.candidate }
      })
    }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = {
      instance_id    = "456789012345"
      current_status = "RUNNING"
      metadata = {
        octogee-route             = "withdrawn"
        octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1"
        octogee-worker-id         = "alpha"
        octogee-worker-realm      = "test-alpha"
        octogee-boot-image-id     = "2234567890123456789"
      }
      boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/os-generation-alpha-v2" }]
      attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state" }]
    }
  }
  assert {
    condition     = (length(data.google_compute_disk.attached) == 1 && data.google_compute_instance.isolated["alpha"].current_status == "TERMINATED" && !google_compute_instance.worker["alpha"].deletion_protection && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "detach_before_rollback_boot" {
  command = apply
  variables {
    workers = { alpha = merge(var.workers.alpha, { maintenance = true, drained_instance_id = "456789012345", detach_state = true, boot_generation = "v2", additional_boots = { v2 = var.candidate } }) }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = {
      instance_id   = "456789012345", current_status = "TERMINATED", deletion_protection = false
      metadata      = { octogee-maintenance = "true", octogee-route = "withdrawn", octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-boot-image-id = "2234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" }
      boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/os-generation-alpha-v2" }]
      attached_disk = []
    }
  }
  override_data {
    target = data.google_compute_disk.boot_attached["alpha"]
    values = { disk_id = "9888", source_image_id = "2234567890123456789", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  assert {
    condition     = length(data.google_compute_disk.attached) == 0 && google_compute_instance.worker["alpha"].desired_status == "TERMINATED"
    error_message = "Detach only after independently observing shutdown."
  }
}

run "rollback_boot" {
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = {
      current_status      = "TERMINATED"
      deletion_protection = false
      metadata            = { octogee-maintenance = "true", octogee-route = "withdrawn", octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" }
      boot_disk           = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
      attached_disk       = []
    }
  }
  command = apply
  variables {
    workers = {
      alpha = merge(var.workers.alpha, {
        additional_boots = { v2 = var.candidate }
      })
    }
  }
  assert {
    condition = (length(data.google_compute_disk.attached) == 1 &&
      terraform_data.boot_identity["alpha"].triggers_replace == "654320" &&
      terraform_data.boot_identity["alpha/v2"].triggers_replace == "9888" &&
      one(data.google_compute_instance.before_activation["alpha"].attached_disk).device_name == "openshell-state" &&
      tostring(data.google_compute_disk.attached["alpha"].disk_id) == tostring(google_compute_disk.state["alpha"].disk_id) &&
    google_compute_instance.worker["alpha"].boot_disk[0].source == google_compute_disk.boot["alpha"].self_link && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "stop_before_retirement" {
  command = apply
  variables {
    workers = {
      alpha = merge(var.workers.alpha, {
        maintenance         = true
        drained_instance_id = "456789012345"
        additional_boots    = { v2 = var.candidate }
      })
    }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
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
      boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
      attached_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state" }]
    }
  }
  assert {
    condition     = (length(data.google_compute_disk.attached) == 1 && data.google_compute_instance.isolated["alpha"].current_status == "TERMINATED" && !google_compute_instance.worker["alpha"].deletion_protection && google_compute_instance.worker["alpha"].desired_status == "TERMINATED" && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "detach_before_retire_keep_disks" {
  command = apply
  variables {
    workers = { alpha = merge(var.workers.alpha, { maintenance = true, drained_instance_id = "456789012345", detach_state = true, additional_boots = { v2 = var.candidate } }) }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = {
      instance_id   = "456789012345", current_status = "TERMINATED", deletion_protection = false
      metadata      = { octogee-maintenance = "true", octogee-route = "withdrawn", octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" }
      boot_disk     = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
      attached_disk = []
    }
  }

  assert {
    condition     = length(data.google_compute_disk.attached) == 0 && google_compute_instance.worker["alpha"].desired_status == "TERMINATED"
    error_message = "Detach only after independently observing shutdown."
  }
}

run "retire_keep_disks" {
  command = apply
  variables {
    workers = {
      alpha = merge(var.workers.alpha, {
        retired          = true
        additional_boots = { v2 = var.candidate }
      })
    }
  }
  assert {
    condition = (google_service_account.worker["alpha"].disabled && (sort([for rule in google_compute_firewall.worker : rule.direction]) == tolist(["EGRESS", "INGRESS"]) &&
    alltrue([for rule in google_compute_firewall.worker : length(rule.allow) == 0 && one(rule.deny).protocol == "all" && one(rule.target_service_accounts) == google_service_account.worker["alpha"].email])) && length(google_secret_manager_secret_iam_member.bootstrap) == 0 && google_compute_instance.worker["alpha"].desired_status == "TERMINATED" && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "retain_additional_after_source_removal" {
  command = apply
  variables {
    workers = {
      alpha = merge(var.workers.alpha, {
        retired          = true
        additional_boots = { v2 = merge(var.candidate, { retained_boot_disk_id = "9888" }) }
      })
    }
  }
  override_data {
    target = data.google_compute_disk.retained_additional["alpha/v2"]
    values = { disk_id = "9888", source_image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  assert {
    condition = (length(data.google_compute_image.additional) == 0 && output.worker_additional_boot_disk_ids["alpha/v2"] == "9888" && google_service_account.worker["alpha"].disabled && (sort([for rule in google_compute_firewall.worker : rule.direction]) == tolist(["EGRESS", "INGRESS"]) &&
    alltrue([for rule in google_compute_firewall.worker : length(rule.allow) == 0 && one(rule.deny).protocol == "all" && one(rule.target_service_accounts) == google_service_account.worker["alpha"].email])) && length(google_secret_manager_secret_iam_member.bootstrap) == 0 && google_compute_instance.worker["alpha"].desired_status == "TERMINATED" && output.worker_state_disks.alpha.disk_id == "654321" && length(output.helm_values.workers) == 0)
    error_message = "Preserve initialized storage and keep routes withdrawn during changes."
  }
}

run "reject_replaced_retained_additional" {
  command = plan
  variables {
    workers = {
      alpha = merge(var.workers.alpha, {
        retired          = true
        additional_boots = { v2 = merge(var.candidate, { retained_boot_disk_id = "9888" }) }
      })
    }
  }
  override_data {
    target = data.google_compute_disk.retained_additional["alpha/v2"]
    values = { disk_id = "9887", source_image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  expect_failures = [data.google_compute_disk.retained_additional["alpha/v2"]]
}

run "seed_established_recovery" {
  state_key = "recover"
  command   = apply
  variables {
    workers = { alpha = merge(var.workers.alpha, { additional_boots = { v2 = var.candidate } }) }
  }
  assert {
    condition     = length(google_secret_manager_secret_iam_member.bootstrap) == 1 && output.worker_boot_disk_ids.alpha == "654320" && output.worker_additional_boot_disk_ids["alpha/v2"] == "9888"
    error_message = "Seed existing identities and both generations before loss."
  }
}
run "deny_unquarantined_recovery" {
  override_data {
    target = data.google_compute_disk.boot_attached["alpha"]
    values = { disk_id = "9888", source_image_id = "2234567890123456789", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  override_data {
    target = data.google_service_account.quarantined["alpha"]
    values = { disabled = false }
  }
  command   = plan
  state_key = "recover"
  variables {
    workers = {
      alpha = merge(var.workers.alpha, {
        recover_missing       = true
        retained_boot_disk_id = "654320"
        boot_generation       = "v2"
        additional_boots      = { v2 = merge(var.candidate, { retained_boot_disk_id = "9888" }) }
      })
    }
  }
  override_data {
    target = data.google_compute_disk.initialized["alpha"]
    values = { disk_id = "654321", users = [] }
  }
  override_data {
    target = data.google_compute_disk.retained_boot["alpha"]
    values = { disk_id = "654320", users = [], source_image_id = "1234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  override_data {
    target = data.google_compute_disk.retained_additional["alpha/v2"]
    values = { disk_id = "9888", users = [], source_image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  expect_failures = [terraform_data.recovery_attempt["alpha"]]
}

run "quarantine_missing_worker" {
  command   = apply
  state_key = "recover"
  variables {
    workers = {
      alpha = merge(var.workers.alpha, {
        quarantine_missing    = true
        recover_missing       = true
        retained_boot_disk_id = "654320"
        boot_generation       = "v2"
        additional_boots      = { v2 = merge(var.candidate, { retained_boot_disk_id = "9888" }) }
      })
    }
  }
  override_data {
    target = data.google_compute_disk.initialized["alpha"]
    values = { disk_id = "654321", users = [] }
  }
  override_data {
    target = data.google_compute_disk.retained_boot["alpha"]
    values = { disk_id = "654320", users = [], source_image_id = "1234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  override_data {
    target = data.google_compute_disk.retained_additional["alpha/v2"]
    values = { disk_id = "9888", users = [], source_image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  assert {
    condition = length(google_compute_instance.worker) == 0 && length(google_secret_manager_secret_iam_member.bootstrap) == 0 && (sort([for rule in google_compute_firewall.worker : rule.direction]) == tolist(["EGRESS", "INGRESS"]) &&
    alltrue([for rule in google_compute_firewall.worker : length(rule.allow) == 0 && one(rule.deny).protocol == "all" && one(rule.target_service_accounts) == google_service_account.worker["alpha"].email])) && google_service_account.worker["alpha"].disabled && output.worker_boot_disk_ids.alpha == "654320" && output.worker_additional_boot_disk_ids["alpha/v2"] == "9888"
    error_message = "Quarantine before recreating any VM."
  }
}

run "recover_interrupted_replacement" {
  override_data {
    target = data.google_compute_disk.boot_attached["alpha"]
    values = { disk_id = "9888", source_image_id = "2234567890123456789", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  override_data {
    target = data.google_service_account.quarantined["alpha"]
    values = { disabled = true }
  }
  command   = apply
  state_key = "recover"
  variables {
    workers = {
      alpha = merge(var.workers.alpha, {
        recover_missing       = true
        retained_boot_disk_id = "654320"
        boot_generation       = "v2"
        additional_boots      = { v2 = merge(var.candidate, { retained_boot_disk_id = "9888" }) }
      })
    }
  }
  override_data {
    target = data.google_compute_disk.initialized["alpha"]
    values = { disk_id = "654321", users = [] }
  }
  override_data {
    target = data.google_compute_disk.retained_boot["alpha"]
    values = { disk_id = "654320", users = [], source_image_id = "1234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  override_data {
    target = data.google_compute_disk.retained_additional["alpha/v2"]
    values = { disk_id = "9888", users = [], source_image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  assert {
    condition     = !google_service_account.worker["alpha"].disabled && length(google_compute_disk_iam_member.identity) == 0 && length(google_compute_instance_iam_member.identity) == 0 && sort([for rule in google_compute_firewall.worker : rule.direction]) == tolist(["EGRESS", "INGRESS"]) && alltrue([for rule in google_compute_firewall.worker : length(rule.allow) == 0 && one(rule.deny).protocol == "all" && one(rule.target_service_accounts) == google_service_account.worker["alpha"].email]) && length(google_secret_manager_secret_iam_member.bootstrap) == 0 && length(data.google_compute_disk.attached) == 0 && output.worker_boot_disk_ids.alpha == "654320" && output.worker_additional_boot_disk_ids["alpha/v2"] == "9888" && output.worker_state_disks.alpha.disk_id == "654321" && length(data.google_compute_instance.stopping) == 0 && google_compute_instance.worker["alpha"].deletion_protection && google_compute_instance.worker["alpha"].boot_disk[0].source == "replacement" && length(output.helm_values.workers) == 0
    error_message = "Recreate only the missing VM from detached pinned storage, without routing."
  }
}

run "retry_recovery_without_grants" {
  override_data {
    target = data.google_compute_disk.boot_attached["alpha"]
    values = { disk_id = "9888", source_image_id = "2234567890123456789", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  override_data {
    target = data.google_service_account.quarantined["alpha"]
    values = { disabled = false }
  }
  command   = apply
  state_key = "recover"
  variables {
    workers = {
      alpha = merge(var.workers.alpha, {
        recover_missing       = true
        retained_boot_disk_id = "654320"
        boot_generation       = "v2"
        additional_boots      = { v2 = merge(var.candidate, { retained_boot_disk_id = "9888" }) }
      })
    }
  }
  override_data {
    target = data.google_compute_disk.initialized["alpha"]
    values = { disk_id = "654321", users = [] }
  }
  override_data {
    target = data.google_compute_disk.retained_boot["alpha"]
    values = { disk_id = "654320", users = [], source_image_id = "1234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  override_data {
    target = data.google_compute_disk.retained_additional["alpha/v2"]
    values = { disk_id = "9888", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"], source_image_id = "2234567890123456789", labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  assert {
    condition     = !google_service_account.worker["alpha"].disabled && length(google_compute_disk_iam_member.identity) == 0 && length(google_compute_instance_iam_member.identity) == 0 && sort([for rule in google_compute_firewall.worker : rule.direction]) == tolist(["EGRESS", "INGRESS"]) && alltrue([for rule in google_compute_firewall.worker : length(rule.allow) == 0 && one(rule.deny).protocol == "all" && one(rule.target_service_accounts) == google_service_account.worker["alpha"].email]) && length(google_secret_manager_secret_iam_member.bootstrap) == 0 && length(data.google_compute_disk.attached) == 0 && output.worker_boot_disk_ids.alpha == "654320" && output.worker_additional_boot_disk_ids["alpha/v2"] == "9888" && output.worker_state_disks.alpha.disk_id == "654321" && length(data.google_compute_instance.stopping) == 0 && google_compute_instance.worker["alpha"].deletion_protection && google_compute_instance.worker["alpha"].boot_disk[0].source == "replacement" && length(output.helm_values.workers) == 0
    error_message = "Recreate only the missing VM from detached pinned storage, without routing."
  }
}

run "reject_recovery_of_attached_worker" {
  override_data {
    target = data.google_service_account.quarantined["alpha"]
    values = { disabled = true }
  }
  command = plan
  override_data {
    target = data.google_compute_disk.retained_boot["alpha"]
    values = { disk_id = "654320", source_image_id = "1234567890123456789", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha-foreign"], labels = { role = "openshell-worker", environment = "test", mode = "workspace-only", openshell = "0-1-12" } }
  }
  state_key = "busy"
  variables {
    workers = { alpha = merge(var.workers.alpha, { recover_missing = true, retained_boot_disk_id = "654320" }) }
  }
  expect_failures = [data.google_compute_disk.initialized["alpha"], data.google_compute_disk.retained_boot["alpha"]]
}

run "first_boot_without_grants_or_state" {
  command   = apply
  state_key = "new"
  variables {
    workers = { alpha = merge(var.workers.alpha, { initial_boot = true }) }
  }
  assert {
    condition = length(data.google_compute_disk.attached) == 0 && length(google_secret_manager_secret_iam_member.bootstrap) == 0 && length(data.google_compute_instance.stopping) == 0 && length(google_compute_disk_iam_member.identity) == 0 && length(google_compute_instance_iam_member.identity) == 0 && (sort([for rule in google_compute_firewall.worker : rule.direction]) == tolist(["EGRESS", "INGRESS"]) &&
    alltrue([for rule in google_compute_firewall.worker : length(rule.allow) == 0 && one(rule.deny).protocol == "all" && one(rule.target_service_accounts) == google_service_account.worker["alpha"].email]))
    error_message = "Initial boot must have no state, API grants or network allow rules."
  }
}

run "normal_provision_requires_existing_original" {
  command   = apply
  state_key = "new"
  assert {
    condition     = contains(keys(data.google_compute_instance.stopping), "alpha") && length(terraform_data.established) == 1
    error_message = "Initial generation must establish an irreversible live lookup requirement."
  }
}

run "reject_missing_original" {
  command   = plan
  state_key = "new"
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = { metadata = {}, boot_disk = [] }
  }
  expect_failures = [data.google_compute_instance.stopping["alpha"]]
}

run "reject_substitution_during_rollback" {
  command   = apply
  state_key = "rollback"
  variables {
    workers = { alpha = merge(var.workers.alpha, { retained_boot_disk_id = "654320", additional_boots = { v2 = var.candidate } }) }
  }
  override_data {
    target = data.google_compute_disk.boot_attached["alpha"]
    values = { disk_id = "654322", source_image_id = "1234567890123456789", users = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"] }
  }
  expect_failures = [data.google_compute_disk.boot_attached["alpha"]]
}


run "retry_original_generation" {
  command   = apply
  state_key = "original_recovery"
  variables {
    workers = { alpha = merge(var.workers.alpha, { recover_missing = true, retained_boot_disk_id = "654320" }) }
  }
  override_data {
    target = data.google_service_account.quarantined["alpha"]
    values = { disabled = true }
  }
  override_data {
    target = data.google_compute_disk.initialized["alpha"]
    values = { disk_id = "654321", users = [] }
  }
  assert {
    condition     = !google_service_account.worker["alpha"].disabled && length(data.google_compute_disk.attached) == 0 && length(output.helm_values.workers) == 0
    error_message = "Original generation recovery must remain quarantined."
  }
}

run "reject_published_boot_switch" {
  command   = plan
  state_key = "published"
  variables {
    workers = { alpha = merge(var.workers.alpha, { boot_generation = "v2", additional_boots = { v2 = var.candidate } }) }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = {
      current_status      = "TERMINATED"
      deletion_protection = false
      metadata            = { octogee-maintenance = "true", octogee-route = "published", octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" }
      boot_disk           = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
      attached_disk       = []
    }
  }
  expect_failures = [data.google_compute_instance.stopping["alpha"]]
}

run "reject_published_credential_switch" {
  command   = plan
  state_key = "published"
  variables {
    workers = { alpha = merge(var.workers.alpha, { bootstrap_version = 8 }) }
  }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = {
      current_status      = "TERMINATED"
      deletion_protection = false
      metadata            = { octogee-maintenance = "true", octogee-route = "published", octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" }
      boot_disk           = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
      attached_disk       = []
    }
  }
  expect_failures = [data.google_compute_instance.stopping["alpha"]]
}

run "deny_restarted_attachment" {
  command   = apply
  state_key = "restarted"
  variables { workers = { alpha = merge(var.workers.alpha, { maintenance = true, drained_instance_id = "456789012345" }) } }
  override_data {
    target = data.google_compute_instance.stopping["alpha"]
    values = { instance_id = "456789012345", metadata = { octogee-worker-id = "alpha", octogee-worker-realm = "test-alpha", octogee-route = "withdrawn", octogee-boot-image-id = "1234567890123456789", octogee-bootstrap-version = "projects/example-test/secrets/openshell-test-alpha-bootstrap-g7/versions/1" }, boot_disk = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }], attached_disk = [] }
  }
  override_data {
    target = data.google_compute_instance.isolated["alpha"]
    values = { current_status = "RUNNING", instance_id = "456789012345" }
  }
  expect_failures = [data.google_compute_instance.isolated["alpha"]]
}

run "reject_partial_quarantine" {
  command   = plan
  state_key = "partial"
  variables { workers = { alpha = merge(var.workers.alpha, { recover_missing = true, retained_boot_disk_id = "654320" }) } }
  override_data {
    target = data.google_service_account.quarantined["alpha"]
    values = { disabled = true }
  }
  override_data {
    target = data.google_compute_disk.initialized["alpha"]
    values = { disk_id = "654321", users = [] }
  }
  override_data {
    target = data.external.revocations["alpha"]
    values = { result = { isolated = "false" } }
  }
  expect_failures = [data.external.revocations["alpha"]]
}
