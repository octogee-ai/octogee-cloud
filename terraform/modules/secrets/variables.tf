variable "project_id" {
  description = "GCP project ID"
  type        = string
}

variable "region" {
  description = "GCP region for user-managed secret replication"
  type        = string
}

variable "automatic_replication" {
  description = "Use automatic replication instead of a regional replica"
  type        = bool
  default     = false
}

variable "use_write_only_passwords" {
  description = "Rotate database passwords using the write-only path. Enable in both modules together and keep their version counters synchronized."
  type        = bool
  default     = false
}

variable "mm_db_password" {
  description = "Mattermost database password"
  type        = string
  sensitive   = true
  default     = null
}

variable "mm_db_password_wo" {
  description = "Mattermost write-only database password"
  type        = string
  sensitive   = true
  default     = null
  ephemeral   = true
}

variable "gitea_db_password" {
  description = "Gitea database password"
  type        = string
  sensitive   = true
  default     = null
}

variable "gitea_db_password_wo" {
  description = "Gitea write-only database password"
  type        = string
  sensitive   = true
  default     = null
  ephemeral   = true
}

variable "db_password_wo_version" {
  description = "Write-only secret version for Mattermost and Gitea database passwords; increment to rotate"
  type        = number
  default     = 1
}

variable "cloudsql_connection_name" {
  description = "Cloud SQL connection name (project:region:instance)"
  type        = string
}

variable "mm_db_password_secret_id" {
  description = "Secret Manager secret ID for MM DB password"
  type        = string
  default     = "mattermost-db-password"
}

variable "gitea_db_password_secret_id" {
  description = "Secret Manager secret ID for Gitea DB password"
  type        = string
  default     = "gitea-db-password"
}

variable "agent_store_enabled" {
  description = "Manage agent-store DSN secret containers; versions are provisioned outside Terraform"
  type        = bool
  default     = false
}
