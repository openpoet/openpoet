# One supervised Secret Manager read

This is a proposed procedure after approval. The Terraform root creates
an empty secret. It does not provision the test harness, token issuer
permissions, counters or a writer. Keep the application disabled. Use
only disposable random data that grants no access to anything.

## Prerequisites beyond the root

* Verify budget recipients, clock, expiry, project number, IAM inheritance
  and Data Read logging with no exemptions or sink exclusions. Check that
  the log reader can query both Data Access and Policy Denied records.
  Allow Logging API use and restricted log viewing, e.g. a separate auditor
  with roles/logging.privateLogViewer. Verify serviceusage.services.use on
  the quota project where required.
* Enable iamcredentials.googleapis.com on the approved consumer project
  through reviewed infrastructure. Temporarily allow a trusted operator
  iam.serviceAccounts.getAccessToken only on the executor account, with
  an expiration condition. Prefer a custom role over the broader Service
  Account Token Creator. Never give the executor token minting rights.
* Authorize a separate supervised writer on the pilot secret for
  secretmanager.versions.add, list, get, disable and destroy. Verify
  secretmanager.versions.access is absent for that identity, including
  inherited and group grants. Use that writer as the negative control.
  Keep both privileged operator identities off the executor host.
* Provision a reviewed one-shot reader, private input channel, independent
  counters and an audit verifier. Use no shell interpolation, terminal
  echo, request tracing, core dumps, local credential files or ambient
  fallback. Never send the payload or bearer credentials to Terraform.
  If using remote state, approve its separate backend and object permissions.

## Request accounting

Use one trusted writer and one dispatch path. Before any attempt, reserve
capacity with an atomic durable transaction outside the disposable runtime.
Count attempts across callers, sessions, restarts and all versions of the
secret. Use a rolling 31-day window for a conservative monthly ceiling.
Never refund uncertain calls. Refuse on missing state, gaps, concurrency
conflicts or exhausted limits. Disable automatic retries and redirects.

* Serialize writes. List every page of version metadata and count all
  versions except DESTROYED, including disabled and pending destruction.
  Refuse a third live version or third add attempt in the window. Confirm
  the actual result before another write. A timeout requires reconciliation.
* Permit at most 1,000 access attempts per window, including the negative
  test. Reserve both test calls before issuing credentials. Check independent
  logs against reservations and suspend issuance on any discrepancy.
  Restrict refresh and direct IAM paths. A bearer token can bypass local
  counting if copied. The budget and IAM binding provide no hard monthly
  request cap. Use trusted mediation and isolation before sensitive use.

## Procedure

1. Start from an empty pilot secret. Record UTC start time and the
   canonical resource name. From a trusted writer generate 32 random
   bytes with the OS random source in memory. Retain their SHA-256 digest
   in the verifier. Send the bytes once via AddSecretVersion over TLS.
   Clear the writer buffers. Record only the returned numeric version.
   Validate its parent and ENABLED state through metadata.
2. From the trusted operator call IAM Credentials GenerateAccessToken
   for the executor with a 300-second lifetime and the cloud-platform
   scope. Remove the temporary minting grant after issuance. Pass only
   the short-lived token to the single-use reader via an authenticated
   confidential channel and inherited private pipe. Independently verify
   issuer, target, lifetime and version. Keep admin tokens off this path.
3. Construct NewSecretManagerVault with a fixed authenticated transport,
   project number, numeric version and deadline. Call With once. Within
   the callback compare the digest and length in memory. Require a valid
   checksum, exact version and match. Report pass or fail only. No SSH
   command, app listener or interactive session is needed. Terminate the
   reader and clear all owned buffers.
4. While the same version remains ENABLED, request AccessSecretVersion
   once as the non-reader writer from the trusted environment. Require
   HTTP 403 PERMISSION_DENIED for secretmanager.versions.access. A missing
   scope, API, quota permission or version cannot establish this. Discard
   responses without printing them. Unexpected success fails the rehearsal.
5. Always clean up, even on error. Disable the version immediately after
   the probes, then request destruction and verify DESTROYED by metadata.
   If destruction is delayed keep it disabled, count it and track final
   destruction. Remove temporary privileges and verify token expiration.
   Removing the minting grant alone does not invalidate an issued token.
6. Query Cloud Logging in the test interval with the following filter.
   Check project, secret, version, timestamps, caller and delegation against
   the two reservations. Record only sanitized evidence. Require one
   success (status code absent or zero) and one denial (code 7, access
   permission denied). Allow for ingestion delay without repeating probes.
   Missing or inconsistent evidence blocks approval of the next test.

```text
protoPayload.serviceName="secretmanager.googleapis.com"
protoPayload.methodName="google.cloud.secretmanager.v1.SecretManagerService.AccessSecretVersion"
(log_id("cloudaudit.googleapis.com/data_access") OR log_id("cloudaudit.googleapis.com/policy"))
```
