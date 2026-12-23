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

# Leave impersonation unbound until the operator has verified the
# controller ServiceAccount in the intended cluster.
variable "controller_ksa_uid" {
  type        = string
  default     = null
  description = "UID of the independently qualified openshell-pool Kubernetes service account."
  validation {
    condition     = var.controller_ksa_uid == null || can(regex("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$", var.controller_ksa_uid))
    error_message = "Use the Kubernetes object UID, never an account name."
  }
}
data "google_project" "identity" {
  count      = var.enabled && var.controller_ksa_uid != null ? 1 : 0
  project_id = local.project_id
}
resource "google_service_account_iam_member" "controller" {
  count              = var.enabled && var.controller_ksa_uid != null ? 1 : 0
  service_account_id = google_service_account.pool[0].name
  role               = "roles/iam.workloadIdentityUser"
  member             = "principal://iam.googleapis.com/projects/${data.google_project.identity[0].number}/locations/global/workloadIdentityPools/${local.project_id}.svc.id.goog/kubernetes.serviceaccount.uid/${var.controller_ksa_uid}"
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
