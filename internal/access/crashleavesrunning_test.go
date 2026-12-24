package access

import (
	"openpoet/internal/database"
	"testing"
)

func TestAccessReviewCrashLeavesRunning(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	_, e := f.db.Exec("INSERT INTO access_uses VALUES('lost',?,'worker','bridge','first','intent',1,1,?,'running')", u.GrantID, f.clock.Unix())
	check(t, e)
	check(t, f.db.Close())
	db, e := database.New(f.path)
	check(t, e)
	f.Broker = New(db, f.mem, f.now)
	f.clock = f.clock.AddDate(0, 0, 120)
	r, e := f.Use(ctx, f.id, u)
	check(t, e)
	if r.State != "indeterminate" {
		t.Fatal("running after restart")
	}
	for range 2 {
		n, e := f.Revoke(ctx, "owner", u.GrantID)
		check(t, e)
		if n != 0 {
			t.Fatal("phantom process")
		}
	}
	rows, _ := f.List(ctx, "owner", Identity{})
	if rows[0].State != "revoked" {
		t.Fatal("still pending")
	}
}
