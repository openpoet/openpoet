package database

import (
	"github.com/jmoiron/sqlx"
	"path/filepath"
	"testing"
)

func TestAccessUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upgrade.db")
	d, err := sqlx.Connect("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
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
	if err = RunMigrations(d); err != nil {
		t.Fatal(err)
	}
	if err = RunMigrations(d); err != nil {
		t.Fatal(err)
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
