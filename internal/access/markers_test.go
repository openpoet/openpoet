package access

import (
	"fmt"
	"testing"
	"time"
)

func TestBoundedControlDetail(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	f.executor = exampleProbe{}
	for i := range 4 {
		u.RequestID = fmt.Sprintf("intent-%d", i)
		_, e := f.Use(ctx, f.id, u)
		check(t, e)
	}
	for range 4 {
		_, e := f.Cut(ctx, "owner", Cut{"consumer", "worker", "requested"})
		check(t, e)
	}
	f.clock = f.clock.Add(91 * 24 * time.Hour)
	check(t, f.Prune(ctx))
	var cuts, intents int
	check(t, f.db.Get(&cuts, "SELECT count(*) FROM access_cuts"))
	check(t, f.db.Get(&intents, "SELECT count(*) FROM access_intents"))
	if cuts > 1 || intents != 0 {
		t.Errorf("old rows: cuts=%d intents=%d", cuts, intents)
	}
	// The installation's rotation scanner visits every user table by rowid.
	var fences int
	check(t, f.db.Get(&fences, "SELECT count(rowid) FROM access_replay_fences"))
	if fences != 4 {
		t.Fatal("expected one compact marker per intention")
	}
	m, e := f.Manifest(ctx)
	check(t, e)
	if len(m.Intents) != 4 {
		t.Fatal("recovery lost deduplication")
	}
	d, e := f.Request(ctx, f.id, Request{u.Scope, "credential", "mediated"})
	check(t, e)
	check(t, f.Decide(ctx, "owner", d.ID, true))
	u.GrantID = d.ID
	_, e = f.Use(ctx, f.id, u)
	expect(t, e, ErrConflict)
}

func TestIntentManifestAcrossCompaction(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	f.executor = exampleProbe{}
	_, err := f.Use(ctx, f.id, u)
	check(t, err)
	key := intentKey(f.id.Client, f.id.Agent, u.Operation, u.RequestID)
	for _, live := range []int{1, 0} {
		check(t, f.Prune(ctx))
		var n int
		check(t, f.db.Get(&n, "SELECT count(*) FROM access_intents"))
		if n != live {
			t.Fatalf("expected %d live markers, got %d", live, n)
		}
		m, err := f.Manifest(ctx)
		check(t, err)
		if len(m.Intents) != 1 || m.Intents[0] != key {
			t.Fatal("recovery key changed")
		}
		f.clock = f.clock.Add(91 * 24 * time.Hour)
	}
}
