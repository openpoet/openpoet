package access

import "testing"

func TestRequireDevice(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	i := Identity{"worker", "bridge", "third"}
	check(t, f.Enroll(ctx, Enrollment{Principals: []Principal{{"third", "session", "example.com", "third"}, {"machine", "device", "example.com", "machine"}}, Bindings: []Binding{{i, u.Project}}}))
	_, e := f.Request(ctx, i, Request{u.Scope, "credential", "mediated"})
	expect(t, e, ErrDenied)
	expect(t, f.Check(ctx, i, u.GrantID, u.Scope), ErrDenied)
	targets, e := f.Targets(ctx, i)
	check(t, e)
	if len(targets) != 0 {
		t.Fatal("unbound discovery")
	}
	check(t, f.BindDevice(ctx, "owner", "third", "machine"))
	check(t, f.Check(ctx, i, u.GrantID, u.Scope))
	_, e = f.Cut(ctx, "owner", Cut{"device", "machine", "retired"})
	check(t, e)
	expect(t, f.Check(ctx, i, u.GrantID, u.Scope), ErrDenied)
}
