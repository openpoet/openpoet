package access

import (
	"context"
	"errors"
	"testing"
)

type revokingVault struct {
	*MemoryVault
	revoke func()
}

func (v revokingVault) With(ctx context.Context, ref string, fn func([]byte) error) error {
	v.revoke()
	return v.MemoryVault.With(context.WithoutCancel(ctx), ref, fn)
}
func TestAccessReviewRevokeBeforeDelivery(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	g := f.isolated(t)
	rc := &ignoringReceiver{}
	f.receiver = rc
	f.vault = revokingVault{f.mem, func() { f.Revoke(ctx, "owner", g.ID) }}
	r, e := f.Use(ctx, f.id, Use{g.Scope, g.ID, "a"})
	if r.State != "stopped" || rc.calls != 0 || !errors.Is(e, ErrDenied) {
		t.Fatal("stopped before dispatch")
	}
}
