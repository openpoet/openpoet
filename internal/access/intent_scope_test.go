package access

import "testing"

// A request key represents a single intent. Changing its scope is a conflict,
// not permission to retry the side effect at another destination.
func TestIntentScopeConflict(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	f.executor = exampleProbe{}
	_, e := f.Use(ctx, f.id, u)
	check(t, e)
	d := f.dest
	d.Service = "another"
	check(t, f.Enroll(ctx, Enrollment{Destinations: []Destination{d}, Permissions: []Permission{{"worker", "another", u.Operation}, {"bridge", "another", u.Operation}}}))
	for _, service := range []bool{true, false} {
		g := f.g
		g.ID = "purpose"
		g.Purpose = "another"
		if service {
			g.ID, g.Service, g.Purpose = "service", d.Service, u.Purpose
		}
		check(t, f.Grant(ctx, "owner", g))
		r, e := f.Use(ctx, f.id, Use{g.Scope, g.ID, u.RequestID})
		expect(t, e, ErrConflict)
		if r.ID != "" {
			t.Fatal("unrelated receipt exposed")
		}
	}
	var n int
	check(t, f.db.Get(&n, "SELECT count(*) FROM access_uses"))
	if n != 1 {
		t.Fatal("duplicate dispatch")
	}
}
