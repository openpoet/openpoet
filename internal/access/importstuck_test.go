package access

import (
	"strings"
	"testing"
)

func TestAccessReviewImportStuck(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	p := ImportPlan{"src", "ssh", "credential", "tool"}
	d := &inventedDriver{staged: map[string]bool{}, consumed: map[string]bool{}, fail: "verify"}
	old, e := f.Rehearse(ctx, "owner", p, d)
	check(t, f.Capture(ctx, "owner", "credential", strings.NewReader(invented)))
	d.fail = ""
	next, e2 := f.Rehearse(ctx, "owner", p, d)
	again, e3 := f.Rehearse(ctx, "owner", p, d)
	expect(t, e, ErrDenied)
	check(t, e2)
	check(t, e3)
	if next.ID == old.ID || again != next || len(d.consumed) != 1 {
		t.Fatal("replan was not idempotent")
	}
}
