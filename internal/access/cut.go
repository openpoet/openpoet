package access

import (
	"context"
	"errors"

	"github.com/jmoiron/sqlx"
)

// Cut reasons are enumerated so a caller cannot write arbitrary text to audit.
type Cut struct{ Scope, Target, Reason string }

func (b *Broker) recordCut(ctx context.Context, tx *sqlx.Tx, actor, owner string, c Cut) error {
	if _, err := tx.ExecContext(ctx, "INSERT INTO access_cuts(scope,target,reason,owner,actor,at) VALUES(?,?,?,?,?,?)", c.Scope, c.Target, c.Reason, owner, actor, b.now().Unix()); err != nil {
		return ErrUnavailable
	}
	if c.Scope == "device" {
		if err := b.audit(ctx, tx, "device_cut", Identity{Agent: actor}, authorization{Grant: Grant{Scope: Scope{Purpose: c.Reason}}, Destination: Destination{Target: c.Target}}, ""); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE access_events SET owner_id=? WHERE seq=(SELECT max(seq) FROM access_events)", owner); err != nil {
			return ErrUnavailable
		}
	}
	return nil
}

func (b *Broker) BindDevice(ctx context.Context, owner, session, device string) error {
	if !valid(owner, session, device) {
		return ErrDenied
	}
	if _, err := b.db.ExecContext(ctx, "INSERT INTO access_device_sessions(device,session,owner) VALUES(?,?,?)", device, session, owner); err != nil {
		return ErrDenied
	}
	return nil
}

// A device cut affects only sessions on that device. Other cuts retire
// matching grants atomically, then cancel and reconcile outside SQLite.
func (b *Broker) Cut(ctx context.Context, actor string, c Cut) (int, error) {
	if !valid(actor, c.Target) {
		return 0, ErrDenied
	}
	switch c.Reason {
	case "requested", "security_incident", "retired", "lost_device":
	default:
		return 0, ErrDenied
	}
	var grants, pending []string
	err := b.safetyWrite(ctx, func(tx *sqlx.Tx) error {
		switch c.Scope {
		case "grant":
			grants = []string{c.Target}
		case "consumer", "credential":
			field := "consumer"
			if c.Scope == "credential" {
				field = "credential"
			}
			if tx.SelectContext(ctx, &grants, "SELECT id FROM access_grants WHERE granted_by=? AND "+field+"=?", actor, c.Target) != nil {
				return ErrUnavailable
			}
			if len(grants) == 0 {
				return ErrDenied
			}
			if field == "consumer" {
				field = "agent"
			}
			if _, e := tx.ExecContext(ctx, "UPDATE access_requests SET state='expired' WHERE owner=? AND "+field+"=? AND state='pending'", actor, c.Target); e != nil {
				return ErrUnavailable
			}
		case "device":
			const sessions = "SELECT session FROM access_device_sessions WHERE device=? AND owner=?"
			res, e := tx.ExecContext(ctx, "UPDATE access_bindings SET enabled=0 WHERE session IN ("+sessions+") AND EXISTS(SELECT 1 FROM access_principals WHERE id=? AND kind='owner' AND enabled=1)", c.Target, actor, actor)
			if e != nil {
				return ErrUnavailable
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return ErrDenied
			}
			for _, q := range []string{
				"UPDATE access_requests SET state='expired' WHERE state='pending' AND session IN (" + sessions + ")",
				"UPDATE access_uses SET state='stopping' WHERE state IN ('queued','running') AND session IN (" + sessions + ")",
				"UPDATE access_recycles SET recall=1 WHERE use_id IN (SELECT id FROM access_uses WHERE session IN (" + sessions + "))",
			} {
				if _, e = tx.ExecContext(ctx, q, c.Target, actor); e != nil {
					return ErrUnavailable
				}
			}
			if _, e := tx.ExecContext(ctx, "UPDATE access_recycles SET recall=1 WHERE device=? AND grant_id IN (SELECT id FROM access_grants WHERE granted_by=?)", c.Target, actor); e != nil {
				return ErrUnavailable
			}
			if tx.SelectContext(ctx, &grants, "SELECT DISTINCT grant_id FROM access_uses WHERE session IN ("+sessions+") UNION SELECT grant_id FROM access_recycles WHERE device=? AND grant_id IN (SELECT id FROM access_grants WHERE granted_by=?)", c.Target, actor, c.Target, actor) != nil {
				return ErrUnavailable
			}
		default:
			return ErrDenied
		}
		if c.Scope != "grant" {
			if e := b.recordCut(ctx, tx, actor, actor, c); e != nil {
				return e
			}
		}
		for _, id := range grants {
			if c.Scope != "device" {
				if e := b.revokeGrant(ctx, tx, actor, id, c.Reason); e != nil {
					return e
				}
			}
			var ids []string
			if tx.SelectContext(ctx, &ids, "SELECT id FROM access_uses WHERE grant_id=? AND state='stopping'", id) != nil {
				return ErrUnavailable
			}
			pending = append(pending, ids...)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, id := range pending {
		if cancel, ok := b.active.Load(id); ok {
			cancel.(context.CancelFunc)()
		}
	}
	n := 0
	var warnings []error
	for _, id := range grants {
		count, e := b.recycle(ctx, id)
		if e != nil {
			warnings = append(warnings, e)
		}
		n += count
	}
	return n, errors.Join(warnings...)
}

// A session is never usable before the authenticated adapter binds its
// device. An owner-scoped cut takes precedence even on restored databases.
const deviceBindings = `(SELECT b.*,d.owner AS device_owner FROM access_bindings b
 JOIN access_device_sessions d ON d.session=b.session
 JOIN access_principals p ON p.id=d.device AND p.kind='device' AND p.enabled=1
 WHERE NOT EXISTS(SELECT 1 FROM access_cuts c WHERE c.scope='device' AND c.owner=d.owner AND c.target=d.device))`
