# Resume after a failed project billing link

This procedure is for one existing active project recorded as tainted
during initial creation. It does not authorize changes. Wait until the
billing quota is confirmed and the operator authorizes state reconciliation.
Never run a saved pre-failure plan. Keep the app and test credentials off.

1. Freeze concurrent writers. Check out the approved revision. In a private
   copy of `terraform/`, install `../backend.tf.example` as `backend.tf`.
   Initialize the existing approved GCS bucket with prefix `vault-pilot`
   and the locked provider. Verify the workspace and remote lineage. Never
   use the bucket bootstrap prefix or migrate an empty local state here.
2. Confirm the latest immutable GCS generation is retained and recoverable.
   Record generation, lineage, serial and a checksum in a restricted change
   record. Inspect state in memory, without printing state, billing IDs or
   credentials. Check that the only partial resource is `google_project.pilot`.
   Compare its ID, project number if recorded, display name, parent, owner
   and creation time with the approved project and Resource Manager.
   Check ACTIVE status, billing disabled, and the intended open BRL account.
   If the state, API or prior creation evidence disagree, stop. Do not
   import a second project, change the suffix or force a state update.
3. Keep both `prevent_destroy` and `deletion_policy = "PREVENT"`. When the
   sole failure is the billing link, and the state generation is unchanged,
   clear only the taint on the existing address under the backend lock with
   `terraform untaint -lock-timeout=60s google_project.pilot`. This writes
   remote state and must not be executed during the offline rehearsal.
   Verify the new serial, unchanged identity and removal of that marker.
   If already healthy, skip this step and reassess any unexpected changes.
4. Leave `temporary_issuer` and `test_writer_expires_at` null. Generate a
   fresh, locked, refreshed plan with the original approved inputs. Check
   the saved plan in memory. Require the project's sole action to be
   `update`, its only intentional change the billing association, and its
   ID and number unchanged. Reject any replacement, deletion, import,
   unknown identity, additional drift or change to another project.
   Expect nine creates for the four service enrollments, project budget,
   audit policy, reader, empty secret and reader binding. The bucket stays
   in its independent state. If the provider proposes any other action,
   stop for review. Do not disable protections, edit state or use targeting.
5. Present the complete redacted plan and its checksum to the operator
   before applying. Recheck the generation, temporary file integrity and
   approval scope. On partial failure stop, preserve both states and report
   what exists. After success verify the link, project identity, budget,
   audit and permissions independently. Only then schedule the writer.
