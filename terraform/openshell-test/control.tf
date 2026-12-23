# The product's TEST root owns the existing private platform instance and VPC.
# Only the new database, service identity and scoped IAM edges belong here.
data "google_sql_database_instance" "platform" {
  count   = var.enabled ? 1 : 0
  name    = local.sql_instance
  project = local.project_id
}

resource "google_sql_database" "pool" {
  count           = var.enabled ? 1 : 0
  project         = local.project_id
  name            = "openshell_pool_test"
  instance        = local.sql_instance
  deletion_policy = "PREVENT"

  lifecycle {
    prevent_destroy = true
    precondition {
      condition     = try(cidrhost("${data.google_sql_database_instance.platform[0].private_ip_address}/16", 0) == "10.89.0.0", false)
      error_message = "Expected the TEST platform database on the private services network."
    }
  }
}

resource "google_service_account" "pool" {
  count        = var.enabled ? 1 : 0
  project      = local.project_id
  account_id   = "openshell-pool"
  display_name = "TEST OpenShell workspace controller SQL proxy"
}

resource "google_service_account_iam_member" "controller" {
  count              = var.enabled ? 1 : 0
  service_account_id = google_service_account.pool[0].name
  role               = "roles/iam.workloadIdentityUser"
  member             = "serviceAccount:${local.project_id}.svc.id.goog[${local.namespace}/openshell-pool]"
}

resource "google_project_iam_member" "proxy" {
  count   = var.enabled ? 1 : 0
  project = local.project_id
  role    = "roles/cloudsql.client"
  member  = "serviceAccount:${google_service_account.pool[0].email}"
  condition {
    title      = "openshell-test-platform-instance"
    expression = "resource.type == 'sqladmin.googleapis.com/Instance' && resource.name == 'projects/${local.project_id}/instances/${local.sql_instance}'"
  }
}

# Non-secret discovery only. Operators must supply the independent release gate,
# verified marker IDs, certificate pins, image digest and existing Secret names.
output "helm_values" {
  depends_on  = [data.google_compute_disk.attached]
  description = "Private TEST endpoints for charts/openshell-pool."
  value = var.enabled ? {
    projectId         = local.project_id
    databasePrivateIP = data.google_sql_database_instance.platform[0].private_ip_address
    workers           = local.worker_routes
  } : null
}
