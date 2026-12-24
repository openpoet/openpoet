package database

import (
	"encoding/hex"
	"errors"

	"github.com/jmoiron/sqlx"
)

// SQLite compiles delete triggers even for projects with no access grants.
// Keep V127's archive and recall rules, using integer UTC seconds on 3.37.
func migrateV134(tx *sqlx.Tx) error {
	if _, err := tx.Exec(`
DROP TRIGGER access_archive_project;
CREATE TRIGGER access_archive_project BEFORE DELETE ON projects BEGIN
 SELECT RAISE(ABORT,'stop access consumers before deleting project') WHERE EXISTS(
 SELECT 1 FROM access_grants g JOIN access_uses u ON u.grant_id=g.id LEFT JOIN access_recycles r ON r.use_id=u.id
 WHERE g.project=OLD.id AND (u.state IN ('queued','running','stopping') OR (r.use_id IS NOT NULL AND r.discarded_at IS NULL)));
 UPDATE access_grants SET revoked_at=CAST(strftime('%s','now') AS INTEGER),reason='project_removed',revoked_by=granted_by,revision=revision+1
 WHERE project=OLD.id AND revoked_at IS NULL;
 INSERT INTO access_grant_archive(
    id,credential,granted_by,consumer,client,project,service,operation,purpose,
    executor,executor_revision,target_key,delivery,issued_at,revision,revoked_at,revoked_by,
    reason,archived_at)
 SELECT
    id,credential,granted_by,consumer,client,project,service,operation,purpose,
    executor,executor_revision,target_key,delivery,issued_at,revision,revoked_at,revoked_by,
    reason,CAST(strftime('%s','now') AS INTEGER)
 FROM access_grants g WHERE project=OLD.id;
 INSERT INTO access_import_archive(source_ref,kind,credential,service,version,handle,receipt,state,updated_at,archived_at)
 SELECT m.source_ref,m.kind,m.credential,m.service,m.version,m.handle,m.receipt,m.state,m.updated_at,
    CAST(strftime('%s','now') AS INTEGER)
 FROM access_migration_items m JOIN access_services s ON s.id=m.service WHERE s.project=OLD.id;
 DELETE FROM access_migration_items WHERE service IN (SELECT id FROM access_services WHERE project=OLD.id);
 DELETE FROM access_requests WHERE project=OLD.id;
 DELETE FROM access_recycles WHERE use_id IN (
    SELECT u.id FROM access_uses u JOIN access_grants g ON g.id=u.grant_id WHERE g.project=OLD.id);
 DELETE FROM access_deliveries WHERE use_id IN (SELECT u.id FROM access_uses u JOIN access_grants g ON g.id=u.grant_id WHERE g.project=OLD.id);
 DELETE FROM access_receipts WHERE use_id IN (SELECT u.id FROM access_uses u JOIN access_grants g ON g.id=u.grant_id WHERE g.project=OLD.id);
 DELETE FROM access_uses WHERE grant_id IN (SELECT id FROM access_grants WHERE project=OLD.id);
 DELETE FROM access_revocations WHERE grant_id IN (SELECT id FROM access_grants WHERE project=OLD.id);
 DELETE FROM access_grants WHERE project=OLD.id;
END;`); err != nil {
		return err
	}

	// Store hot keys in the same binary format as the permanent replay
	// markers. Neither trigger needs unhex(), and archived keys stay intact.
	if _, err := tx.Exec(`
        CREATE TABLE access_binary_intents(
            digest BLOB PRIMARY KEY NOT NULL CHECK(typeof(digest)='blob' AND length(digest)=32)
        )`); err != nil {
		return err
	}
	if err := migrateIntentDigests(tx); err != nil {
		return err
	}
	_, err := tx.Exec(`
        DROP TRIGGER access_compact_intent;
        DROP TRIGGER access_deny_replay;
        DROP TABLE access_intents;
        ALTER TABLE access_binary_intents RENAME TO access_intents;
        CREATE TRIGGER access_compact_intent BEFORE DELETE ON access_intents BEGIN
            INSERT OR IGNORE INTO access_replay_fences VALUES(OLD.digest);
            SELECT RAISE(ABORT,'invalid replay marker') WHERE NOT EXISTS(
                SELECT 1 FROM access_replay_fences WHERE digest=OLD.digest
            );
        END;
        CREATE TRIGGER access_deny_replay BEFORE INSERT ON access_intents
        WHEN EXISTS(SELECT 1 FROM access_replay_fences WHERE digest=NEW.digest)
        BEGIN SELECT RAISE(IGNORE); END;`)
	return err
}

func migrateIntentDigests(tx *sqlx.Tx) error {
	rows, err := tx.Query("SELECT digest FROM access_intents")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return err
		}
		raw, err := AccessIntentDigest(key)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO access_binary_intents VALUES(?)", raw); err != nil {
			return err
		}
	}
	return rows.Err()
}

// AccessIntentDigest decodes the canonical request and recovery manifest key.
func AccessIntentDigest(key string) ([]byte, error) {
	if len(key) == 65 && key[0] == '/' {
		if raw, err := hex.DecodeString(key[1:]); err == nil && hex.EncodeToString(raw) == key[1:] {
			return raw, nil
		}
	}
	return nil, errors.New("invalid access intent digest")
}
