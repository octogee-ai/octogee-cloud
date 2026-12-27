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
    tags           = []
    boot_disk      = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-boot" }]
    instance_id    = "456789012345"
    current_status = "RUNNING"
    attached_disk  = [{ source = "projects/example-test/zones/us-central1-a/disks/openshell-test-alpha-state", device_name = "openshell-state", mode = "READ_WRITE" }]
    metadata = {
      octogee-maintenance       = "false"
      octogee-offline           = "456789012345:654321"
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
mock_resource "google_compute_instance" {
  defaults = { instance_id = "456789012345", current_status = "RUNNING" }
}
mock_data "google_compute_disk" {
  defaults = {
    users           = ["https://www.googleapis.com/compute/v1/projects/example-test/zones/us-central1-a/instances/openshell-test-alpha"]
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

mock_data "google_secret_manager_secret_version" {
  defaults = { version = "1", enabled = true }
}
mock_data "google_project" {
  defaults = { number = "123456789012" }
}
