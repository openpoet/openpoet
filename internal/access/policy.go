package access

import (
	"context"
	"database/sql"
	"errors"
	"github.com/jmoiron/sqlx"
)

type authorization struct {
	Grant
	Destination       Destination
	Owner             string
	Revision, Version int64
	handle            string
	expires           sql.NullInt64
}

// The service pins the project, executor, target and account. Both the
// client and the agent must retain an explicit independent permission.
const scopeSQL = `SELECT h.owner,h.id,h.environment,h.os,t.id,t.verified_key,r.address,r.port,a.id,a.login,
 s.executor,s.revision,v.version,v.handle,v.expires_at
 FROM access_services s
 JOIN access_accounts a ON a.id=s.account
 JOIN access_targets t ON t.id=a.target AND t.enabled=1
 JOIN access_hosts h ON h.id=t.host
 JOIN access_routes r ON r.target=t.id
 JOIN projects p ON p.id=s.project AND p.type='remote' AND lower(p.ssh_host)=r.address
  AND coalesce(nullif(p.ssh_port,0),22)=r.port AND p.ssh_user=a.login
 JOIN access_credentials c ON c.account=a.id AND c.owner=h.owner AND c.enabled=1
 JOIN access_versions v ON v.credential=c.id AND v.version=(SELECT max(version) FROM access_versions WHERE credential=c.id)
 AND (v.active=1 OR EXISTS(SELECT 1 FROM access_recipients r WHERE r.credential=v.credential AND r.version=v.version))
 JOIN access_principals owner ON owner.id=h.owner AND owner.kind='owner' AND owner.enabled=1
 JOIN access_principals agent ON agent.id=? AND agent.kind='agent' AND agent.enabled=1
 JOIN access_principals client ON client.id=? AND client.kind='client' AND client.enabled=1
 JOIN access_permissions x ON x.principal=agent.id AND x.service=s.id AND x.operation=?
 JOIN access_permissions y ON y.principal=client.id AND y.service=s.id AND y.operation=x.operation
 WHERE s.project=? AND s.id=? AND c.id=? AND c.provider<>'apk-signing'
 AND NOT EXISTS(SELECT 1 FROM access_migration_items m WHERE m.credential=v.credential AND m.version=v.version AND m.service<>s.id)`

func resolve(ctx context.Context, tx *sqlx.Tx, g Grant) (authorization, error) {
	var a authorization
	if !valid(g.ID, g.Consumer, g.Client, g.Credential) || !g.Scope.valid() {
		return a, ErrDenied
	}
	if g.Delivery == "isolated" {
		var allowed int
		if err := tx.GetContext(ctx, &allowed, `SELECT count(*) FROM access_delivery_bindings b JOIN access_services s ON s.id=b.service AND s.revision=b.executor_revision WHERE b.service=? AND b.credential=? AND b.enabled=1`, g.Service, g.Credential); err != nil || allowed != 1 {
			return a, ErrDenied
		}
	}
	a.Grant = g
	d := &a.Destination
	d.Project, d.Service = g.Project, g.Service
	err := tx.QueryRowContext(ctx, scopeSQL, g.Consumer, g.Client, g.Operation, g.Project, g.Service, g.Credential).Scan(
		&a.Owner, &d.Host, &d.Environment, &d.OS, &d.Target, &d.Pin, &d.Address, &d.Port, &d.Account, &d.Login, &d.Executor, &d.Revision, &a.Version, &a.handle, &a.expires)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrDenied
	}
	if err != nil {
		return a, ErrUnavailable
	}
	d.Owner = a.Owner
	return a, nil
}

