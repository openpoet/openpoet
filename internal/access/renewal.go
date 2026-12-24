package access

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// A connector must verify the returned identity and effective permissions
// with its provider. It transfers ownership of the material to the broker.
type OperationScope struct{ Service, Operation string }
type RefreshSpec struct {
	Consumer, Client, Delivery     string
	Operations                     []OperationScope
	Provider, Identity, Permission string
	Scope                          Scope
}
type RefreshResult struct {
	Identity, Permission, Channel string
	ExpiresAt                     int64
	Material                      []byte
}

// Every connector must explicitly declare whether issuance can invalidate
// older material. A missing declaration is a compile-time error.
type Refresher interface {
	InvalidatesPrevious() bool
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
	if s.Delivery == "isolated" || s.Scope.Operation != "codex.version" {
		raw, _ := json.Marshal(s.Operations)
		s.Permission += ":" + string(raw)
	}
	return true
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
			c.spec.Consumer, c.spec.Client, c.spec.Delivery = a.Consumer, a.Client, a.Delivery
			c.spec.Operations = []OperationScope{{a.Service, a.Operation}}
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
			// A disconnect never increments provider failure attempts. Limit
			// retries across versions and clients while reserving room for others.
			if _, e := tx.ExecContext(op, "DELETE FROM access_cancellations WHERE credential=? AND at<=?", a.Credential, now-60); e != nil {
				return ErrUnavailable
			}
			var limited bool
			if tx.GetContext(op, &limited, `SELECT count(*)>=6 OR count(*) FILTER(WHERE consumer=?1)>=3
 OR count(*) FILTER(WHERE consumer=?1 AND at>?2)>0 FROM access_cancellations WHERE credential=?3`, a.Consumer, now-2, a.Credential) != nil {
				return ErrUnavailable
			}
			if limited {
				return ErrUnavailable
			}
			if b.refresh != nil && b.refresh.InvalidatesPrevious() {
				// Expired deliveries still need recall, but no longer block rotation.
				var busy bool
				if tx.GetContext(op, &busy, `SELECT EXISTS(SELECT 1 FROM access_versions WHERE credential=? AND active=1 AND (expires_at IS NULL OR expires_at>?))
 OR EXISTS(SELECT 1 FROM access_recycles r JOIN access_grants g ON g.id=r.grant_id
 LEFT JOIN access_versions v ON v.credential=g.credential AND v.version=r.version
 WHERE g.credential=? AND r.discarded_at IS NULL AND (v.expires_at IS NULL OR v.expires_at>?))
 OR EXISTS(SELECT 1 FROM access_uses u JOIN access_grants g ON g.id=u.grant_id WHERE g.credential=? AND u.state IN ('queued','running','stopping'))`, a.Credential, now, a.Credential, now, a.Credential) != nil {
					return ErrUnavailable
				}
				if busy {
					return ErrConflict
				}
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
			if b.db.Reader().GetContext(op, &running, `SELECT count(*) FROM access_renewals r JOIN access_versions v ON v.credential=r.credential AND v.version=r.version AND v.version=(SELECT max(version) FROM access_versions WHERE credential=r.credential) WHERE r.credential=? AND r.version=? AND r.state='running'`, c.a.Credential, c.a.Version) != nil {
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
	if c.uncertain {
		reason = "recovery_required"
	} else if !c.spec.automatic() {
		reason = "interactive"
	}
	if reason == "" {
		if b.refresh == nil || !writable {
			reason = "unavailable"
		} else {
			spec := c.spec
			spec.Operations = append([]OperationScope(nil), spec.Operations...)
			r, err = b.refresh.Refresh(ctx, spec)
			defer clear(r.Material)
			switch {
			case err != nil && !b.singleUse() && !errors.Is(err, ErrInvalidGrant) && !errors.Is(err, ErrInteraction) && !errors.Is(err, ErrDenied):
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

		state, next := "renewed", int64(0)
		var expiry any
		switch {
		case e != ErrRenew || current != a || ctx.Err() != nil || lease <= now:
			state, next, outcome = "discarded", now+(1<<min(c.tries, 10)), ErrDenied

			if b.singleUse() && current.Version == a.Version {
				state = "challenge"
				if _, e = tx.ExecContext(finish, `INSERT INTO access_auth_challenges(id,credential,version,reason,opened_at) VALUES(?,?,?,'rotation_uncertain',?) ON CONFLICT DO NOTHING`, uuid.NewString(), a.Credential, a.Version, now); e != nil {
					return ErrUnavailable
				}
			}
		case reason == "retry" && errors.Is(err, context.Canceled):
			state, next, outcome = "discarded", now, ErrUnavailable
		case reason == "retry":
			state, next, outcome = "retry", now+(1<<min(c.tries, 10)), ErrUnavailable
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
			if _, e = tx.ExecContext(finish, `UPDATE access_versions AS v SET active=0 WHERE credential=? AND active=1 AND (
 NOT EXISTS (SELECT 1 FROM access_recipients r WHERE r.credential=v.credential AND r.version=v.version)
 OR EXISTS (SELECT 1 FROM access_recipients r JOIN access_version_scopes z USING(credential,version)
 WHERE r.credential=v.credential AND r.version=v.version AND r.consumer=? AND r.client=? AND r.delivery=? AND z.service=? AND z.operation=?))`, a.Credential, a.Consumer, a.Client, a.Delivery, a.Service, a.Operation); e != nil {
				return ErrUnavailable
			}
			if _, e = tx.ExecContext(finish, "INSERT INTO access_versions(credential,version,active,handle,expires_at) VALUES(?,?,1,?,?)", a.Credential, a.Version+1, handle, r.ExpiresAt); e != nil {
				return ErrUnavailable
			}
			if _, e = tx.ExecContext(finish, "INSERT INTO access_recipients VALUES(?,?,?,?,?)", a.Credential, a.Version+1, a.Consumer, a.Client, a.Delivery); e != nil {
				return ErrUnavailable
			}
			for _, scope := range c.spec.Operations {
				if _, e = tx.ExecContext(finish, "INSERT INTO access_version_scopes VALUES(?,?,?,?)", a.Credential, a.Version+1, scope.Service, scope.Operation); e != nil {
					return ErrUnavailable
				}
			}
			expiry = r.ExpiresAt
		}
		if (state == "discarded" || state == "challenge") && (ctx.Err() != nil || errors.Is(err, context.Canceled)) {
			c.tries--
			if state == "discarded" {
				// The credential-wide lease is free. Only the canceling
				// consumer has a cooldown until the aggregate budget is spent.
				next = now
				if _, e = tx.ExecContext(finish, "INSERT INTO access_cancellations(credential,consumer,at) VALUES(?,?,?)", a.Credential, a.Consumer, now); e != nil {
					return ErrUnavailable
				}
			}
		}
		if _, e = tx.ExecContext(finish, "UPDATE access_renewals SET state=?,next_at=?,expires_at=?,tries=? WHERE attempt=?", state, next, expiry, c.tries, c.attempt); e != nil {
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
