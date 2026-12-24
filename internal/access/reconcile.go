package access

import (
	"context"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"openpoet/internal/database"
)

// RecoveryState comes from the current independent control plane, never
// from the snapshot being restored. Its absence must block restoration.
type RecoveryState interface {
	Current(context.Context) (RecoveryManifest, error)
}
type CursorGap struct{ Low, High int64 }
type CutState struct {
	Scope, Target, Reason, Owner, Actor string
	At                                  int64
}
type RecoveryManifest struct {
	Cuts          []CutState
	IncludesCuts  bool
	HighWater     int64
	Gaps          []CursorGap
	Intents       []string
	Grants        map[string]GrantState
	ActiveHandles map[string]string
}
type GrantState struct {
	Revision          int64
	RevokedBy, Reason string
	RevokedAt         int64
}

// Manifest is a simulator for an independent recovery authority. It
// exports only control state and opaque version references.
func (b *Broker) Manifest(ctx context.Context) (RecoveryManifest, error) {
	m := RecoveryManifest{IncludesCuts: true, Grants: map[string]GrantState{}}
	err := b.write(ctx, func(tx *sqlx.Tx) error {
		if tx.GetContext(ctx, &m.HighWater, "SELECT max(watermark,coalesce((SELECT max(seq) FROM access_events),0)) FROM access_retention_checkpoints WHERE id=1") != nil ||
			tx.SelectContext(ctx, &m.Cuts, "SELECT scope,target,reason,owner,actor,at FROM access_cuts") != nil || tx.SelectContext(ctx, &m.Intents, "SELECT digest FROM access_intents UNION ALL SELECT '/'||lower(hex(digest)) FROM access_replay_fences") != nil ||
			tx.SelectContext(ctx, &m.Gaps, "SELECT low,high FROM access_cursor_gaps") != nil {
			return ErrUnavailable
		}
		var grants []struct {
			ID, Actor, Reason string
			Revision, At      int64
		}
		if tx.SelectContext(ctx, &grants, `SELECT id,revision,coalesce(revoked_by,'') actor,coalesce(reason,'') reason,coalesce(revoked_at,0) at FROM access_grants UNION ALL SELECT id,revision,coalesce(revoked_by,''),reason,revoked_at FROM access_grant_archive`) != nil {
			return ErrUnavailable
		}
		for _, g := range grants {
			m.Grants[g.ID] = GrantState{g.Revision, g.Actor, g.Reason, g.At}
		}
		var err error
		m.ActiveHandles, err = activeHandles(ctx, tx)
		return err
	})
	return m, err
}

func activeHandles(ctx context.Context, tx *sqlx.Tx) (map[string]string, error) {
	handles := map[string]string{}
	var versions []struct {
		Credential, Handle string
		Version            string
	}
	if tx.SelectContext(ctx, &versions, `SELECT v.credential,v.handle,v.version FROM access_versions v JOIN access_credentials c ON c.id=v.credential WHERE v.active=1 AND c.enabled=1 ORDER BY v.version DESC`) != nil {
		return nil, ErrUnavailable
	}
	for _, v := range versions {
		key := v.Credential
		if _, latest := handles[key]; latest {
			key += "/" + v.Version
		}
		handles[key] = v.Handle
	}
	return handles, nil
}

