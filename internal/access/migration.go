package access

import (
	"context"
	"database/sql"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// ImportPlan refers to one synthetic source and a single inventoried
// consumer. It carries no inline material, filesystem path or executable.
type ImportPlan struct{ Ref, Kind, Credential, Service string }
type ImportReceipt struct{ ID, State string }

// ImportDriver is a trusted fixture boundary. Stage must insert at most
// once for the given handle. Consume must deduplicate by receipt, including
// when the previous acknowledgement was lost. Neither deletes the source.
type ImportDriver interface {
	Stage(context.Context, ImportPlan, string, WritableVault) error
	Verify(context.Context, ImportPlan, string, Vault) error
	Consume(context.Context, ImportPlan, string, string, Vault) (DeliveryProof, error)
}

func (p ImportPlan) valid() bool {
	switch p.Kind {
	case "ssh", "ai", "mcp", "profile", "dev-env", "test-login", "oauth", "apk-signing":
		return valid(p.Ref, p.Credential, p.Service)
	}
	return false
}

type migrationItem struct {
	ImportReceipt
	handle  string
	version int64
	project int64
}

func (b *Broker) importState(ctx context.Context, tx *sqlx.Tx, owner string, p ImportPlan) (migrationItem, error) {
	var item migrationItem
	var current int64
	err := tx.QueryRowContext(ctx, `SELECT s.project,v.version FROM access_credentials c
 JOIN access_principals u ON u.id=c.owner AND u.kind='owner' AND u.enabled=1
 JOIN access_versions v ON v.credential=c.id AND v.active=1
 JOIN access_services s ON s.account=c.account
 JOIN access_accounts a ON a.id=c.account JOIN access_targets t ON t.id=a.target AND t.enabled=1
 JOIN access_hosts h ON h.id=t.host AND h.owner=c.owner AND h.environment='dev'
 WHERE c.id=? AND c.provider=? AND c.enabled=1 AND u.id=? AND s.id=? AND NOT EXISTS(
 SELECT 1 FROM access_grants g WHERE g.credential=c.id AND g.service<>s.id AND g.revoked_at IS NULL) ORDER BY v.version DESC LIMIT 1`, p.Credential, p.Kind, owner, p.Service).Scan(&item.project, &current)
	if err != nil {
		return item, ErrDenied
	}
	var kind, credential, service string
	err = tx.QueryRowContext(ctx, "SELECT kind,credential,service,version,handle,receipt,state FROM access_migration_items WHERE source_ref=?", p.Ref).Scan(&kind, &credential, &service, &item.version, &item.handle, &item.ID, &item.State)
	if err == sql.ErrNoRows {
		item.handle, item.ID, item.State, item.version = uuid.NewString(), uuid.NewString(), "planned", current+1
		_, err = tx.ExecContext(ctx, `INSERT INTO access_migration_items(source_ref,kind,credential,service,version,handle,receipt,state,updated_at) VALUES(?,?,?,?,?,?,?,?,?)`, p.Ref, p.Kind, p.Credential, p.Service, item.version, item.handle, item.ID, item.State, b.now().Unix())
		if err != nil {
			return item, ErrConflict
		}
		return item, nil
	}
	if err != nil {
		return item, ErrUnavailable
	}
	if kind != p.Kind || credential != p.Credential || service != p.Service || (item.State != "active" && item.version != current+1) {
		return item, ErrConflict
	}
	return item, nil
}

// ImportRollback must confirm removal even if an acknowledgement was
// lost after consumption. A possibly live recipient cannot be abandoned
// on the strength of a changed version alone.
type ImportRollback interface {
	DiscardImport(context.Context, ImportPlan, string) error
}

func (b *Broker) abandonStale(ctx context.Context, owner string, p ImportPlan, item migrationItem, d ImportDriver, v WritableVault) error {
	var stale int
	if b.db.Reader().GetContext(ctx, &stale, `SELECT count(DISTINCT m.receipt) FROM access_migration_items m JOIN access_versions v ON v.credential=m.credential AND v.active=1
 JOIN access_credentials c ON c.id=m.credential JOIN access_principals o ON o.id=c.owner AND o.enabled=1 AND o.kind='owner'
 WHERE m.receipt=? AND m.source_ref=? AND m.credential=? AND m.service=? AND m.kind=? AND m.version<=v.version AND m.state<>'active' AND c.owner=?`, item.ID, p.Ref, p.Credential, p.Service, p.Kind, owner) != nil || stale != 1 {
		return ErrConflict
	}
	if item.State == "verified" || item.State == "consumed" {
		r, ok := d.(ImportRollback)
		if !ok || r.DiscardImport(ctx, p, item.ID) != nil {
			return ErrConflict
		}
	}
	// A failed transaction leaves the stale row for a safe, idempotent retry.
	v.Forget(item.handle)
	return b.write(ctx, func(tx *sqlx.Tx) error {
		res, e := tx.ExecContext(ctx, "DELETE FROM access_migration_items WHERE receipt=? AND state=? AND state<>'active'", item.ID, item.State)
		if e != nil {
			return ErrUnavailable
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrConflict
		}
		return b.audit(ctx, tx, "import_abandoned", Identity{Agent: owner}, authorization{Grant: Grant{Credential: p.Credential, Scope: Scope{Project: item.project, Service: p.Service, Operation: "import", Purpose: p.Kind}}, Version: item.version}, item.ID)
	})
}

// Rehearse advances a recoverable import. Provider operations run outside
// the write transaction. Only a proven consumption can move the active ref.
func (b *Broker) Rehearse(ctx context.Context, owner string, p ImportPlan, d ImportDriver) (ImportReceipt, error) {
	v, ok := b.vault.(WritableVault)
	if !ok || d == nil || !p.valid() {
		return ImportReceipt{}, ErrDenied
	}
	b.importMu.Lock()
	defer b.importMu.Unlock()
	var item migrationItem
	plan := func(tx *sqlx.Tx) error {
		var e error
		item, e = b.importState(ctx, tx, owner, p)
		return e
	}
	err := b.write(ctx, plan)
	if err == ErrConflict && item.ID != "" {
		if err = b.abandonStale(ctx, owner, p, item, d, v); err == nil {
			err = b.write(ctx, plan)
		}
	}
	if err != nil {
		return ImportReceipt{}, err
	}
	for item.State != "active" {
		var next string
		switch item.State {
		case "planned":
			if d.Stage(ctx, p, item.handle, v) != nil {
				return item.ImportReceipt, ErrUnavailable
			}
			next = "staged"
		case "staged":
			if d.Verify(ctx, p, item.handle, v) != nil {
				return item.ImportReceipt, ErrDenied
			}
			next = "verified"
		case "verified":
			proof, e := d.Consume(ctx, p, item.handle, item.ID, v)
			if e != nil || !proof.Received || !proof.Consumed {
				return item.ImportReceipt, ErrUnavailable
			}
			next = "consumed"
		case "consumed":
			release, e := b.prepareCutover(ctx, item.project, p.Kind, p.Ref)
			if e != nil {
				return item.ImportReceipt, e
			}
			defer release()
			next = "active"
		default:
			return item.ImportReceipt, ErrConflict
		}
		err = b.write(ctx, func(tx *sqlx.Tx) error {
			current, e := b.importState(ctx, tx, owner, p)
			if e != nil {
				return e
			}
			if current != item {
				return ErrConflict
			}
			if next == "active" {
				if cleanLegacy(ctx, tx, item.project, p.Kind, p.Ref) != nil {
					return ErrDenied
				}
				if _, e = tx.ExecContext(ctx, "UPDATE access_versions SET active=0 WHERE credential=? AND active=1", p.Credential); e != nil {
					return ErrUnavailable
				}
				if _, e = tx.ExecContext(ctx, "INSERT INTO access_versions(credential,version,handle,active) VALUES(?,?,?,1)", p.Credential, item.version, item.handle); e != nil {
					return ErrUnavailable
				}
				if p.Kind == "profile" || p.Kind == "mcp" {
					if _, e = tx.ExecContext(ctx, "INSERT OR IGNORE INTO access_managed_sources(project,kind,name) VALUES(?,?,?)", item.project, p.Kind, p.Ref); e != nil {
						return ErrUnavailable
					}
				}
			}
			if _, e = tx.ExecContext(ctx, "UPDATE access_migration_items SET state=?,updated_at=? WHERE receipt=?", next, b.now().Unix(), item.ID); e != nil {
				return ErrUnavailable
			}
			a := authorization{Grant: Grant{Credential: p.Credential, Scope: Scope{Project: item.project, Service: p.Service, Operation: "import", Purpose: p.Kind}}, Version: item.version}
			return b.audit(ctx, tx, "import_"+next, Identity{Agent: owner}, a, "")
		})
		if err != nil {
			return item.ImportReceipt, err
		}
		item.State = next
	}
	return item.ImportReceipt, nil
}
