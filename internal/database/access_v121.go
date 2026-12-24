package database

import "github.com/jmoiron/sqlx"

func migrateV121(tx *sqlx.Tx) error {
	_, err := tx.Exec(`ALTER TABLE access_recycles ADD COLUMN failed_at INTEGER;
 ALTER TABLE access_recycles ADD COLUMN warned_at INTEGER;`)
	return err
}
