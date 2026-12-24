package database

import "github.com/jmoiron/sqlx"

func migrateV122(tx *sqlx.Tx) error {
	_, err := tx.Exec(`CREATE TRIGGER access_no_cut_reactivation BEFORE UPDATE OF enabled ON access_bindings WHEN NEW.enabled=1 AND EXISTS(
 SELECT 1 FROM access_device_sessions d JOIN access_cuts c ON c.owner=d.owner AND c.target=d.device AND c.scope='device' WHERE d.session=NEW.session)
 BEGIN SELECT RAISE(ABORT,'device revoked'); END;`)
	return err
}