// Restore is called offline before serving requests. Unknown grants and
// outdated material are never trusted. Interrupted effects are not replayed.
func Restore(ctx context.Context, db *database.DB, v Vault, now func() time.Time, c Connectors, authority RecoveryState) (*Broker, error) {
	if authority == nil {
		return nil, ErrDenied
	}
	m, e := authority.Current(ctx)
	if e != nil || !m.IncludesCuts || m.Grants == nil || m.ActiveHandles == nil {
		return nil, ErrUnavailable
	}
	b := newBroker(db, v, now)
	b.guard, b.executor, b.receiver, b.refresh = c.Guard, c.Executor, c.Receiver, c.Refresh
	local, e := b.Manifest(ctx)
	if e != nil {
		return nil, e
	}
	e = b.write(ctx, func(tx *sqlx.Tx) error {
		if local.HighWater < m.HighWater {
			m.Gaps = append(m.Gaps, CursorGap{local.HighWater, m.HighWater})
		}
		for _, gap := range m.Gaps {
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO access_cursor_gaps VALUES(?,?)", gap.Low, gap.High); err != nil {
				return ErrUnavailable
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE access_retention_checkpoints SET watermark=max(watermark,?) WHERE id=1", m.HighWater); err != nil {
			return ErrUnavailable
		}
		for _, c := range m.Cuts {
			var known bool
			if tx.GetContext(ctx, &known, "SELECT EXISTS(SELECT 1 FROM access_cuts WHERE scope=? AND owner=? AND target=? AND actor=? AND reason=? AND at=?)", c.Scope, c.Owner, c.Target, c.Actor, c.Reason, c.At) != nil {
				return ErrUnavailable
			}
			if !known {
				if err := b.recordCut(ctx, tx, c.Actor, c.Owner, Cut{c.Scope, c.Target, c.Reason}); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, "UPDATE access_cuts SET at=? WHERE seq=(SELECT max(seq) FROM access_cuts)", c.At); err != nil {
					return ErrUnavailable
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE access_recycles SET recall=1 WHERE EXISTS(SELECT 1 FROM access_cuts c JOIN access_grants g ON c.owner=g.granted_by WHERE c.scope='device' AND c.target=access_recycles.device AND g.id=access_recycles.grant_id) OR use_id IN (SELECT u.id FROM access_uses u JOIN access_device_sessions d USING(session) JOIN access_cuts c ON c.scope='device' AND c.owner=d.owner AND c.target=d.device)`); err != nil {
			return ErrUnavailable
		}
		for _, digest := range m.Intents {
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO access_intents VALUES(?)", digest); err != nil {
				return ErrUnavailable
			}
		}
		for id, g := range local.Grants {
			if g.RevokedAt != 0 {
				continue
			}
			latest, ok := m.Grants[id]
			if !ok || latest.Revision < g.Revision {
				return ErrDenied
			}
			if latest.RevokedAt == 0 {
				if latest.Revision != g.Revision {
					return ErrDenied
				}
				continue
			}
			if latest.RevokedBy == "" || latest.Revision <= g.Revision {
				return ErrDenied
			}
			if _, err := tx.ExecContext(ctx, "UPDATE access_grants SET revoked_by=?,revoked_at=?,reason=?,revision=? WHERE id=?", latest.RevokedBy, latest.RevokedAt, latest.Reason, latest.Revision, id); err != nil {
				return ErrUnavailable
			}
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO access_revocations(grant_id,actor,reason,at,owner) SELECT id,revoked_by,reason,revoked_at,granted_by FROM access_grants WHERE id=?", id); err != nil {
				return ErrUnavailable
			}
			if _, err := tx.ExecContext(ctx, "UPDATE access_requests SET state='revoked' WHERE id=?", id); err != nil {
				return ErrUnavailable
			}
		}
		// Recompute after replay. Revocation can retire the newest issuance
		// and promote another recipient to the unsuffixed manifest key.
		remaining, err := activeHandles(ctx, tx)
		if err != nil {
			return err
		}
		for id, handle := range remaining {
			if m.ActiveHandles[id] != handle {
				id, _, _ = strings.Cut(id, "/")
				if _, err := tx.ExecContext(ctx, "UPDATE access_credentials SET enabled=0 WHERE id=?", id); err != nil {
					return ErrUnavailable
				}
			}
		}
		// A backup can predate a decision or a disconnected session.
		for _, q := range []string{
			"UPDATE access_requests SET state='expired' WHERE state='pending'",
			"UPDATE access_bindings SET enabled=0",
			"UPDATE access_renewals SET state='discarded' WHERE state='running'",
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return ErrUnavailable
			}
		}
		return nil
	})
	if e != nil {
		return nil, e
	}
	if e = b.recoverInterrupted(ctx); e != nil {
		return nil, e
	}
	if e = b.Prune(ctx); e != nil {
		return nil, e
	}
	return b, nil
}

// A broker is the exclusive dispatcher for its database. Reopening a
// database is distinct from restoring a backup: live bindings survive.
func (b *Broker) recoverInterrupted(ctx context.Context) error {
	// This broker is the exclusive dispatcher. With no previous executor
	// alive, quarantine must still settle an interrupted use for recall.
	var quarantine bool
	err := b.safetyWrite(ctx, func(tx *sqlx.Tx) error {
		if tx.GetContext(ctx, &quarantine, "SELECT EXISTS(SELECT 1 FROM access_audit_fault)") != nil {
			return ErrUnavailable
		}
		quarantine = quarantine || database.VerifyAccessEvents(ctx, tx) != nil
		if quarantine {
			if _, e := tx.ExecContext(ctx, "UPDATE access_uses SET state='indeterminate' WHERE state IN ('queued','running','stopping')"); e != nil {
				return ErrUnavailable
			}
			_, e := tx.ExecContext(ctx, `INSERT OR IGNORE INTO access_receipts(use_id,finished_at,result) SELECT id,?,'' FROM access_uses WHERE state='indeterminate'`, b.now().Unix())
			return e
		}
		// Backfill legacy request keys before any retention pass.
		var legacy []struct{ Client, Actor, Operation, Request string }
		if tx.SelectContext(ctx, &legacy, `SELECT u.client,u.actor,g.operation,u.request_id request FROM access_uses u JOIN access_grants g ON g.id=u.grant_id WHERE substr(u.request_id,1,1)<>'/'`) != nil {
			return ErrUnavailable
		}
		for _, r := range legacy {
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO access_intents VALUES(?)", intentKey(r.Client, r.Actor, r.Operation, r.Request)); err != nil {
				return ErrUnavailable
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO access_events(seq,at,kind,actor,client,session,project,service,host,target,account,operation,purpose,grant_id,revision,credential,version,use_id)
 SELECT (SELECT max(watermark,coalesce((SELECT max(seq) FROM access_events),0)) FROM access_retention_checkpoints WHERE id=1) + row_number() OVER(ORDER BY u.id),
 ?, 'indeterminate',u.actor,u.client,u.session,g.project,g.service,t.host,t.id,a.id,g.operation,g.purpose,g.id,u.revision,g.credential,u.version,u.id
 FROM access_uses u JOIN access_grants g ON g.id=u.grant_id JOIN access_services s ON s.id=g.service
 JOIN access_accounts a ON s.account=a.id JOIN access_targets t ON t.id=a.target
 WHERE u.state IN ('queued','running','stopping')`, b.now().Unix()); err != nil {
			return ErrUnavailable
		}

		if _, err := tx.ExecContext(ctx, "UPDATE access_uses SET state='indeterminate' WHERE state IN ('queued','running','stopping')"); err != nil {
			return ErrUnavailable
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO access_receipts(use_id,finished_at,result) SELECT id,?,''
 FROM access_uses WHERE state='indeterminate'`, b.now().Unix()); err != nil {
			return ErrUnavailable
		}
		return nil
	})
	if quarantine {
		return ErrUnavailable
	}
	return err
}
