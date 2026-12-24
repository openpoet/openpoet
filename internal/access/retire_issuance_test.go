package access

import (
	"context"
	"openpoet/internal/database"
	"path/filepath"
	"strings"
	"testing"
)

func TestRevokeRetiresOnlyLastScopedGrant(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	u, v := f.sharedGrants(t)
	calls := 0
	f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) { calls++; return f.fresh(s), nil })
	for _, pair := range []struct {
		i Identity
		u Use
	}{{f.id, u}, {secondAgent, v}} {
		_, e := f.Use(ctx, pair.i, pair.u)
		check(t, e)
	}
	active := func(want int) {
		t.Helper()
		var n int
		check(t, f.db.Get(&n, "SELECT count(*) FROM access_versions WHERE active=1"))
		if n != want {
			t.Fatalf("active issuances got %d want %d", n, want)
		}
	}
	g := f.g
	g.Consumer = secondAgent.Agent
	g.ID = "other-purpose"
	g.Purpose = "another"
	check(t, f.Grant(ctx, "owner", g))
	_, e := f.Revoke(ctx, "owner", v.GrantID)
	check(t, e)
	active(2)
	check(t, f.Check(ctx, secondAgent, g.ID, g.Scope))
	// The most recent generation is also the next issuance's lease key.
	_, e = f.Revoke(ctx, "owner", g.ID)
	check(t, e)
	active(1)
	check(t, f.Prune(ctx))
	if len(f.mem.data) != 1 {
		t.Fatal("unneeded scoped material retained")
	}
	check(t, f.Check(ctx, f.id, u.GrantID, u.Scope))
	g.ID = "fresh"
	check(t, f.Grant(ctx, "owner", g))
	_, e = f.Use(ctx, secondAgent, Use{g.Scope, g.ID, "reissued"})
	check(t, e)
	if calls != 3 {
		t.Fatal("reused revoked material")
	}
	_, e = f.Cut(ctx, "owner", Cut{"credential", g.Credential, "retired"})
	check(t, e)
	active(0)
	check(t, f.Prune(ctx))
	if len(f.mem.data) != 0 {
		t.Fatal("revoked material still in vault")
	}
	g.ID = "after-retirement"
	check(t, f.Grant(ctx, "owner", g))
	_, e = f.Use(ctx, secondAgent, Use{g.Scope, g.ID, "again"})
	check(t, e)
	active(1)
	_, e = f.Revoke(ctx, "owner", g.ID)
	check(t, e)
	check(t, f.Capture(ctx, "owner", g.Credential, strings.NewReader("replacement")))
	active(1)
}

func TestRestoreAfterRecipientRevocation(t *testing.T) {
	ctx := t.Context()
	f := setup(t)
	u, v := f.sharedGrants(t)
	f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) { return f.fresh(s), nil })
	_, e := f.Use(ctx, f.id, u)
	check(t, e)
	_, e = f.Use(ctx, secondAgent, v)
	check(t, e)
	snap := filepath.Join(t.TempDir(), "snapshot.db")
	_, e = f.db.Exec("VACUUM INTO ?", snap)
	check(t, e)
	_, e = f.Revoke(ctx, "owner", v.GrantID)
	check(t, e)
	m, e := f.Manifest(ctx)
	check(t, e)
	db, e := database.New(snap)
	check(t, e)
	defer db.Close()
	b, e := Restore(ctx, db, f.mem, f.now, Connectors{}, controlPlane{m})
	check(t, e)
	_, e = db.Exec("UPDATE access_bindings SET enabled=1")
	check(t, e)
	check(t, b.Check(ctx, f.id, u.GrantID, u.Scope))
	expect(t, b.Check(ctx, secondAgent, v.GrantID, v.Scope), ErrDenied)
	if len(f.mem.data) != 1 {
		t.Fatal("restore retained retired issuance")
	}
}
