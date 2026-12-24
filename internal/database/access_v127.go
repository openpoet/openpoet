package database

import "github.com/jmoiron/sqlx"

func migrateV127(tx *sqlx.Tx) error {
	_, err := tx.Exec(`DROP TRIGGER access_archive_project;
 CREATE TRIGGER access_archive_project BEFORE DELETE ON projects BEGIN
 SELECT RAISE(ABORT,'stop access consumers before deleting project') WHERE EXISTS(
 SELECT 1 FROM access_grants g JOIN access_uses u ON u.grant_id=g.id LEFT JOIN access_recycles r ON r.use_id=u.id
 WHERE g.project=OLD.id AND (u.state IN ('queued','running','stopping') OR (r.use_id IS NOT NULL AND r.discarded_at IS NULL)));
 UPDATE access_grants SET revoked_at=unixepoch(),reason='project_removed',revoked_by=granted_by,revision=revision+1
 WHERE project=OLD.id AND revoked_at IS NULL;
 INSERT INTO access_grant_archive(id,credential,granted_by,consumer,client,project,service,operation,purpose,executor,executor_revision,target_key,delivery,issued_at,revision,revoked_at,revoked_by,reason,archived_at) SELECT id,credential,granted_by,consumer,client,project,service,operation,purpose,executor,executor_revision,target_key,delivery,issued_at,revision,revoked_at,revoked_by,reason,unixepoch() FROM access_grants g WHERE project=OLD.id;
 INSERT INTO access_import_archive(source_ref,kind,credential,service,version,handle,receipt,state,updated_at,archived_at) SELECT m.source_ref,m.kind,m.credential,m.service,m.version,m.handle,m.receipt,m.state,m.updated_at,unixepoch() FROM access_migration_items m JOIN access_services s ON s.id=m.service WHERE s.project=OLD.id;
 DELETE FROM access_migration_items WHERE service IN (SELECT id FROM access_services WHERE project=OLD.id);
 DELETE FROM access_requests WHERE project=OLD.id;
 DELETE FROM access_recycles WHERE use_id IN (SELECT u.id FROM access_uses u JOIN access_grants g ON g.id=u.grant_id WHERE g.project=OLD.id);
 DELETE FROM access_deliveries WHERE use_id IN (SELECT u.id FROM access_uses u JOIN access_grants g ON g.id=u.grant_id WHERE g.project=OLD.id);
 DELETE FROM access_receipts WHERE use_id IN (SELECT u.id FROM access_uses u JOIN access_grants g ON g.id=u.grant_id WHERE g.project=OLD.id);
 DELETE FROM access_uses WHERE grant_id IN (SELECT id FROM access_grants WHERE project=OLD.id);
 DELETE FROM access_revocations WHERE grant_id IN (SELECT id FROM access_grants WHERE project=OLD.id);
 DELETE FROM access_grants WHERE project=OLD.id;
 END;`)
	return err
}
