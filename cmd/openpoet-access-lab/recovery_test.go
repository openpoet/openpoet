package main

import (
	"encoding/json"
	"openpoet/internal/database"
	"path/filepath"
	"testing"

	"openpoet/internal/access"
)

func TestIndependentRecord(t *testing.T) {
	ctx := t.Context()
	lab, err := access.NewLab(ctx)
	check(t, err)
	defer lab.Close()
	r := new(controlRecord)
	if _, err = r.Current(ctx); err == nil {
		t.Fatal("empty recovery record accepted")
	}
	check(t, r.checkpoint(ctx, lab.Broker, false, nil))
	old := r.latest
	d, err := lab.Request(ctx, lab.Session, lab.RequestData)
	check(t, err)
	check(t, r.checkpoint(ctx, lab.Broker, false, func() error { return lab.Decide(ctx, "owner", d.ID, true) }))
	m, err := r.Current(ctx)
	check(t, err)
	if len(m.Grants) != 1 {
		t.Fatal("missing grant")
	}
	delete(m.Grants, d.ID)
	m, err = r.Current(ctx)
	check(t, err)
	if len(m.Grants) != 1 {
		t.Fatal("mutable controller state")
	}
	valid := r.latest
	r.latest = old
	if _, err = r.Current(ctx); err == nil {
		t.Fatal("rollback accepted")
	}
	r.latest = valid
	r.offline = true
	if r.checkpoint(ctx, lab.Broker, false, func() error { t.Fatal("approved offline"); return nil }) == nil {
		t.Fatal("offline check passed")
	}
	if r.checkpoint(ctx, lab.Broker, true, func() error { _, e := lab.Revoke(ctx, "owner", d.ID); return e }) == nil {
		t.Fatal("unconfirmed cut acknowledged")
	}
	if lab.Check(ctx, lab.Session, d.ID, lab.RequestData.Scope) != access.ErrDenied {
		t.Fatal("offline cut did not take effect")
	}
	r.offline = false
	if _, err = r.Current(ctx); err == nil {
		t.Fatal("uncertain record trusted after reconnect")
	}
}

func TestControlRegression(t *testing.T) {
	cut := access.CutState{Scope: "device", Target: "laptop"}
	old := access.RecoveryManifest{IncludesCuts: true, HighWater: 5, Grants: map[string]access.GrantState{"g": {Revision: 2, RevokedAt: 3}}, ActiveHandles: map[string]string{}, Intents: []string{"operation"}, Cuts: []access.CutState{cut}}
	if !advances(old, old) {
		t.Fatal("unchanged control state refused")
	}
	for _, remove := range []func(*access.RecoveryManifest){
		func(m *access.RecoveryManifest) { m.HighWater-- },
		func(m *access.RecoveryManifest) { m.Grants["g"] = access.GrantState{Revision: 3} },
		func(m *access.RecoveryManifest) { m.Cuts = nil },
		func(m *access.RecoveryManifest) { m.IncludesCuts = false },
		func(m *access.RecoveryManifest) { m.Intents = nil },
	} {
		data, err := json.Marshal(old)
		check(t, err)
		var next access.RecoveryManifest
		check(t, json.Unmarshal(data, &next))
		remove(&next)
		if advances(old, next) {
			t.Fatal("lost security state")
		}
	}
}

func TestOfflineCopy(t *testing.T) {
	ctx := t.Context()
	db, err := database.New(filepath.Join(t.TempDir(), "source.db"))
	check(t, err)
	b := access.New(db, nil, nil)
	r := new(controlRecord)
	check(t, r.checkpoint(ctx, b, false, nil))
	copy, err := snapshot(db)
	check(t, err)
	check(t, db.Close())
	inspected := 0
	inspect := func(*database.DB, *access.Broker) error { inspected++; return nil }
	check(t, copy.restore(ctx, r, inspect))
	if copy.restore(ctx, new(controlRecord), inspect) == nil {
		t.Fatal("missing authority accepted")
	}
	copy.image[0] ^= 1
	if copy.restore(ctx, r, inspect) == nil || inspected != 1 {
		t.Fatal("damaged backup accepted")
	}
}
