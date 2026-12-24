package database

import "github.com/jmoiron/sqlx"

func migrateV124(tx *sqlx.Tx) error {
	_, err := tx.Exec(`CREATE TEMP TABLE access_pending_copy AS SELECT r.*,u.grant_id,u.version,d.device FROM access_recycles r JOIN access_uses u ON u.id=r.use_id LEFT JOIN access_device_sessions d ON d.session=u.session;
 DROP TABLE access_recycles;
 CREATE TABLE access_recycles(use_id TEXT PRIMARY KEY, destination TEXT NOT NULL,discarded_at INTEGER,recall INTEGER NOT NULL DEFAULT 0,failed_at INTEGER,warned_at INTEGER,grant_id TEXT NOT NULL REFERENCES access_grants ON DELETE CASCADE,version INTEGER NOT NULL,device TEXT);
 INSERT INTO access_recycles SELECT * FROM access_pending_copy;
 DROP TABLE access_pending_copy;
 CREATE INDEX access_pending_by_grant ON access_recycles(grant_id,discarded_at);
 CREATE TRIGGER access_preserve_pending BEFORE DELETE ON access_grants WHEN EXISTS(SELECT 1 FROM access_recycles WHERE grant_id=OLD.id AND discarded_at IS NULL) BEGIN SELECT RAISE(ABORT,'recall first');END;`)
	return err
}
