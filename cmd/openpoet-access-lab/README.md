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

The inventory, devices, probe and vault are synthetic. No hosting, real
destination, cloud budget or external adapter is configured. The process
has no restore or import option. A fresh start creates an empty grant set.
Process separation alone does not protect against a privileged host user.

For a future persistent pilot, recovery is manual. Follow
[the quarantine procedure](../../docs/access-recovery.md) using a current,
independently maintained control record. Keep dispatch blocked if provenance,
freshness or coverage is uncertain. This lab does not provide that record.
