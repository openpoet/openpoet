package access

import (
	"testing"
)

func TestAccessReviewRestorePendingBecomesDeclined(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	r := Request{f.g.Scope, f.g.Credential, "mediated"}
	d, e := f.Request(ctx, f.id, r)
	check(t, e)
	m, e := f.Manifest(ctx)
	check(t, e)
	b, e := Restore(ctx, f.db, f.mem, f.now, Connectors{}, controlPlane{m})
	check(t, e)
	_, e = f.db.Exec("UPDATE access_bindings SET enabled=1")
	check(t, e)
	var state string
	check(t, f.db.Get(&state, "SELECT state FROM access_requests WHERE id=?", d.ID))
	if state != "expired" {
		t.Fatal("restore fabricated a refusal")
	}
	f.clock = f.clock.AddDate(0, 0, 200)
	check(t, b.Prune(ctx))
	d2, e := b.Request(ctx, f.id, r)
	check(t, e)
	if d2.State != "pending" || d2.ID == d.ID {
		t.Fatal("stale pending request")
	}
	expect(t, b.Decide(ctx, "owner", d.ID, true), ErrDenied)
}
