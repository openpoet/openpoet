# One supervised Secret Manager read

Run only after [project recovery](resume.md) and explicit authorization.
Keep the application disabled. The reader, verifier, counters and secure
delivery path must be ready first. This test uses disposable random bytes
that grant no access to anything. No SSH connection is required.

## Review each plan before applying

Present the operator with the resource addresses, actions and checksum of
each new plan before any apply. Check the live project and backend before
each step. Stop on drift or an unexpected change. Use only Terraform for
account and IAM changes. Never create service account keys. Fix the UTC
deadlines once, without sliding them forward on subsequent plans.

| Phase | Inputs | Only expected changes |
| --- | --- | --- |
| Normal | Both inputs null | No test resources |
| Prepare | `temporary_issuer` for the operator (15 minutes), `test_writer_expires_at` at 60 minutes | Create writer account, writer role, secret binding, mint role and two account bindings |
| Stop issuance | Null issuer, unchanged writer deadline | Remove two mint bindings and the mint role |
| Finish | Both null | Remove writer secret binding, writer role and writer account |

The two custom roles are defined in the pilot project. Their bindings
are limited to the individual identities and secret. Record the writer's
unique numeric account ID for deletion checks. Never assume that the
same email implies the same identity.

## Effective permissions and external prerequisites

* Verify budget recipients, clock, expiry, project number, IAM inheritance
  and Data Read logging with no exemptions or sink exclusions. Check that
  the log reader can query both Data Access and Policy Denied records.
  Allow Logging API use and restricted log viewing, e.g. a separate auditor
  with roles/logging.privateLogViewer. Verify serviceusage.services.use on
  the quota project where required.
* Check the configured IAM Credentials API and the operator's temporary
  iam.serviceAccounts.getAccessToken bindings on the two accounts. Check
  expiry, no signing rights, and no self-issuance. Verify the reader has
  only the expected secret access. Check project and ancestor roles too.
* Verify the temporary writer has only the pilot secret binding for
  secretmanager.versions.add, list, get, disable and destroy. Verify
  secretmanager.versions.access is absent for that identity, including
  inherited and group grants. Use that writer as the negative control.
  Keep both privileged operator identities off the executor host.
* Provision a one-shot reader, private input channel, independent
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

1. Start from an empty pilot secret. Verify independent evidence capture.
   Record UTC start time and canonical resource name. Reserve both read
   attempts and one version addition. Review the stop-issuance plan before
   minting. On a trusted controller use IAM Credentials GenerateAccessToken
   for the writer and reader separately with the cloud-platform scope and
   300-second lifetimes. Record only the identities and deadlines. Keep
   the writer token on the controller. Apply only the reviewed removal
   of issuance permissions immediately after minting. If there is too
   little time to clean up, abort before writing. Removing minting rights
   does not invalidate tokens already issued.
2. As the writer, generate 32 random bytes in memory with the OS
   random source. Retain their SHA-256 digest
   in the verifier. Send the bytes once via AddSecretVersion over TLS.
   Clear the writer buffers. Record only the returned numeric version.
   Validate its parent and ENABLED state through metadata.
   Pass only the reader token to the single-use reader via an authenticated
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
   destruction. If cleanup cannot complete before token expiry, block the
   next test, preserve evidence and request an approved recovery plan.
   Never extend grants automatically. Once destruction is confirmed, set
   both inputs to null and present the removal plan before applying it.
   Verify removal even if the access checks failed.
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

## Evidence of removal

Keep only sanitized results outside the temporary runtime. Do not restore
a deleted identity to test it.

1. Check the reader IAM policy for removal of the temporary issuer. Verify
   removal of the writer issuer binding before account deletion. Check secret IAM
   policy version 3 for absence of the writer, including deleted-principal
   references. Verify the reader grant is unchanged. Check project IAM for
   unexpected grants. Query the two custom roles including deleted roles
   and require absence or deleted status.
2. Under the same authorized operator, require the writer absent from a
   complete active-account listing and GET by the recorded unique ID to
   return NOT_FOUND. Confirm the reader is still present. A permission
   error proves nothing. Corroborate with a successful DeleteServiceAccount
   Admin Activity event matching the writer ID or its verified email, the
   operator and the test interval. Recheck after IAM propagation if needed.
3. Confirm the version is DESTROYED and the two tokens have expired.
   Confirm the six temporary addresses are absent from remote state and
   the refreshed null-input plan has zero changes. Preserve the two access
   outcomes and the removal audit references separately. A missing proof
   leaves the test incomplete. IAM soft deletion can allow recovery during
   Google's retention period. These checks prove removal from active use,
   not immediate permanent erasure.
