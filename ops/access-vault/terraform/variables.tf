variable "project_id" {
  description = "Globally unique ID for a new, dedicated pilot project."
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

variable "billing_account_id" {
  description = "Approved open USD billing account ID. Confirm the currency before provisioning."
  type        = string
  nullable    = false

  validation {
    condition     = can(regex("^[0-9A-Z]{6}-[0-9A-Z]{6}-[0-9A-Z]{6}$", var.billing_account_id))
    error_message = "Supply the billing account ID without a resource prefix."
  }
}

variable "organization_id" {
  description = "Optional numeric parent organization. Omit only for an approved standalone project."
  type        = string
  default     = null

  validation {
    condition     = var.organization_id == null || can(regex("^[0-9]+$", var.organization_id))
    error_message = "Supply a numeric organization ID or omit it."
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
