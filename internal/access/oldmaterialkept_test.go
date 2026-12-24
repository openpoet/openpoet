package access

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestAccessReviewOldMaterialKept(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	for range 3 {
		check(t, f.Capture(ctx, "owner", "credential", strings.NewReader(invented)))
	}
	_, e := f.Revoke(ctx, "owner", u.GrantID)
	check(t, e)
	check(t, f.Prune(ctx))
	if len(f.mem.data) != 1 {
		t.Fatal("superseded material retained")
	}
}

func TestMaintenancePinsActiveMaterial(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	_, err := f.db.Exec("INSERT INTO access_uses VALUES('busy',?,'worker','bridge','first','id',1,1,?,'running')", u.GrantID, f.clock.Unix())
	check(t, err)
	check(t, f.Capture(ctx, "owner", "credential", strings.NewReader(invented)))
	check(t, f.Prune(ctx))
	if len(f.mem.data) != 2 {
		t.Fatal("retired live material")
	}
	worker, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); f.RunMaintenance(worker, 10*time.Millisecond, nil) }()
	defer func() { cancel(); <-done }()
	_, err = f.db.Exec("UPDATE access_uses SET state='completed' WHERE id='busy'")
	check(t, err)
	limit := time.Now().Add(4 * time.Second)
	for time.Now().Before(limit) {
		f.mem.mu.Lock()
		n := len(f.mem.data)
		f.mem.mu.Unlock()
		if n == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("worker did not retire unused version")
}
