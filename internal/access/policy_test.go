package access

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"openpoet/internal/database"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func expect(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, expected %v", err, want)
	}
}
func project(t *testing.T, db *database.DB, login string) int64 {
	t.Helper()
	p := database.Project{Name: "sample-" + login, Type: "remote", Path: "/home/dev", SSHHost: sql.NullString{String: "192.0.2.1", Valid: true}, SSHPort: sql.NullInt64{Int64: 22, Valid: true}, SSHUser: sql.NullString{String: login, Valid: true}}
	check(t, db.CreateProject(t.Context(), &p))
	return p.ID
}

type fixture struct {
	*Broker
	id    Identity
	g     Grant
	dest  Destination
	path  string
	clock time.Time
	mem   *MemoryVault
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{path: filepath.Join(t.TempDir(), "synthetic.db"), clock: time.Unix(1700000000, 0), mem: &MemoryVault{}}
	db, err := database.New(f.path)
	check(t, err)
	f.Broker = New(db, f.mem, func() time.Time { return f.clock })
	t.Cleanup(func() { f.db.Close() })
	f.guard = emptyLabHost{}
	p := project(t, db, "dev")
	f.id = Identity{"worker", "bridge", "first"}
	f.g = Grant{Scope: Scope{p, "tool", "codex.version", "compatibility"}, ID: "grant", Consumer: "worker", Client: "bridge", Credential: "credential", Delivery: "mediated"}
	f.dest = Destination{Host: "host", Target: "target", Address: "192.0.2.1", Account: "account", Login: "dev", Service: "tool", Executor: "probe", Revision: "v1", OS: "linux", Environment: "dev", Owner: "owner", Pin: "test-pin", Project: p, Port: 22}
	e := Enrollment{
		Destinations: []Destination{f.dest},
		Bindings:     []Binding{{f.id, p}, {Identity{"worker", "bridge", "second"}, p}},
		Credentials:  []Credential{{"credential", "owner", "account", "ssh", "dev", "v1", nil}},
		Permissions:  []Permission{{"worker", "tool", "codex.version"}, {"bridge", "tool", "codex.version"}},
	}
	for _, v := range [][2]string{{"laptop", "device"}, {"desktop", "device"}, {"owner", "owner"}, {"worker", "agent"}, {"bridge", "client"}, {"first", "session"}, {"second", "session"}, {"operator", "operator"}, {"outsider", "agent"}} {
		e.Principals = append(e.Principals, Principal{v[0], v[1], "example.com", v[0]})
	}
	check(t, f.Enroll(t.Context(), e))
	check(t, f.BindDevice(t.Context(), "owner", "first", "laptop"))
	check(t, f.BindDevice(t.Context(), "owner", "second", "desktop"))
	return f
}
func TestInventoryAtomic(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	d := f.dest
	d.Login = "another"
	d.Account = "another"
	d.Service = "other"
	d.Project = project(t, f.db, d.Login)
	check(t, f.Enroll(ctx, Enrollment{Destinations: []Destination{d}}))
	d.Pin = "changed"
	expect(t, f.Enroll(ctx, Enrollment{Principals: []Principal{{"partial", "agent", "example.com", "partial"}}, Destinations: []Destination{d}}), ErrConflict)
	var n int
	check(t, f.db.Get(&n, "SELECT count(*) FROM access_principals WHERE id='partial'"))
	if n != 0 {
		t.Fatal("partial enrollment")
	}
	// A dashboard read must still work while the sole writer is occupied.
	tx, err := f.db.Beginx()
	check(t, err)
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	list, err := f.Inventory(ctx, "owner")
	check(t, err)
	if len(list) != 2 || list[0].Target != list[1].Target || list[0].Account == list[1].Account {
		t.Fatal("account collision")
	}
	list, err = f.Inventory(ctx, "worker")
	check(t, err)
	if len(list) != 0 {
		t.Fatal("owner filter")
	}
}
func TestNoImplicitGrant(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	probe := func(i Identity, s Scope) error {
		return f.write(ctx, func(tx *sqlx.Tx) error { _, err := f.authorize(ctx, tx, i, "grant", s); return err })
	}
	expect(t, probe(f.id, f.g.Scope), ErrDenied)
	expect(t, f.Grant(ctx, "worker", f.g), ErrDenied)
	g := f.g
	g.Operation = "shell"
	expect(t, f.Grant(ctx, "owner", g), ErrDenied)
	check(t, f.Grant(ctx, "owner", f.g))
	f.clock = f.clock.AddDate(5, 0, 0)
	check(t, probe(f.id, f.g.Scope))
	for _, s := range []Scope{{}, {f.g.Project, "tool", "shell", "compatibility"}, {f.g.Project, "tool", "codex.version", "other"}} {
		expect(t, probe(f.id, s), ErrDenied)
	}
	expect(t, probe(Identity{"outsider", "bridge", "first"}, f.g.Scope), ErrDenied)
	_, err := f.db.Exec("UPDATE access_versions SET expires_at=?", f.clock.Unix())
	check(t, err)
	expect(t, probe(f.id, f.g.Scope), ErrRenew)
	_, err = f.db.Exec("UPDATE access_targets SET verified_key='changed'")
	check(t, err)
	expect(t, probe(f.id, f.g.Scope), ErrDenied)
}
func TestVaultUnavailableAndRestored(t *testing.T) {
	v := &MemoryVault{}
	var borrowed []byte
	cb := func(p []byte) error { borrowed = p; return nil }
	expect(t, v.With(t.Context(), "v1", cb), ErrUnavailable)
	check(t, v.Put("v1", []byte{42}))
	check(t, v.With(t.Context(), "v1", cb))
	if len(borrowed) != 1 || borrowed[0] != 0 {
		t.Fatal("borrowed bytes were not cleared")
	}
	v.Forget("v1")
	expect(t, v.With(t.Context(), "v1", cb), ErrUnavailable)
}

type spyVault struct{ calls int }

func (v *spyVault) With(context.Context, string, func([]byte) error) error {
	v.calls++
	return ErrUnavailable
}
func TestChecksNeverResolveMaterial(t *testing.T) {
	f := setup(t)
	v := &spyVault{}
	f.vault = v
	check(t, f.Grant(t.Context(), "owner", f.g))
	check(t, f.Check(t.Context(), f.id, f.g.ID, f.g.Scope))
	_, err := f.db.Exec("DELETE FROM access_permissions WHERE principal='bridge'")
	check(t, err)
	expect(t, f.Check(t.Context(), f.id, f.g.ID, f.g.Scope), ErrDenied)
	var count int
	check(t, f.db.Get(&count, "SELECT count(*) FROM access_events WHERE kind='preview_denied'"))
	if count != 1 || v.calls != 0 {
		t.Fatal("preview leaked or was not audited")
	}
}
