package access

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestCancellationBudget(t *testing.T) {
	f := setup(t)
	u, v := f.sharedGrants(t)
	ctx := t.Context()
	calls := 0
	disconnect := func(id Identity, x Use) {
		op, cancel := context.WithCancel(ctx)
		defer cancel()
		f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) {
			calls++
			cancel()
			return f.fresh(s), nil
		})
		_, _ = f.Use(op, id, x)
	}
	for j := range 20 {
		u.RequestID = fmt.Sprintf("intent-%d", j)
		disconnect(f.id, u)
		f.clock = f.clock.Add(3 * time.Second)
	}
	t.Logf("MEASURE cancellations=20 calls=%d", calls)
	if calls != 3 {
		t.Error("unexpected cancellation rate")
	}
	f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) { return f.fresh(s), nil })
	_, e := f.Use(ctx, secondAgent, v)
	check(t, e)
	_, e = f.Use(ctx, f.id, u)
	check(t, e)
}
func TestCancellationFairness(t *testing.T) {
	f := setup(t)
	u, v := f.sharedGrants(t)
	ctx := t.Context()
	op, cancel := context.WithCancel(ctx)
	defer cancel()
	f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) { cancel(); return f.fresh(s), nil })
	_, _ = f.Use(op, f.id, u)
	f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) { return f.fresh(s), nil })
	_, e := f.Use(ctx, secondAgent, v)
	check(t, e)
}
func TestAggregateCancellations(t *testing.T) {
	f := setup(t)
	u, v := f.sharedGrants(t)
	ctx := t.Context()
	third := Identity{"third", "bridge", "third-session"}
	check(t, f.Enroll(ctx, Enrollment{Principals: []Principal{{third.Agent, "agent", "example.com", "three"}, {third.Session, "session", "example.com", "s3"}, {"dev3", "device", "example.com", "d3"}}, Permissions: []Permission{{third.Agent, "tool", "codex.version"}}, Bindings: []Binding{{third, f.g.Project}}}))
	check(t, f.BindDevice(ctx, "owner", third.Session, "dev3"))
	g := f.g
	g.ID, g.Consumer = "third-grant", third.Agent
	check(t, f.Grant(ctx, "owner", g))
	calls := 0
	for j := range 6 {
		op, cancel := context.WithCancel(ctx)
		f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) {
			calls++
			return RefreshResult{}, context.Canceled
		})
		if j%2 == 0 {
			_, _ = f.Use(op, f.id, u)
		} else {
			_, _ = f.Use(op, secondAgent, v)
		}
		cancel()
		f.clock = f.clock.Add(3 * time.Second)
	}
	f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) { calls++; return f.fresh(s), nil })
	x := Use{g.Scope, g.ID, "check"}
	_, e := f.Use(ctx, third, x)
	if e != ErrUnavailable || calls != 6 {
		t.Fatal("credential limit ignored")
	}
	f.clock = f.clock.Add(time.Minute)
	_, e = f.Use(ctx, third, x)
	check(t, e)
}
