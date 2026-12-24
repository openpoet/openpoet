variable "project_id" {
  description = "Existing project for the isolated pilot, with Secret Manager already enabled."
  type        = string
  nullable    = false

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{4,28}[a-z0-9]$", var.project_id))
    error_message = "Supply a project ID, not a project number or display name."
  }
}

variable "region" {
  description = "Approved Google Cloud region for the single user-managed replica."
  type        = string
  nullable    = false

  validation {
    condition     = can(regex("^[a-z]+(-[a-z]+)+[0-9]+$", var.region))
    error_message = "Supply one region, not a zone, multi-region or global location."
  }
}

variable "executor_service_account" {
  description = "Email of the dedicated service account used only by the isolated executor."
  type        = string
  nullable    = false

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{4,28}[a-z0-9]@[a-z][a-z0-9-]{4,28}[a-z0-9]\\.iam\\.gserviceaccount\\.com$", var.executor_service_account))
    error_message = "Use a dedicated Google service account email. Human accounts and IAM member prefixes are not accepted."
  }
}

variable "pilot_expires_at" {
  description = "Approved UTC end of the disposable pilot. Google deletes the entire secret and all its versions at this time."
  type        = string
  nullable    = false

  validation {
    condition     = can(formatdate("YYYY", var.pilot_expires_at)) && can(regex("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$", var.pilot_expires_at))
    error_message = "Supply an explicit UTC timestamp in YYYY-MM-DDThh:mm:ssZ format."
  }
}

variable "audit_mode" {
  description = "Choose verified_existing after checking inherited coverage, or manage_service only with exclusive ownership of the project's Secret Manager audit configuration."
  type        = string
  nullable    = false

  validation {
    condition     = contains(["verified_existing", "manage_service"], var.audit_mode)
    error_message = "Verify existing Data Access coverage or explicitly approve managing the service audit policy."
  }
}
