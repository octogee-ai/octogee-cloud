variable "project_id" {
  description = "GCP project that owns the Cloud SQL instance"
  type        = string
}

variable "region" {
  description = "GCP region for the Cloud SQL instance"
  type        = string
}

variable "instance_name" {
  description = "Cloud SQL instance name"
  type        = string
  default     = "octogee-pg"
}

variable "mattermost_db_name" {
  description = "Database name for Mattermost"
  type        = string
}

variable "gitea_db_name" {
  description = "Database name for Gitea"
  type        = string
}

variable "create_users" {
  description = "Whether to create SQL users (true for prod, false for test since users are shared)"
  type        = bool
  default     = true
}

variable "agent_store_db_name" {
  description = "Database for the environment's shared PostgreSQL agent stores"
  type        = string
}

variable "use_write_only_passwords" {
  description = "Rotate database passwords using the write-only path. Enable in both modules together and keep their version counters synchronized."
  type        = bool
  default     = false
}

variable "password_wo_version" {
  description = "Write-only password version for mattermost and gitea SQL users; increment to rotate"
  type        = number
  default     = 1
}
