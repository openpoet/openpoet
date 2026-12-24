package access

import (
	"testing"
	"time"
)

func TestAuditChainRejectsTampering(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	f.clock = f.clock.Add(91 * 24 * time.Hour)
	check(t, f.Prune(ctx))
	check(t, f.Check(ctx, f.id, u.GrantID, u.Scope))
	check(t, f.Check(ctx, f.id, u.GrantID, u.Scope))
	_, e := f.db.Exec("UPDATE access_events SET purpose='changed' WHERE seq=(SELECT min(seq) FROM access_events)")
	check(t, e)
	recovered := New(f.db, f.mem, f.now)
	if recovered.Check(ctx, f.id, u.GrantID, u.Scope) == nil {
		t.Fatal("tampered event accepted")
	}
}
