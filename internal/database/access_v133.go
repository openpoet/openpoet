package database

import "github.com/jmoiron/sqlx"

func migrateV133(tx *sqlx.Tx) error {
	_, err := tx.Exec(`CREATE VIEW access_retired_versions AS
 SELECT r.credential,r.version FROM access_recipients r
 JOIN access_versions v USING(credential,version)
 WHERE v.active=1 AND NOT EXISTS (
  SELECT 1 FROM access_version_scopes z JOIN access_grants g
   ON g.credential=z.credential AND g.service=z.service AND g.operation=z.operation
   AND g.consumer=r.consumer AND g.client=r.client AND g.delivery=r.delivery
  WHERE z.credential=r.credential AND z.version=r.version AND g.revoked_at IS NULL
 );
 UPDATE access_versions SET active=0 WHERE (credential,version) IN (SELECT credential,version FROM access_retired_versions);
 CREATE TRIGGER access_retire_recipient AFTER UPDATE OF revoked_at ON access_grants
 WHEN NEW.revoked_at IS NOT NULL AND OLD.revoked_at IS NULL BEGIN
 UPDATE access_versions SET active=0 WHERE credential=NEW.credential AND version IN
 (SELECT version FROM access_retired_versions WHERE credential=NEW.credential);
 END;`)
	return err
}
