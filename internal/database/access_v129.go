package database

import "github.com/jmoiron/sqlx"

func migrateV129(tx *sqlx.Tx) error {
	_, err := tx.Exec(`CREATE TABLE access_replay_copy(digest BLOB PRIMARY KEY NOT NULL CHECK(length(digest)=32));
 INSERT INTO access_replay_copy SELECT digest FROM access_replay_fences;
 DROP TRIGGER access_compact_intent;
 DROP TRIGGER access_deny_replay;
 DROP TABLE access_replay_fences;
 ALTER TABLE access_replay_copy RENAME TO access_replay_fences;
 CREATE TRIGGER access_compact_intent BEFORE DELETE ON access_intents BEGIN
 INSERT OR IGNORE INTO access_replay_fences VALUES(unhex(substr(OLD.digest,2)));
 SELECT RAISE(ABORT,'invalid replay marker') WHERE NOT EXISTS(SELECT 1 FROM access_replay_fences WHERE digest=unhex(substr(OLD.digest,2))); END;
 CREATE TRIGGER access_deny_replay BEFORE INSERT ON access_intents
 WHEN EXISTS(SELECT 1 FROM access_replay_fences WHERE digest=unhex(substr(NEW.digest,2))) BEGIN SELECT RAISE(IGNORE); END;`)
	return err
}
