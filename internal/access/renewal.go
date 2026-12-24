package access

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// A connector must verify the returned identity and effective permissions
// with its provider. It transfers ownership of the material to the broker.
type OperationScope struct{ Service, Operation string }
type RefreshSpec struct {
	Operations                     []OperationScope
	Provider, Identity, Permission string
	Scope                          Scope
}
type RefreshResult struct {
	Identity, Permission, Channel string
	ExpiresAt                     int64
	Material                      []byte
}
type Refresher interface {
	Refresh(context.Context, RefreshSpec) (RefreshResult, error)
}

var (
	ErrTransient    = errors.New("transient provider failure")
	ErrInteraction  = errors.New("private interaction required")
	ErrInvalidGrant = errors.New("provider login no longer valid")
)

// SingleUse providers cannot safely retry after an ambiguous response.
// Require private recovery rather than replaying consumed inputs.
type SingleUseProvider interface{ SingleUse() bool }

func (b *Broker) singleUse() bool {
	p, ok := b.refresh.(SingleUseProvider)
	return ok && p.SingleUse()
}

type claim struct {
	uncertain bool
	a         authorization
	spec      RefreshSpec
	attempt   string
	tries     int
}

// Human login is never a fallback identity for machine operations.
func (s *RefreshSpec) automatic() bool {
	switch s.Provider {
	case "google-workload":
		s.Permission = "workload:" + s.Scope.Service
	case "github-app":
		s.Permission = "contents:read:" + s.Scope.Service
	case "playwright-extension":
		s.Permission = "profile:" + s.Scope.Service
	default:
		return false
	}
	if len(s.Operations) > 1 {
		raw, _ := json.Marshal(s.Operations)
		s.Permission += ":" + string(raw)
	}
	return true
}
func activeScopes(ctx context.Context, tx *sqlx.Tx, id string) ([]OperationScope, error) {
	var scopes []OperationScope
	err := tx.SelectContext(ctx, &scopes, `SELECT DISTINCT g.service,g.operation FROM access_grants g
 JOIN access_permissions x ON x.principal=g.consumer AND x.service=g.service AND x.operation=g.operation
 JOIN access_permissions y ON y.principal=g.client AND y.service=g.service AND y.operation=g.operation
 JOIN access_principals agent ON agent.id=g.consumer AND agent.enabled=1
 JOIN access_principals client ON client.id=g.client AND client.enabled=1
 JOIN access_services s ON s.id=g.service AND s.revision=g.executor_revision AND s.executor=g.executor
 JOIN access_accounts a ON a.id=s.account JOIN access_targets t ON t.id=a.target AND t.enabled=1 AND t.verified_key=g.target_key
 WHERE g.credential=? AND g.revoked_at IS NULL AND (g.delivery='mediated' OR EXISTS(SELECT 1 FROM access_delivery_bindings d WHERE d.service=g.service AND d.credential=g.credential AND d.enabled=1 AND d.executor_revision=s.revision))
 ORDER BY g.service,g.operation`, id)
	return scopes, err
}

