# Secret Manager for the Linux version probe

This root owns a new disposable project, its billing link, four service
enrollments, a monthly project budget, one reader service account, a read
audit policy, an empty Secret Manager secret and a time-limited IAM binding.
It leaves the application and its feature switches untouched.

## Before planning

* Confirm a globally available ID, parent and project quota. Verify project
  creation, billing association, budget, service usage, project IAM, service
  account and Secret Manager administration permissions for the provisioner.
  Check organization policies, default services and any default networking.
  This root does not request Compute Engine, network provisioning, a key
  or an external identity provider. Temporary issuance is opt-in.
* Use an **open BRL billing account**. The proposed amount uses BRL and must
  match the account currency. For other currencies stop and approve a local
  amount and exchange-rate margin first. A plan with a placeholder billing ID
  cannot validate the link, API availability, permissions or currency.
* Check the bootstrap API consumer separately. Project creation and billing
  linking need Resource Manager and Cloud Billing access before the project
  exists. Service Usage must be available to enable the pilot services. The
  budget provider charges request quota to the new project. Confirm permission
  to use services there and manage budgets on the billing account.
* Keep shared state in a restricted, encrypted, locked and versioned backend
  outside the pilot's failure domain. No remote backend is selected here.
  Local state is only for disposable planning. Keep plans and inputs out of Git.
  Run with short-lived credentials from a trusted provisioning environment.

If creation stopped at the billing link, follow [the recovery checks](resume.md)
before planning. Never rerun bootstrap against that project.

## State bootstrap

The separate `state/` root creates just the protected bucket in an existing
trusted administration project using `state_project_id` and `state_bucket`.
Review inherited administration and storage access before use. Never grant
the executor access to either state. The project budget excludes this bucket.
Archived generations become eligible for removal after 30 days with at
least ten newer generations.

On first use, review both initial plans in private working directories.
Create only the bucket from its saved plan. Verify uniform access, public
access prevention, versioning and IAM. In each working copy install
`backend.tf.example` as `backend.tf`. Migrate the bucket state with
`terraform init -migrate-state` using backend arguments for the approved
bucket and prefix `state-bootstrap`. Confirm state parity before removing
the local backup. Initialize the pilot with prefix `vault-pilot`, then
regenerate and compare its plan against the reviewed resource list before
applying. For later runs, configure both remote backends before planning.
Keep authorization exclusively in memory. Never initialize a second
local state for existing resources.

## Inputs

| Input | Meaning |
| --- | --- |
| `project_id` | New, dedicated project ID |
| `organization_id` | Optional approved numeric organization ID |
| `billing_account_id` | Existing BRL billing account ID |
| `region` | Approved single replica location |
| `pilot_expires_at` | Absolute UTC timestamp in YYYY-MM-DDThh:mm:ssZ format |
| `temporary_issuer` | Optional supervised operator email and fixed UTC expiry, at most two hours ahead |
| `test_writer_expires_at` | Optional fixed UTC deadline for the writer, within two hours and the pilot window |

The token issuer gets only access token issuance on the executor and, when
enabled, the temporary writer. Closing issuance does not revoke issued tokens.
The writer receives a separate custom role bound only on the test secret.
Keep both inputs null except for the supervised [read test](first-read.md).
The writer deadline ends access. Terraform cleanup removes the identity.

## Cost controls and access

The BRL 3 monthly budget covers only this project, before credits. Thresholds at
50%, 80% and 100% use default billing IAM recipients. Verify delivery before
testing. Reporting lags and **alerts do not stop spending**. Bound requests,
logging and runtime separately and stop manually if costs diverge.

The [central bank selling rate](https://api.bcb.gov.br/dados/serie/bcdata.sgs.1/dados?formato=json&dataInicial=24/12/2026&dataFinal=24/12/2026)
on 2026-12-24 was BRL 5.6779 per USD. BRL 3 leaves approximately 47% room
for exchange-rate movements against a USD 1 target. Verify the current rate
and the billing conversion before issuing access and at each monthly review.
Pause and revise the amount if either rate approaches BRL 3 per USD.

This is a global secret with one user-managed replica. Restrict membership
and verify inherited access and impersonation rights. The reader can access
all enabled versions of this secret until the deadline. Pin one numeric
version in the connector. Bootstrap and rotation require a separate writer
and an approved private channel. Keep payloads out of Terraform variables,
resources, data sources, outputs, provisioners and state.

The root owns the Secret Manager audit configuration in this new project.
It enables DATA_READ without exemptions. Verify the executor's allowed and
denied accesses in Cloud Audit Logs, retention, routing and restricted log
readers before handling sensitive data. Correlate time, identity and version
with application receipts. Do not log payloads.

For the first authorized test, follow the [read rehearsal](first-read.md).

## Retirement

Revoke access and drain operations. Remove any target-side authorization,
disable the reader and secret versions, and preserve independent audit
evidence. Expiration deletes the secret and all versions even with Terraform
deletion guards. It cannot invalidate a previously delivered key. The
deadline does not change user grants. There is no automatic rotation.

Retirement needs a separately reviewed change to the deletion guards. Keep
the budget, audit and API dependencies available until cleanup is verified.
Review the deletion plan and remove only pilot resources. Service enrollments
leave APIs enabled during teardown. Verify billing detachment and project
shutdown with the billing administrator. Retain state history and check
delayed costs. Never delete the billing account or a shared backend.

## Offline checks

Run in `terraform/` with the provider available and no cloud credentials.

```sh
terraform fmt -check -recursive
terraform init -backend=false -input=false -lockfile=readonly
terraform validate
# Terraform 1.7+ for mock providers. Use a disposable local copy.
terraform test -filter=tests/writer.tftest.hcl
```

These checks cover syntax, provider schema and mock plans. They do not
verify live permissions, billing or deletion.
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
