# Disposable Access process

Run `go test -count=1 ./cmd/openpoet-access-lab` to exercise the child
process and simulated client. Without arguments the command exits before
opening a listener, database or vault. It ignores the web application's
feature flags. Only the explicit `-lab` argument selects this fixture.

The trusted parent owns two private pipes. The child sends its ephemeral
Ed25519 public key. The parent returns the test CA certificate, signed
loopback server certificate and client fingerprint registrations as JSON.
The child reports the ephemeral loopback address and synthetic request.
Subsequent inputs are fingerprints to revoke. A true response confirms
removal for future requests, including requests on open TLS connections.
This does not cancel a previously dispatched operation. Use the broker's
grant or device cut for that. Close the input to drain and discard the lab.

The lab registers one synthetic remote project. A simulated Secret Manager
transport answers only a pinned version in memory. The normal SSH probe uses
a fresh loopback SSH server, ephemeral credentials and a pinned host key.
Only the fixed version query is accepted. Its response is synthetic. No
command is executed on the host and no cloud request is made.

For an offline recovery rehearsal, use `-lab -rehearse` with the same parent
protocol. The first approval captures a baseline. Closing the input drains
the HTTPS server and runs Restore on a separate copy with no executor or
vault. The parent receives aggregate counts only. Missing evidence or a
missing baseline fails the rehearsal. No external backup can be imported.
A new process always starts with an empty grant set.

The simulated controller keeps a separate record in memory, including the
intent before a vault read. An unavailable controller blocks dispatch.
An unacknowledged revocation still takes effect locally and blocks recovery.
This is a single-process simulation, not durable storage or protection from
a privileged host user. It cannot recover after loss of the controller or
reconstruct grants created after the snapshot. The restored copy is never
put into service.

For a future persistent pilot, recovery is manual. Follow
[the quarantine procedure](../../docs/access-recovery.md) using a current,
independently maintained control record. Keep dispatch blocked if provenance,
freshness or coverage is uncertain.
