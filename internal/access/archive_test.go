package access

import "testing"

func TestArchiveAfterSchemaExtension(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	check(t, f.Grant(ctx, "owner", f.g))
	_, e := f.db.Exec("ALTER TABLE access_grants ADD COLUMN optional_hint TEXT")
	check(t, e)
	check(t, f.db.DeleteProject(ctx, f.g.Project))
	var n int
	check(t, f.db.Get(&n, "SELECT count(*) FROM access_grant_archive WHERE id='grant' AND reason='project_removed'"))
	if n != 1 {
		t.Fatal("missing archive")
	}
}
