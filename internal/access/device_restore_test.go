package access

import (
	"openpoet/internal/database"
	"path/filepath"
	"testing"
)

func TestDeviceCutRestored(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.pilot(t)
	path := filepath.Join(t.TempDir(), "backup.db")
	_, e := f.db.Exec("VACUUM INTO ?", path)
	check(t, e)
	_, e = f.Cut(ctx, "owner", Cut{"device", "laptop", "lost_device"})
	check(t, e)
	seen := func(b *Broker) bool {
		events, e := b.History(ctx, "owner", 0)
		check(t, e)
		for _, ev := range events {
			if ev.Kind == "device_cut" && ev.Target == "laptop" && ev.Purpose == "lost_device" {
				return true
			}
		}
		return false
	}
	if !seen(f.Broker) {
		t.Error("invisible device cut")
	}
	m, e := f.Manifest(ctx)
	check(t, e)
	db, e := database.New(path)
	check(t, e)
	defer db.Close()
	b, e := Restore(ctx, db, f.mem, f.now, Connectors{}, controlPlane{m})
	check(t, e)
	if !seen(b) {
		t.Error("cut missing on restore")
	}
	check(t, b.Enroll(ctx, Enrollment{Principals: []Principal{{"third", "session", "example.com", "third"}}, Bindings: []Binding{{Identity{"worker", "bridge", "third"}, f.g.Project}}}))
	expect(t, b.BindDevice(ctx, "owner", "third", "laptop"), ErrDenied)
}
