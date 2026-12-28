# Creation and the billing link belong to the same resource. Never use a
# credential from the project being bootstrapped to manage its own lifecycle.
resource "google_project" "pilot" {
  project_id      = var.project_id
  name            = "OpenPoet Access Pilot"
  org_id          = var.organization_id
  billing_account = var.billing_account_id
  deletion_policy = "PREVENT"

  lifecycle {
    prevent_destroy = true
  }
}

# Do not enable compute, create keys, or configure a workload identity
# provider in this stack. Service Usage must be available at bootstrap.
resource "google_project_service" "pilot" {
  for_each = toset([
    "billingbudgets.googleapis.com",
    "iam.googleapis.com",
    "iamcredentials.googleapis.com",
    "secretmanager.googleapis.com",
  ])

  project            = google_project.pilot.project_id
  service            = each.key
  disable_on_destroy = false
}

resource "google_service_account" "executor" {
  project      = google_project.pilot.project_id
  account_id   = "access-probe"
  display_name = "OpenPoet version probe reader"

  depends_on = [google_project_service.pilot["iam.googleapis.com"], google_billing_budget.pilot]
}

# Charge API quota for budget management to the new project, not a
# workstation default. This provider is never used to create the project.
provider "google" {
  alias                 = "budget"
  project               = var.project_id
  billing_project       = var.project_id
  user_project_override = true
}

resource "google_billing_budget" "pilot" {
  provider        = google.budget
  billing_account = var.billing_account_id
  display_name    = "OpenPoet Access monthly pilot"

  budget_filter {
    projects               = ["projects/${google_project.pilot.number}"]
    calendar_period        = "MONTH"
    credit_types_treatment = "EXCLUDE_ALL_CREDITS"
  }

  amount {
    specified_amount {
      currency_code = "BRL"
      units         = "3"
    }
  }

  dynamic "threshold_rules" {
    for_each = [0.5, 0.8, 1]
    content {
      threshold_percent = threshold_rules.value
      spend_basis       = "CURRENT_SPEND"
    }
  }

  # Keep the default billing IAM recipients. No custom channel or topic.

  depends_on = [google_project_service.pilot["billingbudgets.googleapis.com"]]

  lifecycle {
    prevent_destroy = true
  }
}
