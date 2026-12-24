package access

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"openpoet/internal/database"
)

// Executor implementations are supplied at composition time. Results are
// typed and bounded, never unfiltered stdout, provider errors or payloads.
type Executor interface {
	Probe(context.Context, Destination, []byte) (string, error)
}

type Receipt struct{ ID, State, Result string }
type Use struct {
	Scope
	GrantID, RequestID string
}

// Stable client and agent IDs identify the issuer and subject across sessions.
// The digest has no timestamp, session ID, result or pointer to a grant.
func intentKey(client, agent, operation, request string) string {
	return fmt.Sprintf("/%x", sha256.Sum256([]byte(client+"\x00"+agent+"\x00"+operation+"\x00"+request)))
}

func insertIntent(ctx context.Context, tx *sqlx.Tx, key string) (sql.Result, error) {
	digest, err := database.AccessIntentDigest(key)
	if err != nil {
		return nil, err
	}
	return tx.ExecContext(ctx, "INSERT OR IGNORE INTO access_intents VALUES(?)", digest)
}

func (b *Broker) Use(ctx context.Context, i Identity, u Use) (Receipt, error) {
	return b.use(ctx, i, u, true)
}
func (b *Broker) use(ctx context.Context, i Identity, u Use, mayRenew bool) (Receipt, error) {
	if !i.valid() || !u.Scope.valid() || !valid(u.GrantID, u.RequestID) {
		return Receipt{}, ErrDenied
	}
	var a authorization
	var out Receipt
	var decision error
	var fresh bool
	err := b.write(ctx, func(tx *sqlx.Tx) error {
		a, decision = b.authorize(ctx, tx, i, u.GrantID, u.Scope)
		if decision != nil {
			return b.audit(ctx, tx, "denied", i, a, "")
		}
		key := intentKey(i.Client, i.Agent, u.Operation, u.RequestID)
		var prev string
		err := tx.QueryRowContext(ctx, `SELECT u.id,u.grant_id,u.state,coalesce(r.result,'') FROM access_uses u LEFT JOIN access_receipts r ON r.use_id=u.id
 JOIN access_grants g ON g.id=u.grant_id WHERE u.actor=? AND u.client=? AND g.operation=? AND u.request_id IN (?,?) ORDER BY u.rowid LIMIT 1`, i.Agent, i.Client, u.Operation, key, u.RequestID).Scan(&out.ID, &prev, &out.State, &out.Result)
		if err == nil {
			if prev != u.GrantID {
				return ErrConflict
			}
			return nil
		}
		if err != sql.ErrNoRows {
			return ErrUnavailable
		}
		res, err := insertIntent(ctx, tx, key)
		if err != nil {
			return ErrUnavailable
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrConflict
		}
		fresh = true
		out = Receipt{ID: uuid.NewString(), State: "queued"}
		_, err = tx.ExecContext(ctx, `INSERT INTO access_uses(id,grant_id,actor,client,session,request_id,version,revision,started_at,state) VALUES(?,?,?,?,?,?,?,?,?,?)`, out.ID, a.ID, i.Agent, i.Client, i.Session, key, a.Version, a.Revision, b.now().Unix(), out.State)
		if err != nil {
			return ErrUnavailable
		}
		return b.audit(ctx, tx, "reserved", i, a, out.ID)
	})
	if err != nil {
		return Receipt{}, err
	}
	if decision == ErrRenew && mayRenew {
		if err := b.renew(ctx, i, u); err != nil {
			return Receipt{}, err
		}
		return b.use(ctx, i, u, false)
	}
	if !fresh {
		return out, decision
	}
	return b.run(ctx, i, a, out.ID)
}

func (b *Broker) run(ctx context.Context, i Identity, a authorization, id string) (Receipt, error) {
	op, cancel := context.WithTimeout(ctx, time.Minute)
	b.active.Store(id, cancel)
	defer b.active.Delete(id)
	defer cancel()
	err := b.write(op, func(tx *sqlx.Tx) error {
		current, e := b.authorize(op, tx, i, a.ID, a.Scope)
		if e != nil {
			return e
		}
		if a != current {
			return ErrDenied
		}
		res, e := tx.ExecContext(op, "UPDATE access_uses SET state='running' WHERE id=? AND state='queued' AND started_at>?", id, b.now().Add(-time.Minute).Unix())
		if e != nil {
			return ErrUnavailable
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrDenied
		}
		return b.audit(op, tx, "started", i, a, id)
	})
	out := Receipt{ID: id, State: "failed"}
	if err == nil {
		go b.watch(op, cancel, i, a)
		err = b.execute(op, i, a, &out)
	}
	if err != nil && out.State != "indeterminate" {
		out.Result = ""
		out.State = "failed"
	}
	cancel()
	recycle := false
	// A lost client must not prevent recording the outcome.
	finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	if e := b.safetyWrite(finish, func(tx *sqlx.Tx) error {
		var state string
		if e := tx.GetContext(finish, &state, "SELECT state FROM access_uses WHERE id=?", id); e != nil {
			return ErrUnavailable
		}
		if a.Delivery == "isolated" && (out.State == "delivered" || out.State == "completed") {
			if _, e := tx.ExecContext(finish, "INSERT INTO access_deliveries(use_id,version,received,consumed) VALUES(?,?,1,?)", id, a.Version, out.State == "completed"); e != nil {
				return ErrUnavailable
			}
		}
		if state == "stopping" {
			recycle = a.Delivery == "isolated"
			if out.State != "delivered" && out.State != "completed" && out.State != "indeterminate" {
				out.State = "stopped"
			}
			if !recycle && out.State == "completed" {
				out.State = "stopped"
			}
			out.Result = ""
			err = ErrDenied
		}
		if _, e := tx.ExecContext(finish, "UPDATE access_uses SET state=? WHERE id=?", out.State, id); e != nil {
			return ErrUnavailable
		}
		if _, e := tx.ExecContext(finish, "INSERT INTO access_receipts(use_id,finished_at,result) VALUES(?,?,?)", id, b.now().Unix(), out.Result); e != nil {
			return ErrUnavailable
		}
		return b.audit(finish, tx, out.State, i, a, id)
	}); e != nil {
		return Receipt{ID: id, State: "indeterminate"}, ErrUnavailable
	}
	if recycle {
		_, _ = b.recycle(finish, a.ID)
	}
	return out, err
}

