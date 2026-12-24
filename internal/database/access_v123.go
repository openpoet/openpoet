package database

import "github.com/jmoiron/sqlx"

func migrateV123(tx *sqlx.Tx) error {
	_, err := tx.Exec(`CREATE TABLE access_audit_fault(id INTEGER PRIMARY KEY);
 CREATE TRIGGER access_audit_changed AFTER UPDATE ON access_events WHEN OLD.seal<>'' BEGIN INSERT OR IGNORE INTO access_audit_fault VALUES(1); END;
 CREATE TRIGGER access_audit_deleted AFTER DELETE ON access_events WHEN OLD.seal<>'' BEGIN INSERT OR IGNORE INTO access_audit_fault VALUES(1); END;`)
	return err
}
