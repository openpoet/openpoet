package access

import (
	"openpoet/internal/database"
	"path/filepath"
	"testing"
)

func TestQuarantineRequiresCleanSnapshot(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	snapshot := filepath.Join(t.TempDir(), "clean.db")
	_, e := f.db.Exec("VACUUM INTO ?", snapshot)
	check(t, e)
	_, e = f.Revoke(ctx, "owner", u.GrantID)
	check(t, e)
	authority, e := f.Manifest(ctx)
	check(t, e)
	_, e = f.db.Exec("UPDATE access_events SET purpose='changed' WHERE seq=1")
	check(t, e)
	for range 2 {
		b := New(f.db, f.mem, f.now)
		if b.startupErr == nil {
			t.Fatal("damaged copy resumed")
		}
		if _, e = b.Manifest(ctx); e == nil {
			t.Fatal("faulty authority trusted")
		}
		if e = b.Prune(ctx); e == nil {
			t.Fatal("pruning repaired quarantine")
		}
		if _, e = Restore(ctx, f.db, f.mem, f.now, Connectors{}, controlPlane{authority}); e == nil {
			t.Fatal("in-place restore bypassed quarantine")
		}
	}
	clean, e := database.New(snapshot)
	check(t, e)
	defer clean.Close()
	b, e := Restore(ctx, clean, f.mem, f.now, Connectors{}, controlPlane{authority})
	check(t, e)
	var revoked bool
	check(t, clean.Get(&revoked, "SELECT revoked_at IS NOT NULL FROM access_grants WHERE id=?", u.GrantID))
	if !revoked {
		t.Fatal("revocation lost")
	}
	expect(t, b.Check(ctx, f.id, u.GrantID, u.Scope), ErrDenied)
}
