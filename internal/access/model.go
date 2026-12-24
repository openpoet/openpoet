// Package access manages non-exportable credentials through scoped operations.
// The caller constructs Identity from authenticated transport metadata, never JSON.
package access

import (
	"context"
	"errors"
	"regexp"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"openpoet/internal/database"
)

var (
	ErrCursor      = errors.New("invalid cursor")
	ErrDenied      = errors.New("access denied")
	ErrUnavailable = errors.New("access unavailable")
	ErrRenew       = errors.New("credential needs renewal")
	ErrConflict    = errors.New("conflicting request")
)

type Identity struct{ Agent, Client, Session string }
type Scope struct {
	Project                     int64
	Service, Operation, Purpose string
}
type Grant struct {
	Scope
	ID, Credential, Consumer, Client, Delivery string
}
type Broker struct {
	importMu   sync.Mutex
	startupErr error
	guard      CutoverGuard
	active     sync.Map // use ID -> cancellation function
	executor   Executor
	receiver   Receiver
	refresh    Refresher
	db         *database.DB
	vault      Vault
	now        func() time.Time
}

func New(db *database.DB, vault Vault, now func() time.Time) *Broker {
	b := newBroker(db, vault, now)
	b.startupErr = b.recoverInterrupted(context.Background())
	return b
}
func newBroker(db *database.DB, vault Vault, now func() time.Time) *Broker {
	if now == nil {
		now = time.Now
	}
	return &Broker{db: db, vault: vault, now: now}
}

var label = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,95}$`)

func valid(values ...string) bool {
	for _, s := range values {
		if !label.MatchString(s) {
			return false
		}
	}
	return true
}
func (s Scope) valid() bool    { return s.Project > 0 && valid(s.Service, s.Operation, s.Purpose) }
func (i Identity) valid() bool { return valid(i.Agent, i.Client, i.Session) }
func (b *Broker) write(ctx context.Context, f func(*sqlx.Tx) error) error {
	return b.transaction(ctx, false, f)
}

// Only operations reducing authority or recording a dispatch already in
// flight may bypass quarantine. They never repair or erase a broken chain.
func (b *Broker) safetyWrite(ctx context.Context, f func(*sqlx.Tx) error) error {
	return b.transaction(ctx, true, f)
}
func (b *Broker) transaction(ctx context.Context, safety bool, f func(*sqlx.Tx) error) error {
	if !safety && b.startupErr != nil {
		return ErrUnavailable
	}
	tx, err := b.db.BeginTxx(ctx, nil)
	if err != nil {
		return ErrUnavailable
	}
	defer tx.Rollback()
	if !safety {
		var broken bool
		if tx.GetContext(ctx, &broken, "SELECT EXISTS(SELECT 1 FROM access_audit_fault)") != nil || broken {
			return ErrUnavailable
		}
	}
	if err = f(tx); err != nil {
		return err
	}
	if database.SealAccessEvents(ctx, tx) != nil && !safety {
		return ErrUnavailable
	}
	if tx.Commit() != nil {
		return ErrUnavailable
	}
	return nil
}

// Connectors must be supplied by the installer, never by a request.
type Connectors struct {
	Guard    CutoverGuard
	Executor Executor
	Receiver Receiver
	Refresh  Refresher
}

func NewWithConnectors(db *database.DB, vault Vault, now func() time.Time, c Connectors) *Broker {
	b := New(db, vault, now)
	b.guard = c.Guard
	b.executor, b.receiver, b.refresh = c.Executor, c.Receiver, c.Refresh
	return b
}
