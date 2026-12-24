package access

import (
	"testing"
)

func TestAccessReviewDeniedInvisible(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	s := f.g.Scope
	s.Project += 1000
	_, e := f.Request(ctx, f.id, Request{s, f.g.Credential, "mediated"})
	_, e2 := f.Use(ctx, f.id, Use{s, "nope", "x"})
	s = f.g.Scope
	s.Service = "unknown"
	_, e3 := f.Use(ctx, f.id, Use{s, "nope", "y"})
	var n int
	check(t, f.db.Get(&n, "SELECT count(*) FROM access_events"))
	h, err := f.History(ctx, "owner", 0)
	check(t, err)
	check(t, f.Enroll(ctx, Enrollment{Principals: []Principal{{"unrelated", "owner", "example.com", "unrelated"}}}))
	others, err := f.History(ctx, "unrelated", 0)
	check(t, err)
	if len(others) != 0 {
		t.Fatal("cross-owner leak")
	}
	expect(t, e, ErrDenied)
	expect(t, e2, ErrDenied)
	expect(t, e3, ErrDenied)
	if n != 3 || len(h) != n {
		t.Fatal("denials invisible")
	}
}
