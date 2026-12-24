provider "google" {
  project = var.project_id
  region  = var.region
}

# This root owns metadata only. No payload, secret version or private key
# passes through Terraform, including during bootstrap or rotation.
resource "google_secret_manager_secret" "version_probe" {
  project         = var.project_id
  secret_id       = "openpoet-pilot-codex-version"
  expire_time     = var.pilot_expires_at
  deletion_policy = "PREVENT"

  labels = {
    application = "openpoet"
    environment = "pilot"
    operation   = "codex-version"
  }

  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }

  lifecycle {
    prevent_destroy = true

    precondition {
      condition     = timecmp(var.pilot_expires_at, plantimestamp()) > 0
      error_message = "The approved pilot end must be in the future. Do not recreate an expired pilot automatically."
    }
  }
}

# This resource is authoritative for one service across the whole project.
# Keep audit settings in their existing stack when another team owns them.
resource "google_project_iam_audit_config" "secret_manager" {
  count   = var.audit_mode == "manage_service" ? 1 : 0
  project = var.project_id
  service = "secretmanager.googleapis.com"

  audit_log_config {
    log_type = "ADMIN_READ"
  }

  audit_log_config {
    log_type = "DATA_READ"
  }

  audit_log_config {
    log_type = "DATA_WRITE"
  }

  lifecycle {
    prevent_destroy = true
  }
}

# Add one member on this secret only. The executor cannot publish versions,
# edit policies or change the project through this binding.
resource "google_secret_manager_secret_iam_member" "executor" {
  project   = var.project_id
  secret_id = google_secret_manager_secret.version_probe.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${var.executor_service_account}"

  depends_on = [google_project_iam_audit_config.secret_manager]
}
