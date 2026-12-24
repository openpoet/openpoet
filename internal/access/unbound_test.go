package access

import "testing"

func TestUnboundAttemptVisible(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	x := f.id
	x.Session = "unregistered"
	_, e := f.Request(ctx, x, Request{u.Scope, "credential", "mediated"})
	expect(t, e, ErrDenied)
	_, e = f.Use(ctx, x, u)
	expect(t, e, ErrDenied)
	expect(t, f.Check(ctx, x, u.GrantID, u.Scope), ErrDenied)
	h, e := f.History(ctx, "owner", 0)
	check(t, e)
	n := 0
	for _, ev := range h {
		if ev.Session == x.Session {
			n++
		}
	}
	if n != 3 {
		t.Fatal("owner cannot see unbound attempts")
	}
}
