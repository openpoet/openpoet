# Recovering an Access broker in quarantine

A damaged audit chain or a failed startup check blocks new operations.
Reopening, pruning and an in-place restore cannot clear quarantine safely.
There is no unlock command. Keep dispatch disabled throughout recovery.

1. Isolate the dispatcher. Preserve a consistent forensic copy of SQLite
   (including pending WAL state), the installed version and the independent
   control records. Restrict access to the copies. Never export material to logs.
   Leave emergency revocation and recall available through the safety path.
   Record further cuts and outstanding deliveries independently.
2. Identify the cause. Treat unverified deliveries as still in use. Arrange
   revocation or rotation at the issuer with the owner where needed.
   Never delete the fault marker, edit events, recompute seals or roll back
   to a binary that ignores source protections. A writer with full database
   access can rewrite the chain. Local verification alone cannot establish trust.
3. In isolation, use a separate known-good snapshot and a current trusted
   RecoveryState from outside the damaged database. Verify provenance and
   completeness through the final cut, including grant revisions, device cuts,
   replay markers, all scoped vault references, sequence watermark and gaps.
   Reconcile later manual closures and pending deliveries separately. The
   manifest cannot reconstruct those receipts. A simulator manifest from the
   damaged copy is insufficient. If evidence is missing, stay blocked.
4. With exclusive access to the clean copy, invoke access.Restore offline
   using the matching schema and an isolated vault. Restore can prune
   superseded material. Never point a rehearsal at the live vault.
   On error, discard the working copy and keep the original quarantined.
5. Check startup and chain verification, all later revocations, disabled
   bindings, retired sources, indeterminate uses, pending recalls and replay
   refusal. Test with synthetic data. Require fresh authenticated device and
   session bindings and independent clearance before resuming. Stop again
   if any evidence diverges.

The independent authority and operational recovery tooling are external
dependencies. TestQuarantineRequiresCleanSnapshot exercises the offline
library with synthetic control state only.

## Protected launches and unreadable workspace paths

A protected launch checks the registered project, its worktree and their
resolved paths against user configuration. A protected server name under
another workspace can block startup if that workspace cannot be resolved
because of a permission error. An inaccessible alias could still point to
the current project. Skipping it would let a protected entry through.

Verify the path as the runner's OS user on the target machine. Have the
owner remove a stale entry or restore the minimum traversal rights required
for resolution. Do not copy configuration contents into logs or support
messages. A resolved, unrelated workspace does not block the launch.
