package access

import (
	"context"
	"testing"
	"time"
)

func TestAccessReviewRenewalLocksOtherOperation(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.expire(t, "google-workload")
	check(t, f.Enroll(ctx, Enrollment{Permissions: []Permission{{"worker", "tool", "service.deliver"}, {"bridge", "tool", "service.deliver"}}}))
	check(t, f.BindDelivery(ctx, "owner", "tool", "credential", "v1", "mcp", "x"))
	g := f.g
	g.ID, g.Operation, g.Delivery = "g2", "service.deliver", "isolated"
	check(t, f.Grant(ctx, "owner", g))
	f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) {
		if len(s.Operations) != 1 || s.Operations[0].Operation != s.Scope.Operation {
			t.Error("missing scope")
		}
		return f.fresh(s), nil
	})
	expect(t, f.Check(ctx, f.id, "g2", g.Scope), ErrRenew)
	_, e := f.Use(ctx, f.id, u)
	check(t, e)
	expect(t, f.Check(ctx, f.id, "g2", g.Scope), ErrRenew)
	f.receiver = &ignoringReceiver{}
	_, e = f.Use(ctx, f.id, Use{g.Scope, "g2", "other"})
	check(t, e)
	check(t, f.Check(ctx, f.id, "g2", g.Scope))
	f.clock = f.clock.Add(48 * time.Hour)
	e = f.Check(ctx, f.id, "g2", g.Scope)
	expect(t, e, ErrRenew)
	d, e := f.Request(ctx, f.id, Request{g.Scope, "credential", "isolated"})
	check(t, e)
	if d.ID != "g2" || d.State != "approved" {
		t.Fatal("lost grant")
	}
}
