package database

import "github.com/jmoiron/sqlx"

func migrateV114(tx *sqlx.Tx) error {
	_, err := tx.Exec(`
 CREATE TABLE access_intents(digest TEXT PRIMARY KEY NOT NULL);`)
	return err
}
