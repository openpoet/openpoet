package access

import (
	"openpoet/internal/database"
	"path/filepath"
	"testing"
)

func TestAccessReviewSeqReuse(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.pilot(t)
	path := filepath.Join(t.TempDir(), "s.db")
	_, e := f.db.Exec("VACUUM INTO ?", path)
	check(t, e)
	for range 20 {
		check(t, f.Check(ctx, f.id, u.GrantID, u.Scope))
	}
	h, _ := f.History(ctx, "owner", 0)
	cursor := h[len(h)-1].Seq
	m, e := f.Manifest(ctx)
	check(t, e)
	db, e := database.New(path)
	check(t, e)
	defer db.Close()
	b, e := Restore(ctx, db, f.mem, f.now, Connectors{}, controlPlane{m})
	check(t, e)
	_, e = b.Revoke(ctx, "owner", u.GrantID)
	check(t, e)
	h2, e := b.History(ctx, "owner", cursor)
	all, _ := b.History(ctx, "owner", 0)
	if e != ErrCursor || len(h2) != 0 || all[len(all)-1].Seq <= cursor {
		t.Fatal("restored cursor reused")
	}
}
