package access

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"openpoet/internal/database"
	"os"
	"strings"
	"testing"
)

const invented = "invented-opaque-test-marker"

type testReceiver struct {
	unsafe, broken, consumed bool
	calls                    int
}

func (r *testReceiver) Verify(_ context.Context, d Destination) error {
	if r.unsafe || d.Account != "account" {
		return errors.New(invented)
	}
	return nil
}
func (r *testReceiver) Deliver(ctx context.Context, d Destination, id string, in io.Reader) (DeliveryProof, error) {
	r.calls++
	data, err := io.ReadAll(in)
	defer clear(data)
	if r.broken || err != nil || !bytes.Equal(data, []byte(invented)) {
		return DeliveryProof{}, errors.New(invented)
	}
	return DeliveryProof{true, r.consumed}, nil
}
func TestPrivateDelivery(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	g := f.g
	g.Operation, g.Delivery = "service.deliver", "isolated"
	check(t, f.Enroll(ctx, Enrollment{Permissions: []Permission{{"worker", "tool", g.Operation}, {"bridge", "tool", g.Operation}}}))
	expect(t, f.Grant(ctx, "owner", g), ErrDenied)
	expect(t, f.BindDelivery(ctx, "owner", "tool", g.Credential, "changed", "profile", "work"), ErrDenied)
	check(t, f.BindDelivery(ctx, "owner", "tool", g.Credential, "v1", "profile", "work"))
	check(t, f.Grant(ctx, "owner", g))
	expect(t, f.Capture(ctx, "worker", g.Credential, strings.NewReader(invented)), ErrDenied)
	expect(t, f.Capture(ctx, "owner", g.Credential, strings.NewReader(strings.Repeat("x", 65537))), ErrDenied)
	check(t, f.Capture(ctx, "owner", g.Credential, strings.NewReader(invented)))
	receiver := &testReceiver{unsafe: true}
	f.receiver = receiver
	run := func(id, state string, want error) Receipt {
		t.Helper()
		r, e := f.Use(ctx, f.id, Use{g.Scope, g.ID, id})
		expect(t, e, want)
		if r.State != state || r.Result != "" {
			t.Fatal("wrong delivery outcome")
		}
		return r
	}
	run("unsafe", "failed", ErrDenied)
	if receiver.calls != 0 {
		t.Fatal("observable receiver")
	}
	receiver.unsafe = false
	receiver.broken = true
	run("transport", "indeterminate", ErrUnavailable)
	receiver.broken = false
	run("transport", "indeterminate", nil)
	first := run("first", "delivered", nil)
	receiver.consumed = true
	last := run("second", "completed", nil)
	check(t, f.db.Close())
	db, err := database.New(f.path)
	check(t, err)
	f.db = db
	if run("second", "completed", nil) != last || receiver.calls != 3 {
		t.Fatal("delivery repeated")
	}
	for id, want := range map[string]bool{first.ID: false, last.ID: true} {
		var got bool
		check(t, db.Get(&got, "SELECT consumed FROM access_deliveries WHERE received=1 AND version=2 AND use_id=?", id))
		if got != want {
			t.Fatal("receipt mismatch")
		}
	}
	events, err := f.History(ctx, "owner", 0)
	check(t, err)
	data, err := json.Marshal(events)
	check(t, err)
	if bytes.Contains(data, []byte(invented)) || !bytes.Contains(data, []byte("captured")) {
		t.Fatal("unsafe or incomplete history")
	}
	_, err = f.Revoke(ctx, "owner", g.ID)
	check(t, err)
	blocked, err := db.ManagedSources(ctx, g.Project)
	check(t, err)
	if !blocked.Contains("Playwright-work") {
		t.Fatal("legacy source reenabled")
	}
	_, err = db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	check(t, err)
	data, err = os.ReadFile(f.path)
	check(t, err)
	if bytes.Contains(data, []byte(invented)) {
		t.Fatal("material in sqlite")
	}
}
func (*testReceiver) Recycle(context.Context, Destination, string) error { return nil }
