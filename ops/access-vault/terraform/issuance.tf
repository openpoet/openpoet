variable "temporary_issuer" {
  description = "Supervised operator and fixed UTC deadline. Leave null to remove both temporary IAM resources."
  type = object({
    email      = string
    expires_at = string
  })
  default = null

  validation {
    condition = var.temporary_issuer == null ? true : (
      can(regex("^[^@:[:space:]]+@[^@:[:space:]]+$", var.temporary_issuer.email)) &&
      can(regex("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$", var.temporary_issuer.expires_at)) &&
      can(formatdate("YYYY", var.temporary_issuer.expires_at))
    )
    error_message = "Use one operator email and an explicit UTC deadline."
  }
}

# The standard token creator role would also allow signing and delegation.
resource "google_project_iam_custom_role" "mint" {
  count       = var.temporary_issuer == null ? 0 : 1
  project     = google_project.pilot.project_id
  role_id     = "pilotAccessToken"
  title       = "Pilot access token issuance"
  permissions = ["iam.serviceAccounts.getAccessToken"]
  depends_on  = [google_project_service.pilot["iamcredentials.googleapis.com"], google_service_account.executor]
}

resource "google_service_account_iam_member" "mint" {
  count              = var.temporary_issuer == null ? 0 : 1
  service_account_id = google_service_account.executor.name
  role               = google_project_iam_custom_role.mint[0].name
  member             = "user:${var.temporary_issuer.email}"

  condition {
    title      = "supervised-issuance"
    expression = "request.time < timestamp(\"${var.temporary_issuer.expires_at}\")"
  }

  lifecycle {
    precondition {
      condition = (
        timecmp(var.temporary_issuer.expires_at, timeadd(plantimestamp(), "2h")) <= 0 &&
        timecmp(var.temporary_issuer.expires_at, var.pilot_expires_at) <= 0
      )
      error_message = "Issuance cannot extend past two hours from planning or the pilot deadline."
    }
  }
}
