# Plan-only regression tests. Both Google provider configurations are mocked.
mock_provider "google" {}
mock_provider "google" {
  alias = "budget"
}

variables {
  project_id         = "example-pilot-local"
  billing_account_id = "000000-000000-000000"
  region             = "southamerica-east1"
  pilot_expires_at   = "2099-01-01T00:00:00Z"
}

run "no_writer_during_resume" {
  command = plan
  assert {
    condition = (
      length(google_service_account.test_writer) == 0 &&
      length(google_project_iam_custom_role.test_writer) == 0 &&
      length(google_secret_manager_secret_iam_member.test_writer) == 0 &&
      length(google_service_account_iam_member.issue_writer) == 0 &&
      length(google_project_iam_custom_role.mint) == 0 &&
      length(google_service_account_iam_member.mint) == 0
    )
    error_message = "Resuming the project must not start the temporary test window."
  }
}

run "writer_window" {
  command = plan
  variables {
    temporary_issuer = {
      email      = "operator@example.com"
      expires_at = timeadd(timestamp(), "10m")
    }
    test_writer_expires_at = timeadd(timestamp(), "60m")
  }
  assert {
    condition = (
      google_service_account.test_writer[0].account_id != google_service_account.executor.account_id &&
      toset(google_project_iam_custom_role.test_writer[0].permissions) == toset([
        "secretmanager.versions.add", "secretmanager.versions.list", "secretmanager.versions.get",
        "secretmanager.versions.disable", "secretmanager.versions.destroy"
      ]) &&
      google_secret_manager_secret_iam_member.test_writer[0].secret_id == google_secret_manager_secret.version_probe.secret_id &&
      one(google_secret_manager_secret_iam_member.test_writer[0].condition).expression == "request.time < timestamp(\"${var.test_writer_expires_at}\")"
    )
    error_message = "The writer must have only temporary version management on the pilot secret."
  }
  assert {
    condition = (
      toset(google_project_iam_custom_role.mint[0].permissions) == toset(["iam.serviceAccounts.getAccessToken"]) &&
      google_service_account_iam_member.issue_writer[0].member == google_service_account_iam_member.mint[0].member &&
      one(google_service_account_iam_member.issue_writer[0].condition).expression == "request.time < timestamp(\"${var.temporary_issuer.expires_at}\")"
    )
    error_message = "Minting must be restricted to the supervised operator and a short deadline."
  }
}

run "stop_issuance_before_cleanup" {
  command = plan
  variables {
    test_writer_expires_at = timeadd(timestamp(), "60m")
  }
  assert {
    condition = (
      length(google_service_account_iam_member.issue_writer) == 0 &&
      length(google_service_account_iam_member.mint) == 0 &&
      length(google_project_iam_custom_role.mint) == 0 &&
      length(google_secret_manager_secret_iam_member.test_writer) == 1
    )
    error_message = "Closing token issuance must preserve the writer for version cleanup."
  }
}

run "expired_writer" {
  command = plan
  variables {
    test_writer_expires_at = "2000-01-01T00:00:00Z"
  }
  expect_failures = [google_service_account.test_writer]
}

run "writer_too_long" {
  command = plan
  variables {
    test_writer_expires_at = timeadd(timestamp(), "3h")
  }
  expect_failures = [google_service_account.test_writer]
}

run "issuer_outlives_writer" {
  command = plan
  variables {
    temporary_issuer = {
      email      = "operator@example.com"
      expires_at = timeadd(timestamp(), "60m")
    }
    test_writer_expires_at = timeadd(timestamp(), "10m")
  }
  expect_failures = [google_service_account_iam_member.issue_writer]
}
