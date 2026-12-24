package access

import (
	"testing"
)

func TestAccessReviewDeleteProject(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	check(t, f.Grant(ctx, "owner", f.g))
	_, e := f.Revoke(ctx, "owner", f.g.ID)
	check(t, e)
	active := f.g
	active.ID = "active"
	active.Purpose = "other"
	check(t, f.Grant(ctx, "owner", active))
	_, e = f.db.Exec("INSERT INTO access_migration_items VALUES('fixture','ssh','credential','tool',2,'stage','receipt','active',1)")
	check(t, e)
	check(t, f.db.DeleteProject(ctx, f.g.Project))
	var n int
	check(t, f.db.Get(&n, "SELECT count(*) FROM access_grant_archive WHERE revoked_at IS NOT NULL"))
	if n != 2 {
		t.Fatal("missing archived grants")
	}
	check(t, f.db.Get(&n, "SELECT count(*) FROM access_import_archive"))
	if n != 1 {
		t.Fatal("missing import archive")
	}
	check(t, f.db.Get(&n, "SELECT count(*) FROM pragma_foreign_key_check"))
	if n != 0 {
		t.Fatal("foreign key violation")
	}
	h, e := f.History(ctx, "owner", 0)
	check(t, e)
	if len(h) < 3 {
		t.Fatal("lost history")
	}
	expect(t, f.Check(ctx, f.id, active.ID, active.Scope), ErrDenied)
	m, e := f.Manifest(ctx)
	check(t, e)
	if m.Grants["active"].RevokedAt == 0 {
		t.Fatal("missing recovery fence")
	}
}