func (b *Broker) renew(ctx context.Context, i Identity, u Use) error {
	op, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	for {
		var c claim
		var wait time.Duration
		err := b.write(op, func(tx *sqlx.Tx) error {
			a, err := b.authorize(op, tx, i, u.GrantID, u.Scope)
			if err != ErrRenew {
				return err
			}
			c.a = a
			c.spec.Scope = a.Scope
			c.spec.Operations, err = activeScopes(op, tx, a.Credential)
			if err != nil || len(c.spec.Operations) == 0 {
				return ErrDenied
			}
			if tx.QueryRowContext(op, "SELECT provider,identity FROM access_credentials WHERE id=?", a.Credential).Scan(&c.spec.Provider, &c.spec.Identity) != nil {
				return ErrUnavailable
			}
			var state string
			var next int64
			err = tx.QueryRowContext(op, "SELECT state,next_at,tries FROM access_renewals WHERE credential=? AND version=?", a.Credential, a.Version).Scan(&state, &next, &c.tries)
			if err != nil && err != sql.ErrNoRows {
				return ErrUnavailable
			}
			now := b.now().Unix()
			if state == "challenge" || state == "renewed" {
				return ErrRenew
			}
			if state == "running" && next > now {
				wait = time.Duration(next-now) * time.Second
				return nil
			}
			if (state == "retry" || state == "discarded") && next > now {
				return ErrUnavailable
			}
			c.uncertain = (state == "running" || state == "discarded") && b.singleUse()
			c.attempt = uuid.NewString()
			c.tries++
			_, err = tx.ExecContext(op, `INSERT INTO access_renewals(credential,version,attempt,state,next_at,tries,service,operation) VALUES(?,?,?,'running',?,?,?,?)
 ON CONFLICT(credential,version) DO UPDATE SET attempt=excluded.attempt,state='running',next_at=excluded.next_at,tries=excluded.tries,service=excluded.service,operation=excluded.operation`, a.Credential, a.Version, c.attempt, now+45, c.tries, a.Service, a.Operation)
			if err != nil {
				return ErrUnavailable
			}
			return b.audit(op, tx, "renewing", i, a, "")
		})
		if err != nil {
			return err
		}
		if wait == 0 {
			if c.attempt == "" {
				return nil
			}
			return b.refreshClaim(op, i, c)
		}
		// Wait on the read pool. Only re-enter the writer once the
		// observed generation has completed or its lease has expired.
		deadline := time.Now().Add(wait)
		for time.Now().Before(deadline) {
			select {
			case <-op.Done():
				return ErrUnavailable
			case <-time.After(100 * time.Millisecond):
			}
			var running int
			if b.db.Reader().GetContext(op, &running, `SELECT count(*) FROM access_renewals r JOIN access_versions v ON v.credential=r.credential AND v.version=r.version AND v.active=1 WHERE r.credential=? AND r.version=? AND r.state='running'`, c.a.Credential, c.a.Version) != nil {
				return ErrUnavailable
			}
			if running == 0 {
				break
			}
		}
	}
}

