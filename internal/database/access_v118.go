package database

import "github.com/jmoiron/sqlx"

func migrateV118(tx *sqlx.Tx) error {
	_, err := tx.Exec(`
 CREATE TABLE access_cuts(
 seq INTEGER PRIMARY KEY,scope TEXT NOT NULL,target TEXT NOT NULL,reason TEXT NOT NULL,
 owner TEXT NOT NULL,actor TEXT NOT NULL,at INTEGER NOT NULL);
 CREATE TABLE access_device_sessions(device TEXT NOT NULL REFERENCES access_principals,session TEXT PRIMARY KEY REFERENCES access_bindings ON DELETE CASCADE,owner TEXT NOT NULL REFERENCES access_principals);
 CREATE TRIGGER access_device_authority BEFORE INSERT ON access_device_sessions BEGIN
 SELECT RAISE(ABORT,'invalid device') WHERE NOT EXISTS(
 SELECT 1 FROM access_principals p JOIN access_bindings b ON b.session=NEW.session
 JOIN access_services s ON s.project=b.project JOIN access_accounts a ON a.id=s.account
 JOIN access_targets t ON t.id=a.target JOIN access_hosts h ON h.id=t.host AND h.owner=NEW.owner
 WHERE p.id=NEW.device AND p.kind='device' AND p.enabled=1)
 OR EXISTS(SELECT 1 FROM access_cuts WHERE scope='device' AND target=NEW.device AND owner=NEW.owner);
 END;
 ALTER TABLE access_recycles ADD COLUMN recall INTEGER NOT NULL DEFAULT 0;`)
	return err
}
