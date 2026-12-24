package database

import (
	"github.com/jmoiron/sqlx"
	"path/filepath"
	"testing"
)

func TestAccessUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upgrade.db")
	d, err := sqlx.Connect("sqlite", path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(3000)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.SetMaxOpenConns(1)
	for _, m := range migrations {
		if m.Version > 104 {
			break
		}
		tx, err := d.Beginx()
		if err != nil {
			t.Fatal(err)
		}
		if err = m.Up(tx); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = d.Exec("CREATE TABLE schema_version(version INTEGER, applied_at TIMESTAMP); INSERT INTO schema_version(version) VALUES (104)"); err != nil {
		t.Fatal(err)
	}
	for n := range 50 {
		d.MustExec("INSERT INTO projects(name,path,type) VALUES(?,?,'local')", n, "/home/dev")
	}
	reader, err := sqlx.Connect("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	snapshot := reader.MustBegin()
	defer snapshot.Rollback()
	var n int
	if snapshot.Get(&n, "SELECT count(*) FROM projects") != nil || n != 50 {
		t.Fatal("bad snapshot")
	}
	d.MustExec("CREATE TABLE access_managed_sources(x)")
	if RunMigrations(d) == nil {
		t.Fatal("missing interruption")
	}
	if d.Get(&n, "SELECT version FROM schema_version") != nil || n != 107 {
		t.Fatal("unexpected rollback version")
	}
	if d.Get(&n, "SELECT count(*) FROM sqlite_master WHERE name IN ('access_delivery_bindings','access_deliveries')") != nil || n != 0 {
		t.Fatal("partial migration")
	}
	d.MustExec("DROP TABLE access_managed_sources")
	if err = RunMigrations(d); err != nil {
		t.Fatal(err)
	}
	if err = RunMigrations(d); err != nil {
		t.Fatal(err)
	}
	if snapshot.Get(&n, "SELECT count(*) FROM projects") != nil || n != 50 {
		t.Fatal("snapshot invalidated")
	}
	if d.Get(&n, "SELECT count(*) FROM projects") != nil || n != 50 {
		t.Fatal("lost projects")
	}
	if d.Get(&n, "PRAGMA foreign_keys") != nil || n != 1 {
		t.Fatal("foreign keys disabled")
	}
	if d.Get(&n, "SELECT count(*) FROM pragma_foreign_key_check") != nil || n != 0 {
		t.Fatal("invalid foreign key")
	}
	var count int
	if err = d.Get(&count, "SELECT count(*) FROM access_grants"); err != nil || count != 0 {
		t.Fatal("expected empty grant table", err)
	}
	var version int
	if err = d.Get(&version, "SELECT version FROM schema_version"); err != nil || version != migrations[len(migrations)-1].Version {
		t.Fatal("schema did not advance")
	}
}
