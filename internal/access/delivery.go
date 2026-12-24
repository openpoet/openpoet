package access

import (
	"bytes"
	"context"
	"io"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

type WritableVault interface {
	Vault
	Put(string, []byte) error
	Forget(string)
}

// Capture is called by the private importer, never by the agent API.
// The provider stages a new opaque handle and compensates a failed commit.
func (b *Broker) Capture(ctx context.Context, owner, id string, src io.Reader) error {
	v, ok := b.vault.(WritableVault)
	if !ok || src == nil || !valid(owner, id) {
		return ErrDenied
	}
	var version int64
	if err := b.db.Reader().GetContext(ctx, &version, `SELECT version FROM access_versions v JOIN access_credentials c ON c.id=v.credential
 JOIN access_principals p ON p.id=c.owner WHERE c.id=? AND p.id=? AND p.kind='owner' AND p.enabled=1 AND c.enabled=1 AND v.active=1`, id, owner); err != nil {
		return ErrDenied
	}
	buf := make([]byte, 65537)
	defer clear(buf)
	n, err := io.ReadFull(src, buf)
	if err != io.ErrUnexpectedEOF || n < 1 {
		return ErrDenied
	}
	handle := uuid.NewString()
	if v.Put(handle, buf[:n]) != nil {
		return ErrUnavailable
	}
	err = b.write(ctx, func(tx *sqlx.Tx) error {
		res, e := tx.ExecContext(ctx, `UPDATE access_versions SET active=0 WHERE credential=? AND version=? AND active=1 AND EXISTS (
 SELECT 1 FROM access_credentials c JOIN access_principals p ON p.id=c.owner WHERE c.id=? AND p.id=? AND p.enabled=1 AND c.enabled=1)`, id, version, id, owner)
		if e != nil {
			return ErrUnavailable
		}
		if changed, _ := res.RowsAffected(); changed != 1 {
			return ErrConflict
		}
		if _, e = tx.ExecContext(ctx, "INSERT INTO access_versions(credential,version,handle,active) VALUES(?,?,?,1)", id, version+1, handle); e != nil {
			return ErrUnavailable
		}
		if _, e = tx.ExecContext(ctx, "UPDATE access_auth_challenges SET closed_at=? WHERE credential=? AND closed_at IS NULL", b.now().Unix(), id); e != nil {
			return ErrUnavailable
		}
		return b.audit(ctx, tx, "captured", Identity{Agent: owner}, authorization{Grant: Grant{Credential: id}, Version: version + 1}, "")
	})
	if err != nil {
		v.Forget(handle)
	}
	return err
}

// Receiver is an installation-controlled connector. Verify must establish
// an isolated, authenticated channel pinned to this exact destination.
// Deliver returns only after the isolated process has discarded the input.
type Receiver interface {
	Verify(context.Context, Destination) error
	Deliver(context.Context, Destination, string, io.Reader) (DeliveryProof, error)
}
type DeliveryProof struct{ Received, Consumed bool }

func (b *Broker) deliver(ctx context.Context, i Identity, a authorization, out *Receipt) error {
	if a.Operation != "service.deliver" || b.receiver == nil || b.vault == nil {
		return ErrDenied
	}
	var bound int
	err := b.db.Reader().GetContext(ctx, &bound, `SELECT count(*) FROM access_delivery_bindings WHERE service=? AND credential=? AND executor_revision=? AND enabled=1`, a.Service, a.Credential, a.Destination.Revision)
	if err != nil || bound != 1 || b.receiver.Verify(ctx, a.Destination) != nil {
		return ErrDenied
	}
	var proof DeliveryProof
	err = b.vault.With(ctx, a.handle, func(p []byte) error {
		if b.recheck(ctx, i, a) != nil {
			return ErrDenied
		}
		var e error
		proof, e = b.receiver.Deliver(ctx, a.Destination, out.ID, bytes.NewReader(p))
		return e
	})
	if err != nil || !proof.Received {
		out.State = "indeterminate"
		return ErrUnavailable
	}
	out.State = "delivered"
	if proof.Consumed {
		out.State = "completed"
	}
	return nil
}

// BindDelivery pins the connector to the inventoried account and revision.
// The legacy exclusion is durable even if the delivery is later disabled.
func (b *Broker) BindDelivery(ctx context.Context, owner, service, credential, revision, kind, name string) error {
	if !valid(owner, service, credential, revision, name) || (kind != "mcp" && kind != "profile") {
		return ErrDenied
	}
	return b.write(ctx, func(tx *sqlx.Tx) error {
		var project int64
		if tx.GetContext(ctx, &project, `SELECT s.project FROM access_services s JOIN access_credentials c ON c.account=s.account AND c.enabled=1
 JOIN access_principals p ON p.id=c.owner AND p.kind='owner' AND p.enabled=1
 WHERE s.id=? AND c.id=? AND p.id=? AND s.revision=?`, service, credential, owner, revision) != nil {
			return ErrDenied
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO access_delivery_bindings(service,credential,executor_revision) VALUES(?,?,?)", service, credential, revision); err != nil {
			return ErrConflict
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO access_managed_sources(project,kind,name) VALUES(?,?,?)", project, kind, name); err != nil {
			return ErrConflict
		}
		return b.audit(ctx, tx, "bound", Identity{Agent: owner}, authorization{Grant: Grant{Credential: credential, Scope: Scope{Project: project, Service: service}}}, "")
	})
}
