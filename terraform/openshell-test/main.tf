# Standalone opt-in root. Never initialize or plan against the product state.
terraform {
  required_version = ">= 1.15.8, < 2.0.0"
  backend "gcs" {
    prefix = "test-openshell-pool"
  }
  required_providers {
    external = {
      source  = "hashicorp/external"
      version = "~> 2.3.5"
    }
    google = {
      source  = "hashicorp/google"
      version = "~> 7.40.0"
    }
  }
}

locals {
  project_id   = var.project_id
  region       = "us-central1"
  network      = var.enabled ? "projects/${local.project_id}/global/networks/default" : null
  pod_cidr     = "10.117.0.0/17"
  namespace    = "octogee-openshell-test"
  sql_instance = "octogee-platform-test"
}

provider "google" {
  project = local.project_id
  region  = local.region
}

variable "enabled" {
  description = "Create the TEST workspace service infrastructure. Once in use, drain and verify before decommissioning."
  type        = bool
  default     = false
  nullable    = false
}

variable "project_id" {
  description = "Operator-selected TEST project ID. Verify the project independently before provisioning."
  type        = string
  default     = null
  validation {
    condition     = var.project_id == null ? !var.enabled : can(regex("^[a-z][a-z0-9-]{0,24}-test$", var.project_id))
    error_message = "Enabling requires a project with the -test suffix."
  }
}
