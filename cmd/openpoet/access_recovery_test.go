package main

import (
	"openpoet/internal/database"
	"path/filepath"
	"testing"
)

func TestAccessReviewMigrationFailure(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lab.db")
	d, e := database.New(p)
	if e != nil {
		t.Fatal(e)
	}
	_, e = d.Exec("UPDATE schema_version SET version=107; INSERT INTO access_incidents VALUES('sample','test','test',1)")
	if e != nil {
		t.Fatal(e)
	}
	d.Close()
	db, e := initDatabase(p)
	if db != nil {
		db.Close()
	}
	if e == nil {
		t.Fatal("database replaced")
	}
	d, e = database.OpenExisting(p)
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	var n int
	if d.Get(&n, "SELECT count(*) FROM access_incidents") != nil || n != 1 {
		t.Fatal("state lost")
	}
}
