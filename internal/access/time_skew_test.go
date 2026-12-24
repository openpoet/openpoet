package access

import (
	"testing"
	"time"
)

func TestPruneFutureEvent(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	start := f.clock
	f.clock = start.AddDate(1, 0, 0)
	check(t, f.Check(ctx, f.id, u.GrantID, u.Scope))
	f.clock = start
	check(t, f.Check(ctx, f.id, u.GrantID, u.Scope))
	f.clock = start.Add(91 * 24 * time.Hour)
	check(t, f.Prune(ctx))
	var n int
	check(t, f.db.Get(&n, "SELECT count(*) FROM access_events"))
	if n != 1 {
		t.Fatal("retained stale event or lost future detail")
	}
	check(t, f.Check(ctx, f.id, u.GrantID, u.Scope))
	b := New(f.db, f.mem, f.now)
	check(t, b.startupErr)
	f.clock = start.AddDate(2, 0, 0)
	check(t, b.Prune(ctx))
	check(t, New(f.db, f.mem, f.now).startupErr)
}
