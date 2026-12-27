mock_provider "google" {
  override_during = plan
  mock_data "google_project" {
    defaults = { number = "123456789012" }
  }
  mock_data "google_sql_database_instance" {
    defaults = { private_ip_address = "10.89.1.8" }
  }
  mock_resource "google_service_account" {
    defaults = {
      email = "openshell-pool@example.iam.gserviceaccount.com"
      name  = "projects/example-test/serviceAccounts/openshell-pool@example.iam.gserviceaccount.com"
    }
  }
}

run "inert" {
  command = plan
  assert {
    condition     = length(google_sql_database.pool) == 0 && length(google_service_account.pool) == 0 && length(google_project_iam_member.proxy) == 0 && length(google_service_account_iam_member.controller) == 0 && output.helm_values == null
    error_message = "Disabled defaults must create no database, identity, or deployment values."
  }
}

run "test_controller" {
  command = plan
  variables {
    enabled            = true
    project_id         = "example-test"
    controller_ksa_uid = "fe78b4bb-de9f-4b9f-b9d8-c886dd2341fa"
  }
  assert {
    condition     = google_sql_database.pool[0].project == "example-test" && google_sql_database.pool[0].name == "openshell_pool_test" && google_sql_database.pool[0].instance == "octogee-platform-test" && google_sql_database.pool[0].deletion_policy == "PREVENT"
    error_message = "Use only a protected database within the TEST platform instance."
  }
  assert {
    condition     = google_project_iam_member.proxy[0].project == "example-test" && google_project_iam_member.proxy[0].role == "roles/cloudsql.client" && google_project_iam_member.proxy[0].member == "serviceAccount:openshell-pool@example.iam.gserviceaccount.com" && google_project_iam_member.proxy[0].condition[0].expression == "resource.type == 'sqladmin.googleapis.com/Instance' && resource.name == 'projects/example-test/instances/octogee-platform-test'"
    error_message = "The proxy must have client-only IAM on the single TEST instance."
  }
  assert {
    condition     = google_service_account_iam_member.controller[0].role == "roles/iam.workloadIdentityUser" && google_service_account_iam_member.controller[0].member == "principal://iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/example-test.svc.id.goog/kubernetes.serviceaccount.uid/fe78b4bb-de9f-4b9f-b9d8-c886dd2341fa"
    error_message = "The controller identity cannot be shared with gateway service accounts."
  }
  assert {
    condition     = output.helm_values.projectId == "example-test" && output.helm_values.databasePrivateIP == "10.89.1.8" && length(output.helm_values.workers) == 0 && length(keys(output.helm_values)) == 3
    error_message = "Output must not include authentication, credentials, or enable a release."
  }
}

run "reject_non_test" {
  command = plan
  variables {
    enabled    = true
    project_id = "example-prod"
  }
  expect_failures = [var.project_id]
}

run "unqualified_controller" {
  command = plan
  variables {
    enabled    = true
    project_id = "example-test"
  }
  assert {
    condition     = length(google_service_account_iam_member.controller) == 0
    error_message = "No impersonation before independent controller UID verification."
  }
}
run "reject_controller_name" {
  command = plan
  variables { controller_ksa_uid = "openshell-pool" }
  expect_failures = [var.controller_ksa_uid]
}