func (b *Broker) watch(ctx context.Context, cancel context.CancelFunc, i Identity, a authorization) {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if b.recheck(ctx, i, a) != nil {
				cancel()
				return
			}
		}
	}
}
func (b *Broker) recheck(ctx context.Context, i Identity, a authorization) error {
	return b.write(ctx, func(tx *sqlx.Tx) error {
		current, e := b.authorize(ctx, tx, i, a.ID, a.Scope)
		if e != nil || current != a || ctx.Err() != nil {
			return ErrDenied
		}
		return nil
	})
}
func (b *Broker) execute(ctx context.Context, i Identity, a authorization, out *Receipt) error {
	if a.Delivery == "isolated" {
		return b.deliver(ctx, i, a, out)
	}
	if a.Operation != "codex.version" || a.Delivery != "mediated" || b.executor == nil || b.vault == nil {
		return ErrDenied
	}
	err := b.vault.With(ctx, a.handle, func(key []byte) error {
		if e := b.recheck(ctx, i, a); e != nil {
			return e
		}
		version, e := b.executor.Probe(ctx, a.Destination, key)
		if e != nil || !versionPattern.MatchString(version) {
			return ErrUnavailable
		}
		out.Result = version
		out.State = "completed"
		return nil
	})
	if errors.Is(err, ErrDenied) {
		return ErrDenied
	}
	if err != nil || out.State != "completed" {
		return ErrUnavailable
	}
	return nil
}

// Revoke serializes with reservation. Active operations stay visibly pending
// until their executor has returned, even when the client has disconnected.
func (b *Broker) Revoke(ctx context.Context, actor, id string) (int, error) {
	return b.Cut(ctx, actor, Cut{"grant", id, "requested"})
}

func (b *Broker) revokeGrant(ctx context.Context, tx *sqlx.Tx, actor, id, code string) error {
	var a authorization
	a.ID = id
	var revoked sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT g.granted_by,g.client,g.project,g.service,g.operation,g.purpose,g.credential,g.revision,g.revoked_at
 FROM access_grants g JOIN access_principals p ON p.id=? AND p.enabled=1
 WHERE g.id=? AND ((p.id=g.granted_by AND p.kind='owner') OR (p.kind='operator' AND EXISTS(
 SELECT 1 FROM access_permissions WHERE principal=p.id AND service=g.service AND operation='emergency.revoke')))`, actor, id).Scan(&a.Owner, &a.Client, &a.Project, &a.Service, &a.Operation, &a.Purpose, &a.Credential, &a.Revision, &revoked)
	if err != nil {
		return ErrDenied
	}
	if !revoked.Valid {
		reason := "owner"
		if actor != a.Owner {
			reason = "emergency"
		}
		now := b.now().Unix()
		if _, err = tx.ExecContext(ctx, "UPDATE access_grants SET revoked_at=?,revoked_by=?,reason=?,revision=revision+1 WHERE id=?", now, actor, reason, id); err != nil {
			return ErrUnavailable
		}
		if _, err = tx.ExecContext(ctx, "UPDATE access_requests SET state='revoked' WHERE id=?", id); err != nil {
			return ErrUnavailable
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO access_revocations(grant_id,actor,reason,at,owner) VALUES(?,?,?,?,?)", id, actor, reason, now, a.Owner); err != nil {
			return ErrUnavailable
		}
		if _, err = tx.ExecContext(ctx, "UPDATE access_uses SET state='stopping' WHERE grant_id=? AND state IN ('queued','running')", id); err != nil {
			return ErrUnavailable
		}
		if err := b.recordCut(ctx, tx, actor, a.Owner, Cut{"grant", id, code}); err != nil {
			return err
		}
		a.Revision++
		if err = b.audit(ctx, tx, "revoked", Identity{Agent: actor, Client: a.Client}, a, ""); err != nil {
			return err
		}
	}
	return nil
}
