package access

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"openpoet/internal/database"
)

type probeFunc func(context.Context, Destination, []byte) (string, error)

func (f probeFunc) Probe(ctx context.Context, d Destination, p []byte) (string, error) {
	return f(ctx, d, p)
}
func (f *fixture) pilot(t *testing.T) Use {
	t.Helper()
	ctx := t.Context()
	r := Request{f.g.Scope, f.g.Credential, "mediated"}
	d, err := f.Request(ctx, f.id, r)
	check(t, err)
	dup, err := f.Request(ctx, f.id, r)
	check(t, err)
	if d != dup || d.State != "pending" {
		t.Fatal("request dedupe")
	}
	expect(t, f.Decide(ctx, "worker", d.ID, true), ErrDenied)
	check(t, f.Decide(ctx, "owner", d.ID, true))
	rows, err := f.List(ctx, "owner", Identity{})
	check(t, err)
	if len(rows) != 1 || rows[0].State != "approved" {
		t.Fatal("owner view")
	}
	check(t, f.mem.Put("v1", []byte{42}))
	return Use{f.g.Scope, d.ID, "intent"}
}
func TestUseAfterRestart(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	_, err := f.db.Exec("INSERT INTO access_uses VALUES('interrupted',?,'worker','bridge','first','other',1,1,?,'running')", u.GrantID, f.clock.Unix())
	check(t, err)
	check(t, f.db.Close())
	db, err := database.New(f.path)
	check(t, err)
	f.Broker = New(db, f.mem, func() time.Time { return f.clock })
	lost, e := f.Receipt(ctx, f.id, "interrupted")
	check(t, e)
	if lost.State != "indeterminate" {
		t.Fatal("missing restart reconciliation")
	}
	var n atomic.Int32
	f.executor = probeFunc(func(context.Context, Destination, []byte) (string, error) { n.Add(1); return "1.2.3", nil })
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			r, e := f.Use(ctx, f.id, u)
			if e != nil || r.ID == "" {
				t.Error("concurrent request", e)
			}
		})
	}
	wg.Wait()
	i := f.id
	i.Session = "second"
	d, err := f.Request(ctx, i, Request{f.g.Scope, f.g.Credential, "mediated"})
	check(t, err)
	if d.ID != u.GrantID || d.State != "approved" {
		t.Fatal("asked for consent again")
	}
	r, err := f.Use(ctx, i, u)
	check(t, err)
	if n.Load() != 1 || r.Result != "1.2.3" {
		t.Fatal("wrong use count")
	}
	original, err := f.Receipt(ctx, f.id, r.ID)
	check(t, err)
	if original != r {
		t.Fatal("receipt changed on reconnect")
	}
	receipt, err := f.Receipt(ctx, i, r.ID)
	check(t, err)
	if receipt != r {
		t.Fatal("receipt mismatch")
	}
	events, err := f.History(ctx, "owner", 0)
	check(t, err)
	if len(events) != 6 {
		t.Fatalf("events %d", len(events))
	}
}
func TestEmergencyRevocation(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	_, err := f.Revoke(ctx, "operator", u.GrantID)
	expect(t, err, ErrDenied)
	check(t, f.Enroll(ctx, Enrollment{Permissions: []Permission{{"operator", "tool", "emergency.revoke"}}}))
	// Hold the executor until the pending count has been observed. The
	// cancellation itself is not evidence that the executor has returned.
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	started := make(chan struct{})
	f.executor = probeFunc(func(ctx context.Context, d Destination, p []byte) (string, error) {
		close(started)
		<-ctx.Done()
		<-release
		return "", ctx.Err()
	})
	done := make(chan error, 1)
	go func() { _, e := f.Use(ctx, f.id, u); done <- e }()
	select {
	case <-started:
	case e := <-done:
		t.Fatal(e)
	case <-time.After(5 * time.Second):
		t.Fatal("start timeout")
	}
	n, err := f.Revoke(ctx, "operator", u.GrantID)
	check(t, err)
	if n != 1 {
		t.Fatal("expected pending")
	}
	finish()
	select {
	case e := <-done:
		expect(t, e, ErrDenied)
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation timeout")
	}
	n, err = f.Revoke(ctx, "owner", u.GrantID)
	check(t, err)
	if n != 0 {
		t.Fatal("pending after stop")
	}
	_, err = f.Use(ctx, f.id, u)
	expect(t, err, ErrDenied)
	var count int
	check(t, f.db.Get(&count, "SELECT count(*) FROM access_revocations WHERE actor='operator' AND owner='owner'"))
	if count != 1 {
		t.Fatal("missing notice")
	}
	rows, err := f.List(ctx, "owner", Identity{})
	check(t, err)
	if len(rows) != 1 || rows[0].EmergencyActor != "operator" || rows[0].EmergencyAt != f.now().Unix() {
		t.Fatal("emergency notice missing from owner view")
	}
	rows, err = f.List(ctx, "", f.id)
	check(t, err)
	if len(rows) != 1 || rows[0].EmergencyActor != "" {
		t.Fatal("private notice exposed")
	}
}
func TestIncidentCannotAuthorize(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	check(t, f.Incident(ctx, "outsider", "browser_unavailable"))
	i := f.id
	i.Agent = "outsider"
	_, err := f.Request(ctx, i, Request{f.g.Scope, f.g.Credential, "mediated"})
	expect(t, err, ErrDenied)
	rows, err := f.List(ctx, "", i)
	check(t, err)
	if len(rows) > 0 {
		t.Fatal("incident leaked grants")
	}
	var n int
	check(t, f.db.Get(&n, "SELECT (SELECT count(*) FROM access_requests)+(SELECT count(*) FROM access_uses)"))
	if n != 0 {
		t.Fatal("incident caused work")
	}
}

func TestRevokeQueuedAndOffline(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	var a authorization
	check(t, f.write(ctx, func(tx *sqlx.Tx) error {
		var err error
		a, err = f.authorize(ctx, tx, f.id, u.GrantID, u.Scope)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO access_uses VALUES('queued',?,'worker','bridge','first','intent',1,1,?,'queued')", u.GrantID, f.now().Unix())
		return err
	}))
	v := &spyVault{}
	f.vault = v
	_, err := f.db.Exec("UPDATE access_bindings SET enabled=0")
	check(t, err)
	n, err := f.Revoke(ctx, "owner", u.GrantID)
	check(t, err)
	if n != 1 {
		t.Fatal("pending use not accounted for")
	}
	_, err = f.db.Exec("UPDATE access_bindings SET enabled=1")
	check(t, err)
	r, err := f.run(ctx, f.id, a, "queued")
	expect(t, err, ErrDenied)
	if r.State != "stopped" || v.calls != 0 {
		t.Fatal("queued operation escaped revocation")
	}
	_, err = f.Use(ctx, f.id, u)
	expect(t, err, ErrDenied)
}
