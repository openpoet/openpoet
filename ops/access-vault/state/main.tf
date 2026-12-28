variable "state_project_id" {
  type        = string
  description = "Existing trusted administration project outside the disposable pilot."
  nullable    = false
}

variable "state_bucket" {
  type        = string
  description = "Globally unique bucket name reserved for these Terraform states."
  nullable    = false
}

provider "google" {
  project = var.state_project_id
}

resource "google_storage_bucket" "state" {
  name                        = var.state_bucket
  project                     = var.state_project_id
  location                    = "US-CENTRAL1"
  storage_class               = "STANDARD"
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  force_destroy               = false

  versioning {
    enabled = true
  }

  lifecycle_rule {
    action {
      type = "Delete"
    }
    condition {
      with_state                 = "ARCHIVED"
      days_since_noncurrent_time = 30
      num_newer_versions         = 10
    }
  }

  lifecycle {
    prevent_destroy = true
  }
}
