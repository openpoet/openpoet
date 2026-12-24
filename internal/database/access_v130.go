package database

import "github.com/jmoiron/sqlx"

func migrateV130(tx *sqlx.Tx) error {
	_, err := tx.Exec(`DROP INDEX access_one_active;
CREATE INDEX access_active_versions ON access_versions(credential,version) WHERE active=1;`)
	return err
}
