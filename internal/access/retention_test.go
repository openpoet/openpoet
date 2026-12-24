package access

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"openpoet/internal/database"
)

func TestRetentionPreservesPolicy(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	start := f.clock
	u := f.pilot(t)
	f.executor = exampleProbe{}
	_, err := f.Use(ctx, f.id, u)
	check(t, err)
	g := f.g
	g.ID = "another"
	g.Purpose = "other"
	check(t, f.Grant(ctx, "owner", g))
	_, err = f.Revoke(ctx, "owner", g.ID)
	check(t, err)
	count := func(query string) int64 { t.Helper(); var n int64; check(t, f.db.Get(&n, query)); return n }
	high := count("SELECT max(seq) FROM access_events")
	total := count("SELECT count(*) FROM access_events")
	f.clock = start.Add(90 * 24 * time.Hour)
	check(t, f.Prune(ctx))
	if count("SELECT count(*) FROM access_events") != total {
		t.Fatal("pruned too early")
	}
	f.clock = f.clock.Add(time.Second)
	for range 2 {
		check(t, f.Prune(ctx))
	}
	if count("SELECT sum(total) FROM access_daily_totals") != total || count("SELECT count(*) FROM pragma_table_info('access_daily_totals')") != 3 {
		t.Fatal("unsafe or duplicate aggregate")
	}
	for _, table := range []string{"access_events", "access_uses", "access_receipts", "access_requests"} {
		if count("SELECT count(*) FROM "+table) != 0 {
			t.Fatal("stale detail", table)
		}
	}
	check(t, f.Check(ctx, f.id, u.GrantID, u.Scope))
	expect(t, f.Check(ctx, f.id, g.ID, g.Scope), ErrDenied)
	events, err := f.History(ctx, "owner", high)
	check(t, err)
	if len(events) != 2 {
		t.Fatal("lost audit cursor")
	}
	f.clock = start.AddDate(1, 0, 1)
	check(t, f.Prune(ctx))
	if count("SELECT count(*) FROM access_daily_totals WHERE kind='completed'") != 0 {
		t.Fatal("expired totals")
	}
	check(t, f.Check(ctx, f.id, u.GrantID, u.Scope))
	expect(t, f.Check(ctx, f.id, g.ID, g.Scope), ErrDenied)
	f.clock = start
	expect(t, f.Prune(ctx), ErrConflict)
}

type controlPlane struct{ manifest RecoveryManifest }

func (s controlPlane) Current(context.Context) (RecoveryManifest, error) { return s.manifest, nil }
func TestOfflineRestore(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	g := f.g
	g.ID = "kept"
	g.Purpose = "another"
	check(t, f.Grant(ctx, "owner", g))
	_, err := f.db.Exec("INSERT INTO access_uses VALUES('lost',?,'worker','bridge','first','intent',1,1,?,'running')", u.GrantID, f.clock.Unix())
	check(t, err)
	path := filepath.Join(t.TempDir(), "snapshot.db")
	_, err = f.db.Exec("VACUUM INTO ?", path)
	check(t, err)
	_, err = f.Revoke(ctx, "owner", u.GrantID)
	check(t, err)
	m, err := f.Manifest(ctx)
	check(t, err)
	db, err := database.New(path)
	check(t, err)
	defer db.Close()
	restore := func(a RecoveryState) (*Broker, error) { return Restore(ctx, db, f.mem, f.now, Connectors{}, a) }
	_, err = restore(nil)
	expect(t, err, ErrDenied)
	_, err = restore(controlPlane{})
	expect(t, err, ErrUnavailable)
	b, err := restore(controlPlane{m})
	check(t, err)
	expect(t, b.Check(ctx, f.id, g.ID, g.Scope), ErrDenied)
	_, err = db.Exec("UPDATE access_bindings SET enabled=1")
	check(t, err)
	check(t, b.Check(ctx, f.id, g.ID, g.Scope))
	expect(t, b.Check(ctx, f.id, u.GrantID, u.Scope), ErrDenied)
	var state string
	check(t, db.Get(&state, "SELECT state FROM access_uses JOIN access_receipts ON use_id=id WHERE id='lost'"))
	if state != "indeterminate" {
		t.Fatal("lost use replayed")
	}
	m.ActiveHandles["credential"] = "rotated"
	b, err = restore(controlPlane{m})
	check(t, err)
	_, err = db.Exec("UPDATE access_bindings SET enabled=1")
	check(t, err)
	expect(t, b.Check(ctx, f.id, g.ID, g.Scope), ErrDenied)
}
