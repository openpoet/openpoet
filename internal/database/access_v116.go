package database

import "github.com/jmoiron/sqlx"

func migrateV116(tx *sqlx.Tx) error {
	_, err := tx.Exec(`
 CREATE TABLE access_grant_archive AS SELECT g.*,0 AS archived_at FROM access_grants g WHERE 0;
 CREATE UNIQUE INDEX access_archive_id ON access_grant_archive(id);
 CREATE TABLE access_import_archive AS SELECT m.*,0 AS archived_at FROM access_migration_items m WHERE 0;
 CREATE TRIGGER access_no_grant_reuse BEFORE INSERT ON access_grants
 WHEN EXISTS(SELECT 1 FROM access_grant_archive WHERE id=NEW.id)
 BEGIN SELECT RAISE(ABORT,'archived grant'); END;
 CREATE TRIGGER access_archive_project BEFORE DELETE ON projects BEGIN
 SELECT RAISE(ABORT,'stop access consumers before deleting project') WHERE EXISTS(
 SELECT 1 FROM access_grants g JOIN access_uses u ON u.grant_id=g.id LEFT JOIN access_recycles r ON r.use_id=u.id
 WHERE g.project=OLD.id AND (u.state IN ('queued','running','stopping') OR (r.use_id IS NOT NULL AND r.discarded_at IS NULL)));
 UPDATE access_grants SET revoked_at=unixepoch(),reason='project_removed',revoked_by=granted_by,revision=revision+1
 WHERE project=OLD.id AND revoked_at IS NULL;
 INSERT INTO access_grant_archive SELECT g.*,unixepoch() FROM access_grants g WHERE project=OLD.id;
 INSERT INTO access_import_archive SELECT m.*,unixepoch() FROM access_migration_items m JOIN access_services s ON s.id=m.service WHERE s.project=OLD.id;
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