func (b *Broker) refreshClaim(ctx context.Context, i Identity, c claim) error {
	var r RefreshResult
	var reason string
	var err error
	v, writable := b.vault.(WritableVault)
	if c.uncertain || c.tries > 4 {
		reason = "recovery_required"
	} else if !c.spec.automatic() {
		reason = "interactive"
	}
	if reason == "" {
		if b.refresh == nil || !writable {
			reason = "unavailable"
		} else {
			spec := c.spec
			spec.Operations = slices.Clone(spec.Operations)
			r, err = b.refresh.Refresh(ctx, spec)
			defer clear(r.Material)
			switch {
			case err != nil && !b.singleUse() && !errors.Is(err, ErrInvalidGrant) && !errors.Is(err, ErrInteraction) && !errors.Is(err, ErrDenied) && c.tries < 4:
				reason = "retry"
			case errors.Is(err, ErrInvalidGrant):
				reason = "invalid_grant"
			case errors.Is(err, ErrInteraction):
				reason = "interaction"
			case err != nil:
				reason = "unavailable"
			case r.Channel != "private":
				reason = "unsafe_channel"
			case r.Identity != c.spec.Identity || r.Permission != c.spec.Permission:
				reason = "identity_or_scope"
			case len(r.Material) == 0 || len(r.Material) > 65536 || r.ExpiresAt <= b.now().Unix():
				reason = "invalid_result"
			}
		}
	}
	handle := ""
	if reason == "" && ctx.Err() == nil {
		handle = uuid.NewString()
		if v.Put(handle, r.Material) != nil {
			reason = "retry"
			// A successful exchange may have consumed the only usable
			// input even though the vault could not save its successor.
			if b.singleUse() {
				reason = "rotation_uncertain"
			}
			handle = ""
		}
	}
	finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	a := c.a
	var outcome error
	err = b.write(finish, func(tx *sqlx.Tx) error {
		now := b.now().Unix()
		var lease int64
		if tx.GetContext(finish, &lease, "SELECT next_at FROM access_renewals WHERE credential=? AND version=? AND attempt=? AND state='running'", a.Credential, a.Version, c.attempt) != nil {
			return ErrDenied
		}
		current, e := b.authorize(finish, tx, i, a.ID, a.Scope)
		scopes, scopeErr := activeScopes(finish, tx, a.Credential)
		state, next := "renewed", int64(0)
		var expiry any
		switch {
		case scopeErr != nil || !slices.Equal(scopes, c.spec.Operations) || e != ErrRenew || current != a || ctx.Err() != nil || lease <= now:
			state, next, outcome = "discarded", now+(1<<min(c.tries, 6)), ErrDenied
			if b.singleUse() && current.Version == a.Version {
				state = "challenge"
				if _, e = tx.ExecContext(finish, `INSERT INTO access_auth_challenges(id,credential,version,reason,opened_at) VALUES(?,?,?,'rotation_uncertain',?) ON CONFLICT DO NOTHING`, uuid.NewString(), a.Credential, a.Version, now); e != nil {
					return ErrUnavailable
				}
			}
		case reason == "retry":
			state, next, outcome = "retry", now+(1<<min(c.tries, 6)), ErrUnavailable
		case reason != "":
			state, outcome = "challenge", ErrRenew
			_, e = tx.ExecContext(finish, `INSERT INTO access_auth_challenges(id,credential,version,reason,opened_at) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, uuid.NewString(), a.Credential, a.Version, reason, now)
			if e != nil {
				return ErrUnavailable
			}
		default:
			if handle == "" || r.ExpiresAt <= now {
				return ErrUnavailable
			}
			if _, e = tx.ExecContext(finish, "UPDATE access_versions SET active=0 WHERE credential=? AND version=?", a.Credential, a.Version); e != nil {
				return ErrUnavailable
			}
			if _, e = tx.ExecContext(finish, "INSERT INTO access_versions(credential,version,active,handle,expires_at) VALUES(?,?,1,?,?)", a.Credential, a.Version+1, handle, r.ExpiresAt); e != nil {
				return ErrUnavailable
			}
			for _, scope := range scopes {
				if _, e = tx.ExecContext(finish, "INSERT INTO access_version_scopes VALUES(?,?,?,?)", a.Credential, a.Version+1, scope.Service, scope.Operation); e != nil {
					return ErrUnavailable
				}
			}
			expiry = r.ExpiresAt
		}
		if _, e = tx.ExecContext(finish, "UPDATE access_renewals SET state=?,next_at=?,expires_at=? WHERE attempt=?", state, next, expiry, c.attempt); e != nil {
			return ErrUnavailable
		}
		if outcome == nil {
			a.Version++
		}
		return b.audit(finish, tx, state, i, a, "")
	})
	if (err != nil || outcome != nil) && handle != "" {
		v.Forget(handle)
	}
	if err != nil {
		return err
	}
	return outcome
}

type Challenge struct {
	ID, Credential, Reason string
	Opened                 int64
}

func (b *Broker) Challenges(ctx context.Context, owner string) ([]Challenge, error) {
	out := []Challenge{}
	err := b.db.Reader().SelectContext(ctx, &out, `SELECT h.id,h.credential,h.reason,h.opened_at opened FROM access_auth_challenges h
 JOIN access_credentials c ON c.id=h.credential JOIN access_principals p ON p.id=c.owner
 WHERE p.id=? AND p.kind='owner' AND p.enabled=1 AND h.closed_at IS NULL ORDER BY h.opened_at`, owner)
	return out, err
}
