package access

import (
	"strings"
	"testing"
)

func TestIsolatedRetention(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	g := f.isolated(t)
	rc := &ignoringReceiver{ack: true}
	f.receiver = rc
	_, e := f.Use(ctx, f.id, Use{g.Scope, g.ID, "attempt"})
	check(t, e)
	check(t, f.Capture(ctx, "owner", g.Credential, strings.NewReader(invented)))
	f.clock = f.clock.AddDate(2, 0, 0)
	check(t, f.Prune(ctx))
	for _, tbl := range []string{"access_uses", "access_receipts", "access_deliveries"} {
		var n int
		check(t, f.db.Get(&n, "SELECT count(*) FROM "+tbl))
		if n != 0 {
			t.Error("detail retained", tbl)
		}
	}
	if len(f.mem.data) != 1 {
		t.Error("obsolete material pinned")
	}
	check(t, f.Check(ctx, f.id, g.ID, g.Scope))
	n, e := f.Revoke(ctx, "owner", g.ID)
	check(t, e)
	if n != 0 || rc.recycled != 1 {
		t.Fatal("recall lost during retention")
	}
}
