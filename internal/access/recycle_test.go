package access

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

type ignoringReceiver struct {
	recycled int
	ack      bool
	revoke   func()
	calls    int
}

func (r *ignoringReceiver) Verify(context.Context, Destination) error { return nil }
func (r *ignoringReceiver) Deliver(_ context.Context, _ Destination, _ string, in io.Reader) (DeliveryProof, error) {
	r.calls++
	io.ReadAll(in)
	if r.revoke != nil {
		r.revoke()
	}
	return DeliveryProof{true, false}, nil
}
func (f *fixture) isolated(t *testing.T) Grant {
	g := f.g
	g.Operation, g.Delivery = "service.deliver", "isolated"
	ctx := t.Context()
	check(t, f.Enroll(ctx, Enrollment{Permissions: []Permission{{"worker", "tool", g.Operation}, {"bridge", "tool", g.Operation}}}))
	check(t, f.BindDelivery(ctx, "owner", "tool", g.Credential, "v1", "mcp", "x"))
	check(t, f.Grant(ctx, "owner", g))
	check(t, f.Capture(ctx, "owner", g.Credential, strings.NewReader(invented)))
	return g
}
func TestAccessReviewRevokeAfterDelivery(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	g := f.isolated(t)
	rc := &ignoringReceiver{}
	f.receiver = rc
	r, e := f.Use(ctx, f.id, Use{g.Scope, g.ID, "a"})
	n, e2 := f.Revoke(ctx, "owner", g.ID)
	rows, _ := f.List(ctx, "owner", Identity{})
	check(t, e)
	check(t, e2)
	if r.State != "delivered" || n != 1 || rows[0].State != "stopping" || rc.recycled != 1 {
		t.Fatal("missing discard confirmation")
	}
	rc.ack = true
	n, e = f.Revoke(ctx, "owner", g.ID)
	check(t, e)
	if n != 0 || rc.recycled != 2 {
		t.Fatal("discard still pending")
	}
	n, e = f.Revoke(ctx, "owner", g.ID)
	check(t, e)
	if n != 0 || rc.recycled != 2 {
		t.Fatal("discard replayed")
	}
}
func TestAccessReviewRevokeDuringDelivery(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	g := f.isolated(t)
	rc := &ignoringReceiver{revoke: func() { f.Revoke(ctx, "owner", g.ID) }}
	f.receiver = rc
	r, e := f.Use(ctx, f.id, Use{g.Scope, g.ID, "a"})
	var received int
	check(t, f.db.Get(&received, "SELECT received FROM access_deliveries WHERE use_id=?", r.ID))
	var kinds []string
	check(t, f.db.Select(&kinds, "SELECT kind FROM access_events WHERE use_id=?", r.ID))
	if r.State != "delivered" || received != 1 || rc.recycled != 1 || len(kinds) == 0 || !errors.Is(e, ErrDenied) {
		t.Fatal("lost delivery evidence")
	}
}

func (r *ignoringReceiver) Recycle(context.Context, Destination, string) error {
	r.recycled++
	if !r.ack {
		return ErrUnavailable
	}
	return nil
}
