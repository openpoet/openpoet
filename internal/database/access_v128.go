package database

import "github.com/jmoiron/sqlx"

func migrateV128(tx *sqlx.Tx) error {
	_, err := tx.Exec(`CREATE TABLE access_replay_fences(digest BLOB PRIMARY KEY CHECK(length(digest)=32)) WITHOUT ROWID;
 CREATE INDEX access_intent_refs ON access_uses(request_id);
 CREATE INDEX access_cut_lookup ON access_cuts(scope,target,owner,seq);
 CREATE TRIGGER access_compact_intent BEFORE DELETE ON access_intents BEGIN
 INSERT OR IGNORE INTO access_replay_fences VALUES(unhex(substr(OLD.digest,2)));
 SELECT RAISE(ABORT,'invalid replay marker') WHERE NOT EXISTS(SELECT 1 FROM access_replay_fences WHERE digest=unhex(substr(OLD.digest,2))); END;
 CREATE TRIGGER access_deny_replay BEFORE INSERT ON access_intents
 WHEN EXISTS(SELECT 1 FROM access_replay_fences WHERE digest=unhex(substr(NEW.digest,2))) BEGIN SELECT RAISE(IGNORE); END;`)
	return err
}
