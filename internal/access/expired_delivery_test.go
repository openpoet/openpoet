package access

import (
	"testing"
	"time"
)

func TestExpiredDeliveryAllowsExclusiveRefresh(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	g := f.isolated(t)
	_, e := f.db.Exec("UPDATE access_credentials SET provider='google-workload'; UPDATE access_versions SET expires_at=1")
	check(t, e)
	issuer := &exclusiveIssuer{f: f}
	receiver := &recipientProbe{}
	f.refresh = issuer
	f.receiver = receiver
	_, e = f.Use(ctx, f.id, Use{g.Scope, g.ID, "first"})
	check(t, e)
	f.clock = f.clock.Add(time.Hour)
	_, e = f.Use(ctx, f.id, Use{g.Scope, g.ID, "next"})
	check(t, e)
	if issuer.generation != 2 || receiver.received != 2 {
		t.Fatal("expired delivery blocked reissue")
	}
	// Expiration only releases issuance. Both disposals still require receipts.
	n, e := f.Revoke(ctx, "owner", g.ID)
	check(t, e)
	if n != 2 || receiver.recycled != 2 {
		t.Fatal("expired delivery lost recall")
	}
}
