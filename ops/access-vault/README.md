# Secret Manager for the Linux version probe

This Terraform root describes a disposable pilot. It manages one empty
Secret Manager secret with a single user-managed replica, one additive
IAM membership on that secret, and optionally the service audit settings.
It leaves the application and its feature switches untouched.

## Before planning

* Select a dedicated test project and a permitted replica location. Verify
  billing, organization policies, the Secret Manager API, and the absence of
  a conflicting secret or another state owner. Replication controls storage
  of the payload. This is a global secret with one replica, not a regional
  endpoint or a data residency guarantee for all metadata.
* Select an existing, dedicated executor service account. Check inherited
  roles, group membership, impersonation rights and audit exemptions.
  Prefer a workload identity with short-lived credentials. On an external
  Linux host, constrain federation to the issuer, audience and subject of
  the executor. Do not share this identity with sessions or the deployer.
* Locate the infrastructure repository and approved backend. Use a separate
  locked, encrypted and versioned state with tightly scoped access. No
  backend is selected here. The default local state is unsuitable for
  shared operation. Keep plan files, local inputs and state outside Git.
* Confirm the pilot end and the audit owner. Review a future plan for
  unexpected replacements, policy changes or additional resources.

## Inputs

| Required input | Meaning |
| --- | --- |
| `project_id` | Existing Google Cloud project ID |
| `region` | One approved storage location |
| `executor_service_account` | Service account email without an IAM prefix |
| `pilot_expires_at` | Absolute UTC timestamp in YYYY-MM-DDThh:mm:ssZ format |
| `audit_mode` | Explicit audit ownership choice described below |

The runtime gets the Secret Accessor role on the pilot secret. It can
access every enabled version of that one secret. Restrict the connector to
the approved numeric version and disable superseded versions. Bootstrap
and rotation require a separate authorized writer. Keep the payload out
of Terraform variables, resources, data sources, outputs and provisioners.
Inject it through a private, independently audited channel after approval.

**Expiration deletes the secret and all versions.** Terraform deletion
guards cannot prevent server-side expiration. Use this only for a new,
disposable credential. Revoke the host-side authorization and confirm
cleanup before expiry. Deleting a secret cannot invalidate a key that
has already been delivered. The timestamp does not change the user's
grant. No automatic rotation or renewal is configured.

## Audit ownership

* `verified_existing` leaves project IAM untouched. Verify inherited and
  project coverage for Secret Manager admin reads, data reads and writes,
  including the executor and writer. This is an operator attestation.
  Terraform cannot prove this coverage offline.
* `manage_service` manages the complete Secret Manager audit configuration
  for the project. It enables ADMIN_READ, DATA_READ and DATA_WRITE without
  exemptions. Only choose it after checking existing configuration and
  ownership. Reconcile any existing resource before taking control. Do
  not share ownership with another stack or an authoritative project IAM
  policy. Changes can affect log volume and exemptions for other workloads.

In either mode verify an allowed and a denied access in Cloud Audit Logs
with synthetic material. Correlate the executor, resource version, time and
result with the application receipt. Track the requesting agent, project,
session, device and purpose in the application. Never log payloads.
Review log routing, retention, restricted readers and cost independently.

## Offline checks

Run in `terraform/` with the provider available and no cloud credentials.

```sh
terraform fmt -check -recursive
terraform init -backend=false -input=false -lockfile=readonly
terraform validate
```

These checks verify configuration syntax and provider schema only.
The [Secret Manager price table](https://cloud.google.com/secret-manager/pricing)
counts enabled and disabled versions per location, and access operations.
Cloud Logging, host capacity and identity integration are separate.

## Runtime boundary

Access routes are off by default. The development gate still requires
`OPENPOET_ACCESS_DEV=1` and an allowed development listener. Under that
gate the installer selects the routes with `OPENPOET_ACCESS_MODE`.

| Mode | Behavior |
| --- | --- |
| `off` | No routes, installer, broker startup or vault traffic |
| unset or `lab` | Disposable synthetic database and UI demo only |
| `secret-manager` | Authenticated API with a read-only vault and a mediated executor |
| any other value | Reject configuration and leave routes unmounted |

The pilot requires three pieces of non-secret metadata. Use the canonical
numeric project number in `OPENPOET_ACCESS_PROJECT_NUMBER`, the approved
positive decimal version in `OPENPOET_ACCESS_VERSION` and the Terraform
pilot deadline in `OPENPOET_ACCESS_EXPIRES_AT` (RFC 3339). The vault pins
the secret name from this root. Enroll its `Handle()` as the credential
version reference and record the same expiry. Changing the project or
version requires updating the trusted enrollment. Aliases are rejected.

The application does not ship a real installer yet. The real-mode selection
leaves routes unmounted until an installation can supply the authenticated
transport, verified caller and isolated executor. Never substitute the lab
owner, ambient credentials or a session-selected destination. Refuse access
when a dependency fails. Do not log request bodies or transport diagnostics.

Each authorized read checks the returned resource name and CRC32C. The
connector clears the response buffer and the decoded material it owns.
The executor must not retain borrowed bytes. TLS, SSH and runtime copies
require separate process isolation and a bounded process lifetime.
