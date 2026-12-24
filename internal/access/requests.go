package access

import (
	"context"
	"database/sql"
	"errors"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

type Request struct {
	Scope
	Credential, Delivery string
}

type Decision struct{ ID, State string }

// Request coalesces the same intent across eligible sessions. The owner
// sees the verified origin, never a display label supplied by an agent.
func (b *Broker) Request(ctx context.Context, i Identity, r Request) (Decision, error) {
	var out Decision
	if !i.valid() || !r.Scope.valid() || !valid(r.Credential) || (r.Delivery != "mediated" && r.Delivery != "isolated") {
		return out, ErrDenied
	}
	var refused bool
	err := b.write(ctx, func(tx *sqlx.Tx) error {
		g := Grant{ID: uuid.NewString(), Scope: r.Scope, Consumer: i.Agent, Client: i.Client, Credential: r.Credential, Delivery: r.Delivery}
		a, err := resolve(ctx, tx, g)
		if err != nil && !errors.Is(err, ErrDenied) {
			return err
		}
		var bound int
		if e := tx.GetContext(ctx, &bound, `SELECT count(*) FROM `+deviceBindings+` b JOIN access_principals s ON s.id=b.session AND s.kind='session' AND s.enabled=1 WHERE b.agent=? AND b.client=? AND b.session=? AND b.project=? AND b.enabled=1 AND b.device_owner=?`, i.Agent, i.Client, i.Session, r.Project, a.Owner); e != nil {
			return ErrUnavailable
		}
		if err != nil || bound != 1 {
			refused = true
			return b.audit(ctx, tx, "request_denied", i, authorization{Grant: Grant{Scope: r.Scope}}, "")
		}
		args := []any{i.Agent, i.Client, r.Project, r.Service, r.Operation, r.Purpose, r.Credential, r.Delivery}
		const where = `client=? AND project=? AND service=? AND operation=? AND purpose=? AND credential=? AND delivery=?`
		err = tx.QueryRowContext(ctx, "SELECT id FROM access_grants WHERE revoked_at IS NULL AND consumer=? AND "+where, args...).Scan(&out.ID)
		if err == nil {
			out.State = "approved"
			_, err = b.authorize(ctx, tx, i, out.ID, r.Scope)
			if errors.Is(err, ErrRenew) {
				return nil
			}
			return err
		}
		if err != sql.ErrNoRows {
			return ErrUnavailable
		}
		err = tx.QueryRowContext(ctx, "SELECT id,state FROM access_requests WHERE agent=? AND "+where+" AND state IN ('pending','declined')", args...).Scan(&out.ID, &out.State)
		if err == nil {
			return nil
		}
		if err != sql.ErrNoRows {
			return ErrUnavailable
		}
		out = Decision{g.ID, "pending"}
		_, err = tx.ExecContext(ctx, `INSERT INTO access_requests(id,agent,client,session,project,service,operation,purpose,credential,delivery,owner,state,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,'pending',?)`, g.ID, i.Agent, i.Client, i.Session, g.Project, g.Service, g.Operation, g.Purpose, g.Credential, g.Delivery, a.Owner, b.now().Unix())
		if err != nil {
			return ErrUnavailable
		}
		return b.audit(ctx, tx, "requested", i, a, "")
	})
	if refused && err == nil {
		return Decision{}, ErrDenied
	}
	if err != nil {
		return Decision{}, err
	}
	return out, nil
}

func (b *Broker) Decide(ctx context.Context, owner, id string, approve bool) error {
	return b.write(ctx, func(tx *sqlx.Tx) error {
		g := Grant{ID: id}
		err := tx.QueryRowContext(ctx, `SELECT agent,client,project,service,operation,purpose,credential,delivery FROM access_requests WHERE id=? AND owner=? AND (state='pending' OR (state='declined' AND ?=1))`, id, owner, approve).Scan(&g.Consumer, &g.Client, &g.Project, &g.Service, &g.Operation, &g.Purpose, &g.Credential, &g.Delivery)
		if err != nil {
			return ErrDenied
		}
		state := "declined"
		if approve {
			if err = b.grant(ctx, tx, owner, g); err != nil {
				return err
			}
			state = "approved"
		} else if err = b.audit(ctx, tx, state, Identity{Agent: owner}, authorization{Grant: g}, ""); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE access_requests SET state=? WHERE id=?", state, id)
		return err
	})
}

// Incident is a separate send-only capability. It cannot discover targets
// or request work and cannot carry descriptions or caller-supplied URLs.
func (b *Broker) Incident(ctx context.Context, reporter, category string) error {
	if category != "browser_unavailable" && category != "login_required" {
		return ErrDenied
	}
	result, err := b.db.ExecContext(ctx, `INSERT INTO access_incidents(id,reporter,category,at)
 SELECT ?,id,?,? FROM access_principals WHERE id=? AND enabled=1 AND kind='agent'`, uuid.NewString(), category, b.now().Unix(), reporter)
	if err != nil {
		return ErrUnavailable
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return ErrDenied
	}
	return nil
}
