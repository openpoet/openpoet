package access

import "testing"

// Local integrity checks cannot distinguish two internally consistent
// histories. Only an independently trusted checkpoint could detect rollback.
func TestAuditLocalTrustBoundary(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	_, e := f.db.Exec("CREATE TEMP TABLE saved_events AS SELECT * FROM access_events; CREATE TEMP TABLE saved_chain AS SELECT * FROM access_chain")
	check(t, e)
	check(t, f.Check(ctx, f.id, u.GrantID, u.Scope))
	_, e = f.db.Exec("DELETE FROM access_events; INSERT INTO access_events SELECT * FROM saved_events;DELETE FROM access_chain;INSERT INTO access_chain SELECT * FROM saved_chain; DELETE FROM access_audit_fault")
	check(t, e)
	check(t, New(f.db, f.mem, f.now).startupErr)
}
