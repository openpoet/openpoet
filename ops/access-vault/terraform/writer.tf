# The test writer can manage version metadata on exactly one disposable
# secret. It must never be able to fetch payloads, including its own.
variable "test_writer_expires_at" {
  description = "Short UTC deadline for the supervised test. Null removes the writer and its secret grant."
  type        = string
  default     = null

  validation {
    condition = var.test_writer_expires_at == null ? true : (
      can(regex("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$", var.test_writer_expires_at)) &&
      can(formatdate("YYYY", var.test_writer_expires_at))
    )
    error_message = "Use a fixed UTC writer deadline or null."
  }
}

resource "google_service_account" "test_writer" {
  count        = var.test_writer_expires_at == null ? 0 : 1
  project      = google_project.pilot.project_id
  account_id   = "access-probe-writer"
  display_name = "Temporary pilot version writer"

  depends_on = [google_service_account.executor, google_secret_manager_secret.version_probe]

  lifecycle {
    precondition {
      condition = (
        timecmp(var.test_writer_expires_at, plantimestamp()) > 0 &&
        timecmp(var.test_writer_expires_at, timeadd(plantimestamp(), "2h")) <= 0 &&
        timecmp(var.test_writer_expires_at, var.pilot_expires_at) <= 0
      )
      error_message = "Use a future writer deadline within two hours and within the pilot."
    }
  }
}

resource "google_project_iam_custom_role" "test_writer" {
  count   = var.test_writer_expires_at == null ? 0 : 1
  project = google_project.pilot.project_id
  role_id = "pilotVersionWriter"
  title   = "Temporary pilot version lifecycle"
  permissions = [
    "secretmanager.versions.add",
    "secretmanager.versions.list",
    "secretmanager.versions.get",
    "secretmanager.versions.disable",
    "secretmanager.versions.destroy",
  ]
  depends_on = [google_service_account.test_writer]
}

resource "google_secret_manager_secret_iam_member" "test_writer" {
  count     = var.test_writer_expires_at == null ? 0 : 1
  project   = google_project.pilot.project_id
  secret_id = google_secret_manager_secret.version_probe.secret_id
  role      = google_project_iam_custom_role.test_writer[0].name
  member    = "serviceAccount:${google_service_account.test_writer[0].email}"

  condition {
    title      = "supervised-version-test"
    expression = "request.time < timestamp(\"${var.test_writer_expires_at}\")"
  }
}

# Reuse the single-permission operator role. Removing temporary_issuer
# cuts both minting paths without removing the writer during cleanup.
resource "google_service_account_iam_member" "issue_writer" {
  count              = var.test_writer_expires_at != null && var.temporary_issuer != null ? 1 : 0
  service_account_id = google_service_account.test_writer[0].name
  role               = google_project_iam_custom_role.mint[0].name
  member             = "user:${var.temporary_issuer.email}"

  condition {
    title      = "supervised-writer-issuance"
    expression = "request.time < timestamp(\"${var.temporary_issuer.expires_at}\")"
  }

  lifecycle {
    precondition {
      condition     = timecmp(var.temporary_issuer.expires_at, var.test_writer_expires_at) <= 0
      error_message = "Operator access cannot outlive writer access."
    }
  }
}
