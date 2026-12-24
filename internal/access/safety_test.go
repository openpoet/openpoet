package access

import "testing"

func TestEmergencyWithBrokenAudit(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	g := f.isolated(t)
	rc := &ignoringReceiver{ack: true}
	f.receiver = rc
	_, err := f.Use(ctx, f.id, Use{g.Scope, g.ID, "first"})
	check(t, err)
	_, err = f.db.Exec("UPDATE access_events SET purpose='modified' WHERE seq=1")
	check(t, err)
	if _, err = f.Use(ctx, f.id, Use{g.Scope, g.ID, "second"}); err == nil {
		t.Error("dispatch despite tampering")
	}
	b := NewWithConnectors(f.db, f.mem, f.now, Connectors{Receiver: rc})
	if b.startupErr == nil {
		t.Fatal("tampering missed")
	}
	n, e := b.Revoke(ctx, "owner", g.ID)
	check(t, e)
	if n != 0 || rc.recycled != 1 {
		t.Fatal("discard blocked")
	}
	var revoked int
	check(t, f.db.Get(&revoked, "SELECT count(*) FROM access_grants WHERE revoked_at IS NOT NULL"))
	if revoked != 1 {
		t.Fatal("lost revocation")
	}
	if New(f.db, f.mem, f.now).startupErr == nil {
		t.Fatal("tamper marker cleared")
	}
}

// The receiver might have accepted an input just before a crash. Even
// in quarantine, interrupted dispatch must not strand a recall forever.
func TestRecallInterruptedInQuarantine(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	g := f.isolated(t)
	rc := &ignoringReceiver{ack: true}
	f.receiver = rc
	_, e := f.Use(ctx, f.id, Use{g.Scope, g.ID, "before-crash"})
	check(t, e)
	_, e = f.db.Exec("DELETE FROM access_receipts;DELETE FROM access_deliveries;UPDATE access_uses SET state='running';UPDATE access_events SET purpose='modified' WHERE seq=1")
	check(t, e)
	b := NewWithConnectors(f.db, f.mem, f.now, Connectors{Receiver: rc})
	if b.startupErr == nil {
		t.Fatal("missing quarantine")
	}
	n, e := b.Revoke(ctx, "owner", g.ID)
	check(t, e)
	if n != 0 || rc.recycled != 1 {
		t.Fatal("quarantine stranded interrupted dispatch")
	}
}
