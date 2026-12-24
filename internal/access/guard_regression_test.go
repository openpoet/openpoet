package access

import (
	"context"
	"testing"
)

func TestRecipientScopeAcrossConsumers(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u, v := f.sharedGrants(t)
	f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) {
		r := f.fresh(s)
		if s.Consumer == secondAgent.Agent {
			r.Material[0] = 9
		}
		return r, nil
	})
	want := byte(7)
	f.executor = probeFunc(func(_ context.Context, _ Destination, data []byte) (string, error) {
		if len(data) != 1 || data[0] != want {
			return "", ErrDenied
		}
		return "1.0.0", nil
	})
	_, e := f.Use(ctx, f.id, u)
	check(t, e)
	want = 9
	_, e = f.Use(ctx, secondAgent, v)
	check(t, e)
	want = 7
	u.RequestID = "again"
	_, e = f.Use(ctx, f.id, u)
	check(t, e)
}
func TestRestoreRequiresCutCoverage(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.pilot(t)
	m, e := f.Manifest(ctx)
	check(t, e)
	m.IncludesCuts = false
	b, e := Restore(ctx, f.db, f.mem, f.now, Connectors{}, controlPlane{m})
	if b != nil || e != ErrUnavailable {
		t.Fatal("accepted a manifest with unknown cut coverage")
	}
}
func TestAuditReopenBlocksDispatchWithoutRowFault(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	// A damaged checkpoint leaves the event rows and their triggers untouched.
	_, e := f.db.Exec("UPDATE access_chain SET tip='changed'")
	check(t, e)
	b := NewWithConnectors(f.db, f.mem, f.now, Connectors{Executor: exampleProbe{}})
	if b.startupErr == nil {
		t.Fatal("checkpoint damage missed")
	}
	var n int
	check(t, f.db.Get(&n, "SELECT count(*) FROM access_audit_fault"))
	if n != 0 {
		t.Fatal("row fault masks startup guard")
	}
	if _, e = b.Use(ctx, f.id, u); e != ErrUnavailable {
		t.Fatal("reopened dispatcher bypassed quarantine")
	}
}
