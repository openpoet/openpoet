package access

import (
	"context"
	"strings"

	"github.com/jmoiron/sqlx"
)

// Destination is an immutable verified association. A changed key, account
// or executable requires a new binding. An address is only a route.
type Destination struct {
	Host, Target, Address, Account, Login, Service, Executor, Revision, OS, Environment, Owner, Pin string
	Project                                                                                         int64
	Port                                                                                            int
}
type Principal struct{ ID, Kind, Issuer, Subject string }
type Credential struct {
	ID, Owner, Account, Provider, ExternalID, Handle string
	ExpiresAt                                        *int64
}
type Permission struct{ Principal, Service, Operation string }
type Binding struct {
	Identity
	Project int64
}

// Enrollment is a trusted import boundary, never an agent capability. Each
// batch either commits in full or makes no changes. It never creates grants.
type Enrollment struct {
	Principals   []Principal
	Destinations []Destination
	Permissions  []Permission
	Bindings     []Binding
	Credentials  []Credential
}

func (b *Broker) Enroll(ctx context.Context, e Enrollment) error {
	return b.write(ctx, func(tx *sqlx.Tx) error {
		for _, p := range e.Principals {
			if !valid(p.ID, p.Issuer, p.Subject) {
				return ErrDenied
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO access_principals(id,kind,issuer,subject) VALUES(?,?,?,?)", p.ID, p.Kind, p.Issuer, p.Subject); err != nil {
				return ErrConflict
			}
		}
		for _, d := range e.Destinations {
			if err := enrollTarget(ctx, tx, d); err != nil {
				return err
			}
		}
		for _, p := range e.Permissions {
			if !valid(p.Operation) {
				return ErrDenied
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO access_permissions(principal,service,operation) VALUES(?,?,?)", p.Principal, p.Service, p.Operation); err != nil {
				return ErrConflict
			}
		}
		for _, v := range e.Bindings {
			if !v.Identity.valid() || v.Project <= 0 {
				return ErrDenied
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO access_bindings(session,agent,client,project) VALUES(?,?,?,?)", v.Session, v.Agent, v.Client, v.Project); err != nil {
				return ErrConflict
			}
		}
		for _, c := range e.Credentials {
			if !valid(c.ID, c.Provider, c.ExternalID, c.Handle) {
				return ErrDenied
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO access_credentials(id,owner,account,provider,identity) VALUES(?,?,?,?,?)", c.ID, c.Owner, c.Account, c.Provider, c.ExternalID); err != nil {
				return ErrConflict
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO access_versions(credential,version,handle,expires_at,active) VALUES(?,1,?,?,1)", c.ID, c.Handle, c.ExpiresAt); err != nil {
				return ErrConflict
			}
		}
		return nil
	})
}

func enrollTarget(ctx context.Context, tx *sqlx.Tx, d Destination) error {
	if !valid(d.Host, d.Target, d.Address, d.Account, d.Login, d.Service, d.Executor, d.Revision, d.OS, d.Environment, d.Owner) || d.Project <= 0 || strings.TrimSpace(d.Pin) == "" || d.Port < 1 || d.Port > 65535 {
		return ErrDenied
	}
	// Import only routing metadata. Never SELECT * from the project.
	var matches int
	err := tx.GetContext(ctx, &matches, `SELECT count(*) FROM projects WHERE id=? AND type='remote'
 AND lower(ssh_host)=lower(?) AND coalesce(nullif(ssh_port,0),22)=? AND ssh_user=?`, d.Project, d.Address, d.Port, d.Login)
	if err != nil || matches != 1 {
		return ErrDenied
	}
	// Allow shared hosts/routes only when every previously verified field agrees.
	rows := []struct {
		table, fields string
		args          []any
	}{
		{"access_hosts", "id,owner,environment,os", []any{d.Host, d.Owner, d.Environment, d.OS}},
		{"access_targets", "id,host,verified_key", []any{d.Target, d.Host, d.Pin}},
		{"access_routes", "target,address,port", []any{d.Target, strings.ToLower(d.Address), d.Port}},
		{"access_accounts", "id,target,login", []any{d.Account, d.Target, d.Login}},
		{"access_services", "id,account,project,executor,revision", []any{d.Service, d.Account, d.Project, d.Executor, d.Revision}},
	}
	for _, r := range rows {
		cols := strings.Split(r.fields, ",")
		sql := "INSERT INTO " + r.table + "(" + r.fields + ") VALUES(" + strings.TrimSuffix(strings.Repeat("?,", len(cols)), ",") + ") ON CONFLICT DO NOTHING"
		if _, err := tx.ExecContext(ctx, sql, r.args...); err != nil {
			return ErrConflict
		}
		if err := tx.GetContext(ctx, &matches, "SELECT count(*) FROM "+r.table+" WHERE "+strings.Join(cols, "=? AND ")+"=?", r.args...); err != nil || matches != 1 {
			return ErrConflict
		}
	}
	return nil
}

func (b *Broker) Inventory(ctx context.Context, owner string) ([]Destination, error) {
	var list []Destination
	err := b.db.Reader().SelectContext(ctx, &list, `SELECT h.id host,t.id target,r.address,r.port,a.id account,a.login,s.id service,s.executor,s.revision,h.os,h.environment,h.owner,t.verified_key pin,s.project
 FROM access_services s JOIN access_accounts a ON a.id=s.account JOIN access_targets t ON t.id=a.target
 JOIN access_routes r ON r.target=t.id JOIN access_hosts h ON h.id=t.host
 JOIN access_principals p ON p.id=h.owner WHERE h.owner=? AND p.kind='owner' AND p.enabled=1 ORDER BY s.id,r.address,r.port`, owner)
	return list, err
}
