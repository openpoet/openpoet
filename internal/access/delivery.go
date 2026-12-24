package access

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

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
 JOIN access_principals p ON p.id=c.owner WHERE c.id=? AND p.id=? AND p.kind='owner' AND p.enabled=1 AND c.enabled=1 ORDER BY version DESC LIMIT 1`, id, owner); err != nil {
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
		// Match the latest generation even when every scoped version retired.
		res, e := tx.ExecContext(ctx, `UPDATE access_versions SET active=0 WHERE credential=?1 AND ?2=(SELECT max(version) FROM access_versions WHERE credential=?1) AND (active=1 OR version=?2) AND EXISTS (
 SELECT 1 FROM access_credentials c JOIN access_principals p ON p.id=c.owner WHERE c.id=?1 AND p.id=?3 AND p.enabled=1 AND c.enabled=1)`, id, version, owner)
		if e != nil {
			return ErrUnavailable
		}
		if changed, _ := res.RowsAffected(); changed < 1 {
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
// Recycle is idempotent by use ID. A nil error attests destruction of
// the input and termination of any derived process or session.
type Receiver interface {
	Verify(context.Context, Destination) error
	Recycle(context.Context, Destination, string) error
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
	dispatched := false
	var proof DeliveryProof
	err = b.vault.With(ctx, a.handle, func(p []byte) error {
		if err := b.write(ctx, func(tx *sqlx.Tx) error {
			current, e := b.authorize(ctx, tx, i, a.ID, a.Scope)
			if e != nil || current != a {
				return ErrDenied
			}
			raw, e := json.Marshal(a.Destination)
			if e != nil {
				return ErrUnavailable
			}
			_, e = tx.ExecContext(ctx, "INSERT INTO access_recycles(use_id,destination,grant_id,version,device) VALUES(?,?,?,?,(SELECT device FROM access_device_sessions WHERE session=?))", out.ID, string(raw), a.ID, a.Version, i.Session)
			return e
		}); err != nil {
			return err
		}
		var e error
		dispatched = true
		proof, e = b.receiver.Deliver(ctx, a.Destination, out.ID, bytes.NewReader(p))
		return e
	})
	if !dispatched {
		if ctx.Err() != nil || err == ErrDenied {
			return ErrDenied
		}
		return ErrUnavailable
	}
	if !proof.Received {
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
	var expected int64
	if b.db.Reader().GetContext(ctx, &expected, `SELECT s.project FROM access_services s JOIN access_credentials c ON c.account=s.account AND c.enabled=1
 JOIN access_principals p ON p.id=c.owner AND p.kind='owner' AND p.enabled=1 WHERE s.id=? AND c.id=? AND p.id=? AND s.revision=?`, service, credential, owner, revision) != nil {
		return ErrDenied
	}
	release, err := b.prepareCutover(ctx, expected, kind, name)
	if err != nil {
		return err
	}
	defer release()
	return b.write(ctx, func(tx *sqlx.Tx) error {
		var project int64
		if tx.GetContext(ctx, &project, `SELECT s.project FROM access_services s JOIN access_credentials c ON c.account=s.account AND c.enabled=1
 JOIN access_principals p ON p.id=c.owner AND p.kind='owner' AND p.enabled=1
 WHERE s.id=? AND c.id=? AND p.id=? AND s.revision=?`, service, credential, owner, revision) != nil {
			return ErrDenied
		}
		if expected != project || cleanLegacy(ctx, tx, project, kind, name) != nil {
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

// Recycle only after dispatch has settled. The pinned destination is the
// original recipient, even if the current route or permission has changed.
func (b *Broker) recycle(ctx context.Context, grant string) (int, error) {
	var rows []struct {
		ID, Destination, Actor, Client, Session, Credential, Operation, Purpose string
		Version, Revision                                                       int64
	}
	if err := b.db.Reader().SelectContext(ctx, &rows, `SELECT r.use_id id,r.destination,g.consumer actor,g.client,coalesce(u.session,'') session,g.credential,g.operation,g.purpose,r.version,g.revision
 FROM access_recycles r LEFT JOIN access_uses u ON u.id=r.use_id JOIN access_grants g ON g.id=r.grant_id WHERE g.id=? AND (g.revoked_at IS NOT NULL OR r.recall=1)
 AND r.discarded_at IS NULL AND coalesce(u.state,'') NOT IN ('queued','running','stopping')`, grant); err != nil {
		return 0, ErrUnavailable
	}
	var warning error
	for _, row := range rows {
		var d Destination
		if b.receiver == nil || json.Unmarshal([]byte(row.Destination), &d) != nil || b.receiver.Recycle(ctx, d, row.ID) != nil {
			if e := b.discardFailure(ctx, row.ID); e != nil {
				warning = errors.Join(warning, e)
			}
			continue
		}
		if e := b.safetyWrite(ctx, func(tx *sqlx.Tx) error {
			res, e := tx.ExecContext(ctx, "UPDATE access_recycles SET discarded_at=? WHERE use_id=? AND discarded_at IS NULL", b.now().Unix(), row.ID)
			if e != nil {
				return ErrUnavailable
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return nil
			}
			a := authorization{Grant: Grant{ID: grant, Credential: row.Credential, Scope: Scope{d.Project, d.Service, row.Operation, row.Purpose}}, Destination: d, Version: row.Version, Revision: row.Revision}
			return b.audit(ctx, tx, "discarded", Identity{row.Actor, row.Client, row.Session}, a, row.ID)
		}); e != nil {
			warning = errors.Join(warning, e)
		}
	}
	var n int
	if e := b.db.Reader().GetContext(ctx, &n, `SELECT (SELECT count(*) FROM access_uses WHERE grant_id=?1 AND state='stopping')
 + (SELECT count(*) FROM access_recycles r JOIN access_grants g ON g.id=r.grant_id LEFT JOIN access_uses u ON u.id=r.use_id
 WHERE g.id=?1 AND r.discarded_at IS NULL AND coalesce(u.state,'')<>'stopping' AND (r.recall=1 OR g.revoked_at IS NOT NULL))`, grant); e != nil {
		return 0, ErrUnavailable
	}
	return n, warning
}

// The first failed attempt starts the deadline, independently of how long
// ago delivery occurred. Maintenance repeats the warning until resolution.
func (b *Broker) discardFailure(ctx context.Context, id string) error {
	var overdue bool
	err := b.safetyWrite(ctx, func(tx *sqlx.Tx) error {
		now := b.now().Unix()
		if _, e := tx.ExecContext(ctx, "UPDATE access_recycles SET failed_at=? WHERE use_id=? AND failed_at IS NULL AND discarded_at IS NULL", now, id); e != nil {
			return ErrUnavailable
		}
		var warned bool
		if tx.QueryRowContext(ctx, "SELECT failed_at<=?,warned_at IS NOT NULL FROM access_recycles WHERE use_id=? AND discarded_at IS NULL", now-int64(time.Hour/time.Second), id).Scan(&overdue, &warned) != nil {
			return nil
		}
		if !overdue || warned {
			return nil
		}
		if _, e := tx.ExecContext(ctx, "UPDATE access_recycles SET warned_at=? WHERE use_id=?", now, id); e != nil {
			return ErrUnavailable
		}
		return b.discardEvent(ctx, tx, id, "", "discard_overdue", "unconfirmed")
	})
	if err != nil || overdue {
		return ErrUnavailable
	}
	return nil
}
func (b *Broker) discardEvent(ctx context.Context, tx *sqlx.Tx, id, owner, kind, reason string) error {
	var a authorization
	if tx.QueryRowContext(ctx, `SELECT g.id,g.granted_by,g.project,g.service,g.credential,g.operation,g.revision,r.version
 FROM access_recycles r LEFT JOIN access_uses u ON u.id=r.use_id JOIN access_grants g ON g.id=r.grant_id
 JOIN access_principals p ON p.id=g.granted_by AND p.kind='owner' AND p.enabled=1
 WHERE r.use_id=? AND r.warned_at IS NOT NULL AND r.discarded_at IS NULL AND (r.recall=1 OR g.revoked_at IS NOT NULL)`, id).Scan(&a.ID, &a.Owner, &a.Project, &a.Service, &a.Credential, &a.Operation, &a.Revision, &a.Version) != nil || owner != "" && owner != a.Owner {
		return ErrDenied
	}
	a.Purpose = reason
	return b.audit(ctx, tx, kind, Identity{Agent: owner}, a, id)
}

// CloseDiscard records acceptance of residual risk, never a receiver receipt.
func (b *Broker) CloseDiscard(ctx context.Context, owner, id, reason string) error {
	if !valid(owner, id) || (reason != "retired" && reason != "security_incident") {
		return ErrDenied
	}
	return b.safetyWrite(ctx, func(tx *sqlx.Tx) error {
		if e := b.discardEvent(ctx, tx, id, owner, "closed_unconfirmed", reason); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO access_unconfirmed SELECT grant_id FROM access_recycles WHERE use_id=?", id); e != nil {
			return ErrUnavailable
		}
		_, e := tx.ExecContext(ctx, "DELETE FROM access_recycles WHERE use_id=?", id)
		return e
	})
}
