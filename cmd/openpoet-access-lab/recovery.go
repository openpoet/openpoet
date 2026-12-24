package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"openpoet/internal/access"
	"openpoet/internal/database"
)

// Simulated independent storage. Its head belongs to the controller, outside
// the disposable database. Losing the controller also loses clearance to
// restore. There is deliberately no way to seed it from a restored copy.
type controlRecord struct {
	mu               sync.Mutex
	latest           []byte
	head             [32]byte
	offline, pending bool
}

func (r *controlRecord) Current(ctx context.Context) (access.RecoveryManifest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.current(ctx)
}

func (r *controlRecord) current(ctx context.Context) (access.RecoveryManifest, error) {
	var m access.RecoveryManifest
	if ctx.Err() != nil || r.offline || r.pending || len(r.latest) == 0 || sha256.Sum256(r.latest) != r.head ||
		json.Unmarshal(r.latest, &m) != nil || !m.IncludesCuts || m.Grants == nil || m.ActiveHandles == nil {
		return access.RecoveryManifest{}, access.ErrUnavailable
	}
	return m, nil
}

// The lab does not compact its short-lived ledger. Never accept a checkpoint
// that forgets a cut, intent, grant or revocation, even at a higher sequence.
func advances(old, next access.RecoveryManifest) bool {
	if next.HighWater < old.HighWater || !next.IncludesCuts || next.Grants == nil || next.ActiveHandles == nil {
		return false
	}
	for id, g := range old.Grants {
		n, ok := next.Grants[id]
		if !ok || n.Revision < g.Revision || (g.RevokedAt != 0 && n != g) {
			return false
		}
	}
	cuts := map[access.CutState]bool{}
	for _, c := range next.Cuts {
		cuts[c] = true
	}
	for _, c := range old.Cuts {
		if !cuts[c] {
			return false
		}
	}
	intents := map[string]bool{}
	for _, id := range next.Intents {
		intents[id] = true
	}
	for _, id := range old.Intents {
		if !intents[id] {
			return false
		}
	}
	return true
}

// Serialize a policy change with its acknowledgement, never with SSH. A cut
// still takes effect locally on failure. The controller then blocks all use
// and recovery until independent reconciliation (outside this rehearsal).
func (r *controlRecord) checkpoint(ctx context.Context, b *access.Broker, safety bool, change func() error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var previous access.RecoveryManifest
	var err error
	if r.head != ([32]byte{}) || r.offline || r.pending {
		previous, err = r.current(ctx)
		if err != nil && !safety {
			return err
		}
	}
	r.pending = true
	var result error
	if change != nil {
		result = change()
	}
	if err != nil {
		return access.ErrUnavailable
	}
	next, err := b.Manifest(ctx)
	if err != nil || !advances(previous, next) {
		return access.ErrUnavailable
	}
	data, err := json.Marshal(next)
	if err != nil {
		return access.ErrUnavailable
	}
	r.latest = data
	r.head = sha256.Sum256(data)
	r.pending = false
	return result
}

// A rehearsal opens only an internally captured SQLite image. No filesystem
// path, authority, live vault or executor is accepted from an HTTP client.
type backup struct {
	image  []byte
	digest [32]byte
}

func snapshot(db *database.DB) (backup, error) {
	dir, err := os.MkdirTemp("", "access-snapshot-")
	if err != nil {
		return backup{}, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "copy.db")
	if _, err = db.Exec("VACUUM INTO ?", path); err != nil {
		return backup{}, err
	}
	image, err := os.ReadFile(path)
	if err != nil {
		return backup{}, err
	}
	return backup{image, sha256.Sum256(image)}, nil
}

func (s backup) restore(ctx context.Context, r *controlRecord, inspect func(*database.DB, *access.Broker) error) error {
	if len(s.image) == 0 || sha256.Sum256(s.image) != s.digest || r == nil {
		return access.ErrDenied
	}
	dir, err := os.MkdirTemp("", "access-restore-")
	if err != nil {
		return access.ErrUnavailable
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "copy.db")
	if os.WriteFile(path, s.image, 0600) != nil {
		return access.ErrUnavailable
	}
	db, err := database.New(path)
	if err != nil {
		return access.ErrUnavailable
	}
	defer db.Close()
	b, err := access.Restore(ctx, db, nil, nil, access.Connectors{}, r)
	if err != nil {
		return err
	}
	return inspect(db, b)
}
