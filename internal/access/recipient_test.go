package access

import (
	"context"
	"testing"
)

func TestRecipientScope(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	g := f.isolated(t)
	check(t, f.Enroll(ctx, Enrollment{Permissions: []Permission{{"outsider", "tool", "codex.version"}}}))
	other := f.g
	other.Consumer = "outsider"
	other.ID = "other"
	check(t, f.Grant(ctx, "owner", other))
	_, e := f.db.Exec("UPDATE access_credentials SET provider='google-workload'; UPDATE access_versions SET expires_at=1")
	check(t, e)
	f.receiver = &ignoringReceiver{}
	f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) {
		if len(s.Operations) != 1 || s.Operations[0].Operation != "service.deliver" {
			t.Error("another consumer's scope reached isolated service")
		}
		return f.fresh(s), nil
	})
	_, e = f.Use(ctx, f.id, Use{g.Scope, g.ID, "delivery"})
	check(t, e)
}
func TestNewOperationAfterRenewal(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.expire(t, "google-workload")
	calls := 0
	f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) { calls++; return f.fresh(s), nil })
	_, e := f.Use(ctx, f.id, u)
	check(t, e)
	check(t, f.Enroll(ctx, Enrollment{Permissions: []Permission{{"worker", "tool", "service.deliver"}, {"bridge", "tool", "service.deliver"}}}))
	check(t, f.BindDelivery(ctx, "owner", "tool", "credential", "v1", "mcp", "sample"))
	scope := f.g.Scope
	scope.Operation = "service.deliver"
	f.receiver = &ignoringReceiver{}
	for round := range 2 {
		d, e := f.Request(ctx, f.id, Request{scope, "credential", "isolated"})
		check(t, e)
		if d.State != "pending" {
			t.Fatal("missing request")
		}
		check(t, f.Decide(ctx, "owner", d.ID, true))
		if round == 0 {
			_, e = f.Revoke(ctx, "owner", d.ID)
			check(t, e)
			continue
		}
		_, e = f.Use(ctx, f.id, Use{scope, d.ID, "second"})
		check(t, e)
		if calls != 2 {
			t.Fatal("new operation used old scope")
		}
		u.RequestID = "next"
		_, e = f.Use(ctx, f.id, u)
		check(t, e)
		if calls != 3 {
			t.Fatal("previous grant could not renew independently")
		}
	}
}