// Grant persists consent, not a reusable bearer. It never retrieves material.
func (b *Broker) Grant(ctx context.Context, owner string, g Grant) error {
	return b.write(ctx, func(tx *sqlx.Tx) error { return b.grant(ctx, tx, owner, g) })
}
func (b *Broker) grant(ctx context.Context, tx *sqlx.Tx, owner string, g Grant) error {
	a, err := resolve(ctx, tx, g)
	if err != nil {
		return err
	}
	if a.Owner != owner || owner == g.Consumer || (g.Delivery != "mediated" && g.Delivery != "isolated") {
		return ErrDenied
	}
	d := a.Destination
	if _, err = tx.ExecContext(ctx, `INSERT INTO access_grants
 (id,credential,granted_by,consumer,client,project,service,operation,purpose,executor,executor_revision,target_key,delivery,issued_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, g.ID, g.Credential, owner, g.Consumer, g.Client, g.Project, g.Service, g.Operation, g.Purpose, d.Executor, d.Revision, d.Pin, g.Delivery, b.now().Unix()); err != nil {
		return ErrConflict
	}
	a.Revision = 1
	return b.audit(ctx, tx, "granted", Identity{Agent: owner, Client: g.Client}, a, "")
}

func (b *Broker) authorize(ctx context.Context, tx *sqlx.Tx, i Identity, id string, s Scope) (authorization, error) {
	a := authorization{Grant: Grant{Scope: s, ID: id, Consumer: i.Agent, Client: i.Client}}
	if !i.valid() || !s.valid() || !valid(id) {
		return authorization{}, ErrDenied
	}
	var executor, revision, pin, owner string
	err := tx.QueryRowContext(ctx, `SELECT g.credential,g.delivery,g.revision,g.executor,g.executor_revision,g.target_key,g.granted_by
 FROM access_grants g JOIN `+deviceBindings+` b ON b.device_owner=g.granted_by AND b.agent=g.consumer AND b.client=g.client AND b.project=g.project AND b.enabled=1
 JOIN access_principals session ON session.id=b.session AND session.kind='session' AND session.enabled=1
 WHERE g.id=? AND g.revoked_at IS NULL AND g.consumer=? AND g.client=? AND b.session=? AND g.project=? AND g.service=? AND g.operation=? AND g.purpose=?`,
		id, i.Agent, i.Client, i.Session, s.Project, s.Service, s.Operation, s.Purpose).Scan(&a.Credential, &a.Delivery, &a.Revision, &executor, &revision, &pin, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrDenied
	}
	if err != nil {
		return a, ErrUnavailable
	}
	full, err := resolve(ctx, tx, a.Grant)
	if err != nil {
		return a, err
	}
	full.Revision = a.Revision
	d := full.Destination
	if executor != d.Executor || revision != d.Revision || d.Pin != pin || owner != full.Owner {
		return a, ErrDenied
	}
	// The latest generation remains the lease key even when retired.
	// Only active issuances can supply scoped material below.
	// An earlier issuance can still serve its own recipient and operation.
	scoped := full
	err = tx.QueryRowContext(ctx, `SELECT v.version,v.handle,v.expires_at FROM access_versions v
 JOIN access_recipients r USING(credential,version) JOIN access_version_scopes z USING(credential,version)
 WHERE v.credential=? AND v.active=1 AND r.consumer=? AND r.client=? AND r.delivery=? AND z.service=? AND z.operation=?
 ORDER BY v.version DESC LIMIT 1`, full.Credential, i.Agent, i.Client, full.Delivery, s.Service, s.Operation).Scan(&scoped.Version, &scoped.handle, &scoped.expires)
	if err == nil {
		if !scoped.expires.Valid || scoped.expires.Int64 <= b.now().Unix() {
			return full, ErrRenew
		}
		return scoped, nil
	}
	if err != sql.ErrNoRows {
		return a, ErrUnavailable
	}
	var derived bool
	if tx.GetContext(ctx, &derived, `SELECT EXISTS(SELECT 1 FROM access_renewals WHERE credential=? AND version=?-1 AND state='renewed')
 OR EXISTS(SELECT 1 FROM access_recipients WHERE credential=? AND version=?)`, full.Credential, full.Version, full.Credential, full.Version) != nil {
		return a, ErrUnavailable
	}
	if derived || full.expires.Valid && full.expires.Int64 <= b.now().Unix() {
		return full, ErrRenew
	}
	return full, nil
}

func (b *Broker) audit(ctx context.Context, tx *sqlx.Tx, kind string, i Identity, a authorization, use string) error {
	d := a.Destination
	_, err := tx.ExecContext(ctx, `INSERT INTO access_events(seq,at,kind,actor,client,session,project,service,host,target,account,operation,purpose,grant_id,revision,credential,version,use_id)
 VALUES((SELECT max(watermark,coalesce((SELECT max(seq) FROM access_events),0))+1 FROM access_retention_checkpoints WHERE id=1),?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, b.now().Unix(), kind, i.Agent, i.Client, i.Session, a.Project, a.Service, d.Host, d.Target, d.Account, a.Operation, a.Purpose, a.ID, a.Revision, a.Credential, a.Version, use)
	if err != nil {
		return ErrUnavailable
	}
	// With no authenticated session binding, use only the exact inventoried
	// service/project pair. Never trust a caller-supplied owner or grant ID.
	if kind == "denied" || kind == "preview_denied" || kind == "request_denied" {
		if _, err = tx.ExecContext(ctx, `UPDATE access_events SET owner_id=(
 SELECT h.owner FROM access_services s JOIN access_accounts a ON a.id=s.account JOIN access_targets t ON t.id=a.target
 JOIN access_hosts h ON h.id=t.host WHERE s.id=? AND s.project=?)
 WHERE seq=(SELECT max(seq) FROM access_events) AND owner_id IS NULL`, a.Service, a.Project); err != nil {
			return ErrUnavailable
		}
	}
	return nil
}

// Check evaluates current access for a preview. It never grants a capability
// to the caller. Execution must always recheck in its own write transaction.
func (b *Broker) Check(ctx context.Context, i Identity, id string, s Scope) error {
	if !i.valid() || !s.valid() || !valid(id) {
		return ErrDenied
	}
	var decision error
	err := b.write(ctx, func(tx *sqlx.Tx) error {
		a, e := b.authorize(ctx, tx, i, id, s)
		decision = e
		kind := "preview_allowed"
		if e != nil {
			kind = "preview_denied"
		}
		return b.audit(ctx, tx, kind, i, a, "")
	})
	if err != nil {
		return err
	}
	return decision
}
