package access

import (
	"context"
	"testing"
)

func TestAccessReviewReplayAfterPrune(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	n := 0
	f.executor = probeFunc(func(context.Context, Destination, []byte) (string, error) { n++; return "1.0.0", nil })
	r, e := f.Use(ctx, f.id, u)
	check(t, e)
	again, e := f.Use(ctx, f.id, u)
	check(t, e)
	if r != again {
		t.Fatal("duplicate receipt")
	}
	a := n
	f.clock = f.clock.AddDate(0, 0, 91)
	check(t, f.Prune(ctx))
	_, e = f.Use(ctx, f.id, u)
	expect(t, e, ErrConflict)
	if a != 1 || n != 1 {
		t.Fatal("repeated after prune")
	}
}
