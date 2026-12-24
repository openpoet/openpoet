package access

import (
	"testing"
)

func TestAccessReviewDeclineAndDeliveryChange(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	r := Request{f.g.Scope, f.g.Credential, "mediated"}
	d, e := f.Request(ctx, f.id, r)
	check(t, e)
	check(t, f.Decide(ctx, "owner", d.ID, false))
	d2, _ := f.Request(ctx, f.id, r)
	if d2.State != "declined" {
		t.Fatal("expected refusal")
	}
	check(t, f.Decide(ctx, "owner", d.ID, true))

}
